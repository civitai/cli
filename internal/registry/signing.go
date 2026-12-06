package registry

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Signature verification of registry entities (spec: civitai/civitai-registry
// spec/extensions/signing.md). An entity may carry meta.signing = {seq, jws}:
// jws is a compact JWS with a DETACHED payload, protected header
// {"alg":"EdDSA","iss":<signer domain>,"kid":<key id>}, over the RFC 8785 JSON
// of {urn, schemas, rev, body, seq}. A consumer:
//
//  1. trusts iss only for its own namespace (urn:<iss>:…);
//  2. finds the key by kid through https://<iss>/.well-known/oauth-protected-resource
//     → jwks_uri, cached by its HTTP cache headers, fetched again for an
//     unknown kid;
//  3. checks the signature over the payload REBUILT from parsed values (a
//     relay re-serialises JSON, so raw bytes are never compared);
//  4. refuses a seq lower than one it has accepted for the same URN.
//
// Any failure makes the entity "invalid", which — like "unsigned" — is treated
// as not verified. Verification never fails a registry read or a command: it
// only decides whether a credentialed call may follow an endpoint off the base
// host (ResolveCredentialed).

// SigStatus is an entity's signature status.
type SigStatus string

const (
	// StatusVerified: the signature checked out under every rule above.
	StatusVerified SigStatus = "verified"
	// StatusUnsigned: the entity carried no meta.signing.
	StatusUnsigned SigStatus = "unsigned"
	// StatusInvalid: it carried a signature that failed a step. Treated as
	// unsigned; the distinction is diagnostic only.
	StatusInvalid SigStatus = "invalid"
)

// Key-fetch bounds.
const (
	// maxKeyDocBytes caps the metadata and JWKS documents (each is < 1 KiB).
	maxKeyDocBytes = 64 << 10
	// DefaultKeyTTL is how long a JWKS is reused when its response names no
	// max-age; MaxKeyTTL caps a max-age the signer sends.
	DefaultKeyTTL = time.Hour
	MaxKeyTTL     = 24 * time.Hour
)

// jwk is the part of a JWKS key this verifier reads.
type jwk struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Kid string `json:"kid"`
	Alg string `json:"alg,omitempty"`
	Use string `json:"use,omitempty"`
}

// jwksEntry is a signer's key set as cached (in memory and on disk).
type jwksEntry struct {
	Keys      []jwk     `json:"keys"`
	FetchedAt time.Time `json:"fetched_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (e jwksEntry) fresh(now time.Time) bool {
	return !e.FetchedAt.IsZero() && !now.Before(e.FetchedAt) && now.Before(e.ExpiresAt)
}

// key returns the Ed25519 public key named kid, if the set holds a usable one.
func (e jwksEntry) key(kid string) (ed25519.PublicKey, bool) {
	for _, k := range e.Keys {
		if k.Kid != kid || k.Kty != "OKP" || k.Crv != "Ed25519" {
			continue
		}
		if (k.Alg != "" && k.Alg != "EdDSA") || (k.Use != "" && k.Use != "sig") {
			continue
		}
		x, err := base64.RawURLEncoding.Strict().DecodeString(k.X)
		if err != nil || len(x) != ed25519.PublicKeySize {
			continue
		}
		return ed25519.PublicKey(x), true
	}
	return nil, false
}

// sigResult is the outcome of verifying one entity.
type sigResult struct {
	status SigStatus
	seq    string
	reason string
}

func invalid(format string, a ...any) sigResult {
	return sigResult{status: StatusInvalid, reason: fmt.Sprintf(format, a...)}
}

// hostLabel matches a DNS host name (lower case, at least two labels).
var hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// urnNamespace returns the namespace of a URN (urn:<ns>:<rest>), lower-cased.
func urnNamespace(urn string) (string, bool) {
	rest, ok := strings.CutPrefix(urn, "urn:")
	if !ok {
		return "", false
	}
	ns, _, ok := strings.Cut(rest, ":")
	if !ok || ns == "" {
		return "", false
	}
	return strings.ToLower(ns), true
}

// verifyPass verifies the entities of one snapshot. It holds the key-fetch
// state of that pass: one context bounds every key fetch, and each signer's
// keys are fetched from the network at most once per pass (a failed fetch is
// not retried for the next entity of the same signer).
type verifyPass struct {
	r       *Resolver
	ctx     context.Context
	now     time.Time
	fetched map[string]error // iss → outcome of this pass's network fetch
}

// verifyEntity checks one entity's signature. fields are its raw top-level
// members; accepted is the highest seq already accepted for its URN ("" none).
func (p *verifyPass) verifyEntity(urn string, fields map[string]json.RawMessage, accepted string) sigResult {
	var meta struct {
		Signing json.RawMessage `json:"signing"`
	}
	if m, ok := fields["meta"]; ok && string(m) != "null" {
		if err := json.Unmarshal(m, &meta); err != nil {
			return sigResult{status: StatusUnsigned, reason: "meta is not an object"}
		}
	}
	if len(meta.Signing) == 0 || string(meta.Signing) == "null" {
		return sigResult{status: StatusUnsigned, reason: "no meta.signing"}
	}
	var sg struct {
		Seq *string `json:"seq"`
		JWS *string `json:"jws"`
	}
	if err := json.Unmarshal(meta.Signing, &sg); err != nil || sg.Seq == nil || sg.JWS == nil || *sg.Seq == "" {
		return invalid("meta.signing needs a string seq and jws")
	}
	seq, jws := *sg.Seq, *sg.JWS

	// The compact JWS, payload detached: header..signature.
	parts := strings.Split(jws, ".")
	if len(parts) != 3 {
		return invalid("jws is not a compact JWS")
	}
	if parts[1] != "" {
		return invalid("jws payload is attached, not detached")
	}
	hdrBytes, err := base64.RawURLEncoding.Strict().DecodeString(parts[0])
	if err != nil {
		return invalid("jws header is not base64url")
	}
	var hdr map[string]json.RawMessage
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		return invalid("jws header is not a JSON object")
	}
	// crit and b64 change how the JWS must be processed; this verifier
	// understands neither, so it must not pretend to (RFC 7515 §4.1.11, RFC 7797).
	for _, k := range []string{"crit", "b64"} {
		if _, ok := hdr[k]; ok {
			return invalid("jws header carries %q", k)
		}
	}
	str := func(k string) string {
		var s string
		if json.Unmarshal(hdr[k], &s) != nil {
			return ""
		}
		return s
	}
	alg, iss, kid := str("alg"), strings.ToLower(str("iss")), str("kid")
	if alg != "EdDSA" {
		return invalid("jws alg %q is not EdDSA", alg)
	}
	if kid == "" {
		return invalid("jws header has no kid")
	}
	// 1. iss is trusted only for its own namespace, and only on a host the CLI
	// would talk to at all — a relay-supplied entity must not make the CLI
	// fetch keys from an arbitrary host.
	ns, ok := urnNamespace(urn)
	if !ok {
		return invalid("urn %q has no namespace", urn)
	}
	if iss == "" || iss != ns {
		return invalid("signer %q is not trusted for namespace %q", iss, ns)
	}
	if !hostLabel.MatchString(iss) || !p.r.hostAllowed(iss) {
		return invalid("signer %q is not an allowed host", iss)
	}
	sig, err := base64.RawURLEncoding.Strict().DecodeString(parts[2])
	if err != nil || len(sig) != ed25519.SignatureSize {
		return invalid("jws signature is malformed")
	}

	// 3 (built first: a payload that cannot be rebuilt costs no key fetch).
	payload, err := signingPayload(urn, fields, seq)
	if err != nil {
		return invalid("cannot rebuild the signed payload: %v", err)
	}

	// 2. The key, by kid, from the signer's own metadata.
	pub, err := p.key(iss, kid)
	if err != nil {
		return invalid("%v", err)
	}
	input := parts[0] + "." + base64.RawURLEncoding.EncodeToString(payload)
	if !ed25519.Verify(pub, []byte(input), sig) {
		return invalid("signature does not verify")
	}

	// 4. No rollback below a seq already accepted (byte order).
	if accepted != "" && seq < accepted {
		return invalid("seq %q is lower than %q already accepted for %s", seq, accepted, urn)
	}
	return sigResult{status: StatusVerified, seq: seq}
}

// signingPayload is the RFC 8785 JSON of {urn, schemas, rev, body, seq},
// rebuilt from the entity's parsed members.
func signingPayload(urn string, fields map[string]json.RawMessage, seq string) ([]byte, error) {
	p := map[string]any{"seq": seq}
	for _, k := range []string{"urn", "schemas", "rev", "body"} {
		raw, ok := fields[k]
		if !ok {
			return nil, fmt.Errorf("entity has no %s", k)
		}
		v, err := parseIJSON(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: %v", k, err)
		}
		p[k] = v
	}
	if s, ok := p["urn"].(string); !ok || s != urn {
		return nil, errors.New("urn is not the entity's urn")
	}
	return canonicalize(p)
}

// key returns iss's public key kid: from a fresh cached key set, else from the
// network — and from the network again, once per pass, for a kid the cached
// set does not hold.
func (p *verifyPass) key(iss, kid string) (ed25519.PublicKey, error) {
	r := p.r
	if e, ok := r.keys[iss]; ok && e.fresh(p.now) {
		if k, ok := e.key(kid); ok {
			return k, nil
		}
	}
	err, tried := p.fetched[iss]
	if !tried {
		var e jwksEntry
		e, err = r.fetchKeys(p.ctx, iss, p.now)
		p.fetched[iss] = err
		if err == nil {
			if r.keys == nil {
				r.keys = map[string]jwksEntry{}
			}
			r.keys[iss] = e
		}
	}
	if err != nil {
		return nil, fmt.Errorf("keys of %s: %v", iss, err)
	}
	if e, ok := r.keys[iss]; ok {
		if k, ok := e.key(kid); ok {
			return k, nil
		}
	}
	return nil, fmt.Errorf("%s publishes no Ed25519 key %q", iss, kid)
}

// fetchKeys reads iss's protected resource metadata and the JWKS it names.
// The jwks_uri must be https on iss itself.
func (r *Resolver) fetchKeys(ctx context.Context, iss string, now time.Time) (jwksEntry, error) {
	metaURL := "https://" + iss + "/.well-known/oauth-protected-resource"
	b, _, err := r.getKeyDoc(ctx, metaURL)
	if err != nil {
		return jwksEntry{}, err
	}
	var md struct {
		Resource string   `json:"resource"`
		JWKSURI  string   `json:"jwks_uri"`
		Algs     []string `json:"resource_signing_alg_values_supported"`
	}
	if err := json.Unmarshal(b, &md); err != nil {
		return jwksEntry{}, errors.New("metadata is not JSON")
	}
	// RFC 9728 §3.3: the metadata must be for the resource it was fetched for.
	if md.Resource != "" && !strings.EqualFold(strings.TrimRight(md.Resource, "/"), "https://"+iss) {
		return jwksEntry{}, fmt.Errorf("metadata resource %q is not https://%s", md.Resource, iss)
	}
	if !contains(md.Algs, "EdDSA") {
		return jwksEntry{}, errors.New("metadata does not list EdDSA")
	}
	ju, err := url.Parse(md.JWKSURI)
	if err != nil || ju.Scheme != "https" || ju.User != nil || ju.Port() != "" || !strings.EqualFold(ju.Hostname(), iss) {
		return jwksEntry{}, fmt.Errorf("jwks_uri %q is not https on %s", md.JWKSURI, iss)
	}
	b, hdr, err := r.getKeyDoc(ctx, ju.String())
	if err != nil {
		return jwksEntry{}, err
	}
	var set struct {
		Keys []jwk `json:"keys"`
	}
	if err := json.Unmarshal(b, &set); err != nil {
		return jwksEntry{}, errors.New("jwks is not JSON")
	}
	return jwksEntry{Keys: set.Keys, FetchedAt: now, ExpiresAt: now.Add(keyTTL(hdr.Get("Cache-Control")))}, nil
}

// keyTTL is how long a JWKS response may be reused: its max-age (capped at
// MaxKeyTTL), 0 for no-store/no-cache, DefaultKeyTTL when it says nothing.
func keyTTL(cc string) time.Duration {
	ttl := DefaultKeyTTL
	for _, d := range strings.Split(cc, ",") {
		d = strings.ToLower(strings.TrimSpace(d))
		switch {
		case d == "no-store" || d == "no-cache":
			return 0
		case strings.HasPrefix(d, "max-age="):
			n, err := strconv.Atoi(strings.Trim(strings.TrimPrefix(d, "max-age="), `"`))
			if err != nil || n < 0 {
				continue
			}
			ttl = time.Duration(n) * time.Second
		}
	}
	if ttl > MaxKeyTTL {
		ttl = MaxKeyTTL
	}
	return ttl
}

// getKeyDoc GETs a small JSON document under the byte cap.
func (r *Resolver) getKeyDoc(ctx context.Context, u string) ([]byte, http.Header, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Accept", "application/json")
	client := r.HTTPClient
	if client == nil {
		client = NewHTTPClient(nil)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%s unreachable: %v", u, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("%s answered HTTP %d", u, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxKeyDocBytes+1))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %v", u, err)
	}
	if len(b) > maxKeyDocBytes {
		return nil, nil, fmt.Errorf("%s is over %d bytes", u, maxKeyDocBytes)
	}
	return b, resp.Header, nil
}

// hostAllowed reports whether host is on an allowed suffix.
func (r *Resolver) hostAllowed(host string) bool {
	for _, s := range r.AllowedHostSuffixes {
		if onSuffix(host, s) {
			return true
		}
	}
	return false
}

func onSuffix(host, suffix string) bool {
	host = strings.ToLower(host)
	s := strings.ToLower(strings.TrimPrefix(suffix, "."))
	return s != "" && (host == s || strings.HasSuffix(host, "."+s))
}

// verifySnapshot sets the signature status of every entity of snap. The keys
// and accepted seqs persisted by earlier runs are loaded first; the seq of
// each verified entity becomes its URN's accepted seq.
func (r *Resolver) verifySnapshot(ctx context.Context, snap map[string]entState) {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	r.loadSigState()
	p := &verifyPass{r: r, ctx: ctx, now: r.now(), fetched: map[string]error{}}
	for urn, e := range snap {
		res := p.verifyEntity(urn, e.fields, r.seqs[urn])
		e.status, e.seq, e.reason = res.status, res.seq, res.reason
		e.fields = nil
		snap[urn] = e
	}
	for urn, e := range snap {
		if e.status == StatusVerified && e.seq > r.seqs[urn] {
			r.seqs[urn] = e.seq
		}
	}
}

// loadSigState merges the on-disk key sets and accepted seqs into memory. A
// seq only ever grows; a key set is taken from disk when it is newer.
func (r *Resolver) loadSigState() {
	if r.seqs == nil {
		r.seqs = map[string]string{}
	}
	if r.keys == nil {
		r.keys = map[string]jwksEntry{}
	}
	c := r.readCache()
	for urn, s := range c.Seqs {
		if s > r.seqs[urn] {
			r.seqs[urn] = s
		}
	}
	for iss, e := range c.Keys {
		if cur, ok := r.keys[iss]; !ok || e.FetchedAt.After(cur.FetchedAt) {
			r.keys[iss] = e
		}
	}
}
