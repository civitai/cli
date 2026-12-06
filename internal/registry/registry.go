// Package registry resolves a service's endpoint through the public Civitai
// registry (spec: civitai/civitai-registry spec/registry.md, Bindings → HTTP),
// so a client reads where a service lives instead of hard-coding it.
//
// It is deliberately a small, bounded, read-only consumer:
//
//   - One `GET /subscribe?schema=…` over SSE, read up to the snapshot's `live`
//     event, then closed. It never stays subscribed. The subscribe is for the
//     whole schema, not one URN, so one read serves every service the CLI
//     resolves: each valid entity of the snapshot is cached together.
//   - The whole exchange is bounded by Resolver.Timeout and a byte cap.
//   - An endpoint is only ever taken from the registry if it is https and on an
//     allowed host suffix (civitai.com). A registry relay could be compromised,
//     and the CLI must not be pointed at a foreign host by one.
//   - Every failure — disabled, timeout, non-200, parse error, missing entity,
//     an `end` or `error` event, a disallowed endpoint — returns the caller's
//     fallback URL. Discovery failing never fails the command.
//   - Each entity's registry signature (meta.signing) is verified when the
//     snapshot is read, before it is cached (signing.go): verified, unsigned
//     or invalid. Anonymous resolution ignores the status; a credentialed one
//     (ResolveCredentialed) follows an endpoint off the exact base host only
//     when it is verified. A key fetch that fails only means "not verified".
//   - A validated answer is cached on disk (path supplied by the caller) with a
//     TTL, keyed by URN, so a normal invocation makes no registry request.
//   - A registry that failed is not asked again by the same Resolver (one
//     bounded wait per process, not one per call), nor by any later process
//     for NegativeTTL (an on-disk marker); a service endpoint the caller saw
//     fail is pinned to its fallback for the rest of the process (FailOver).
//
// It does NOT import internal/config: the cache path is the caller's choice, so
// this package's tests cannot reach the developer's real config directory.
package registry

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the public registry the CLI reads.
const DefaultBaseURL = "https://registry.civitai.com"

// EnvBaseURL overrides the registry base URL.
const EnvBaseURL = "CIVITAI_REGISTRY_URL"

// EnvDisable, set to anything but "", "0", "false", "no" or "off" (case- and
// space-insensitive), turns discovery off: the fallback URL is used and no
// registry request is made.
const EnvDisable = "CIVITAI_NO_REGISTRY"

// ServiceSchema is the schema the apps platform advertises its services under.
const ServiceSchema = "urn:schema:apps.civitai.com:service@v1"

// The services the CLI resolves, as the registry advertises them.
const (
	URNAppSearch  = "urn:apps.civitai.com:service/app-search@1"
	URNAppCatalog = "urn:apps.civitai.com:service/app-catalog@1"
	URNAppSubmit  = "urn:apps.civitai.com:service/app-submit@1"
)

// fallbacks is the fixed endpoint of each service Resolve knows, used whenever
// discovery does not produce a valid one. Each is the URL the CLI hard-coded
// before it read the registry; a test pins every one as a literal.
var fallbacks = map[string]string{
	URNAppSearch:  "https://apps.civitai.com/search",
	URNAppCatalog: "https://civitai.com/api/v1/apps",
	URNAppSubmit:  "https://civitai.com/api/v1/blocks",
}

// Fallback returns urn's fixed fallback endpoint, and false for a URN this
// package has none for.
func Fallback(urn string) (string, bool) {
	fb, ok := fallbacks[urn]
	return fb, ok
}

// DefaultTimeout bounds the whole registry exchange.
const DefaultTimeout = 3 * time.Second

// DefaultTTL is how long a cached endpoint is used before asking again.
const DefaultTTL = 24 * time.Hour

// DefaultNegativeTTL is how long a registry that could not be read is not
// asked again — by this process or any later one (an on-disk marker).
const DefaultNegativeTTL = 5 * time.Minute

// maxStreamBytes caps what is read from the registry before `live`. The live
// snapshot for the service schema is ~4 KiB; 1 MiB is generous headroom while
// still bounding a misbehaving server.
const maxStreamBytes = 1 << 20

// DefaultAllowedHostSuffixes are the hosts an endpoint may name. A host matches
// when it equals a suffix or ends with "." + suffix.
var DefaultAllowedHostSuffixes = []string{"civitai.com"}

// Source says where a Resolution's URL came from.
type Source string

const (
	SourceRegistry Source = "registry"
	SourceCache    Source = "cache"
	SourceFallback Source = "fallback"
)

// Resolution is the endpoint to use and why.
type Resolution struct {
	URL    string
	Source Source
	// Reason is set when Source is SourceFallback: why discovery was not used.
	Reason string
}

// Resolver resolves service endpoints. The zero value is not usable; build one
// with New and adjust fields as needed.
type Resolver struct {
	BaseURL             string
	HTTPClient          *http.Client
	Timeout             time.Duration
	TTL                 time.Duration
	NegativeTTL         time.Duration // 0: DefaultNegativeTTL
	CachePath           string        // "" disables the cache
	AllowedHostSuffixes []string
	Disabled            bool
	Now                 func() time.Time

	// In-process state, guarded by mu. snap is the last snapshot read (any
	// outcome for the URN asked), so a URN the disk cache does not hold does
	// not cost a second subscribe; failKey/failErr remember a registry that
	// could not be read, so it costs at most one bounded wait per Resolver
	// (per schema and registry URL); down holds the
	// URNs FailOver pinned to their fallback.
	mu      sync.Mutex
	snap    map[string]entState
	snapKey string
	snapAt  time.Time
	failKey string
	failErr error
	down    map[string]bool
	// keys are signers' key sets, held for the process; seqs the highest seq
	// accepted per URN, loaded from and saved to the seqs file (seqsPath).
	keys map[string]jwksEntry
	seqs map[string]string
}

// entState is one URN's state in a snapshot.
type entState struct {
	endpoint string
	schemaOK bool
	// status is the entity's signature status, seq its accepted seq when
	// verified, reason why it is not. The zero status counts as not verified.
	status SigStatus
	seq    string
	reason string
	// obj is the parsed entity, kept only until it is verified.
	obj map[string]any
	// bad, when set, says why the entity could not be parsed safely (a
	// member duplicated or colliding with another after case folding, or not
	// I-JSON): it is invalid and never resolves.
	bad string
}

// New builds a Resolver with the defaults, applying the EnvBaseURL and
// EnvDisable overrides from the environment. cachePath may be "".
func New(cachePath string) *Resolver {
	base := DefaultBaseURL
	if v := strings.TrimSpace(os.Getenv(EnvBaseURL)); v != "" {
		base = v
	}
	return &Resolver{
		BaseURL:             base,
		HTTPClient:          NewHTTPClient(nil),
		Timeout:             DefaultTimeout,
		TTL:                 DefaultTTL,
		CachePath:           cachePath,
		AllowedHostSuffixes: DefaultAllowedHostSuffixes,
		Disabled:            envTruthy(os.Getenv(EnvDisable)),
		Now:                 time.Now,
	}
}

// NewHTTPClient returns a client over transport (nil: the default transport)
// that refuses any redirect off the original request's host or from https to
// http. A registry, or an endpoint it advertised, must not be able to bounce
// the CLI to a host the allowlist never checked.
func NewHTTPClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, CheckRedirect: CheckRedirect}
}

// CheckRedirect is the redirect policy of NewHTTPClient: at most 10 hops, each
// on the original request's host (case-insensitive, port included), and never
// from https to http.
func CheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	first, prev := via[0].URL, via[len(via)-1].URL
	if !strings.EqualFold(req.URL.Host, first.Host) {
		return fmt.Errorf("refusing cross-host redirect from %s to %s", first.Host, req.URL.Host)
	}
	if prev.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect from https to %s", req.URL.Scheme)
	}
	return nil
}

func envTruthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

// Endpoint returns the endpoint advertised for urn under schema, or fallback on
// any failure. It never returns an error: the Reason says why it fell back.
func (r *Resolver) Endpoint(ctx context.Context, schema, urn, fallback string) Resolution {
	return r.endpoint(ctx, schema, urn, fallback, "")
}

// endpoint is Endpoint with an optional host pin: when pinHost is not "", an
// endpoint (from the registry or the cache) whose host is not EXACTLY pinHost
// is rejected and the fallback used. The pin is a property of the LOOKUP, not
// of the cache: every validated entity of a successful subscribe is cached,
// and a cache hit is re-checked against the pin, so an off-host entry costs a
// pinned caller its fallback without costing every later process a subscribe.
func (r *Resolver) endpoint(ctx context.Context, schema, urn, fallback, pinHost string) Resolution {
	fb := func(reason string) Resolution {
		return Resolution{URL: fallback, Source: SourceFallback, Reason: reason}
	}
	if r.Disabled {
		return fb("discovery disabled by " + EnvDisable)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.down[urn] {
		return fb("its endpoint failed earlier in this run")
	}
	now := r.now()
	if ep, e, ok := r.cached(urn, now); ok {
		if err := checkCredentialHost(ep, pinHost, e.Status, e.Reason); err != nil {
			return fb(err.Error())
		}
		return Resolution{URL: ep, Source: SourceCache}
	}
	key := schema + "|" + r.BaseURL
	snap := r.snap
	if r.snapKey != key || r.snap == nil || r.snapAt.IsZero() || now.Sub(r.snapAt) < 0 || now.Sub(r.snapAt) >= r.ttl() {
		if r.failKey == key && r.failErr != nil {
			return fb(r.failErr.Error())
		}
		if reason, ok := r.negativeCached(schema, now); ok {
			return fb(reason)
		}
		var err error
		snap, err = r.fetch(ctx, schema)
		if err != nil {
			r.failKey, r.failErr = key, err
			r.storeNegative(schema, err, now)
			return fb(err.Error())
		}
		r.snap, r.snapKey, r.snapAt = snap, key, now
		r.storeSnapshot(snap, now)
	}
	ep, err := lookup(snap, schema, urn)
	if err != nil {
		return fb(err.Error())
	}
	if err := r.validate(ep); err != nil {
		return fb(err.Error())
	}
	if err := checkCredentialHost(ep, pinHost, snap[urn].status, snap[urn].reason); err != nil {
		return fb(err.Error())
	}
	return Resolution{URL: ep, Source: SourceRegistry}
}

// Resolve returns urn's endpoint under ServiceSchema and where it came from
// (SourceRegistry, SourceCache or SourceFallback, as a string). Discovery never
// fails it: a URN with a fixed fallback (Fallback) always resolves, to that
// fallback when the registry gives nothing usable. The error is only for a URN
// this package has no fallback for and the registry did not answer.
func (r *Resolver) Resolve(ctx context.Context, urn string) (endpoint, source string, err error) {
	return r.resolve(ctx, urn, "")
}

// ResolveCredentialed is Resolve for a request that carries the user's
// credential. On top of Resolve's checks, the endpoint's host must be either
//
//   - EXACTLY baseURL's host (port included) — the host the CLI already sends
//     that credential to (https://civitai.com in production), signed or not; or
//   - another civitai.com host (no explicit port), only when the entity that
//     advertised it carried a VERIFIED signature (signing.go) and baseURL's own
//     host is a civitai.com host too.
//
// So an unsigned (or invalidly signed) registry answer can move the route on
// the base host but cannot hand the credential to any other host. Anything
// else is rejected and the fallback used — but the fallback is never signed,
// so it is checked against the exact base host: when it is not on baseURL's
// host (a non-production base such as https://civitai.red, whose fallback
// would be https://civitai.com/...), ResolveCredentialed returns an ERROR and
// no endpoint, and the caller keeps its own BaseURL-relative URL. A baseURL
// that does not parse to an https URL with a host pins nothing open: every
// candidate, the fallback included, is rejected and an error returned.
func (r *Resolver) ResolveCredentialed(ctx context.Context, urn, baseURL string) (endpoint, source string, err error) {
	pin := "\x00unpinnable"
	if u, perr := url.Parse(baseURL); perr == nil && u.Scheme == "https" && u.Host != "" {
		pin = strings.ToLower(u.Host)
	}
	return r.resolve(ctx, urn, pin)
}

func (r *Resolver) resolve(ctx context.Context, urn, pinHost string) (endpoint, source string, err error) {
	fallback, known := Fallback(urn)
	res := r.endpoint(ctx, ServiceSchema, urn, fallback, pinHost)
	if res.Source == SourceFallback && !known {
		return "", string(SourceFallback), fmt.Errorf("no endpoint for %s: %s", urn, res.Reason)
	}
	if res.Source == SourceFallback {
		if perr := checkCredentialHost(res.URL, pinHost, "", "the fallback is not signed"); perr != nil {
			return "", string(SourceFallback), fmt.Errorf("fallback for %s is off the base host (%v); %s", urn, perr, res.Reason)
		}
	}
	return res.URL, string(res.Source), nil
}

// FailOver is what a caller does when the endpoint Resolve gave it failed — no
// HTTP answer, or a 5xx: urn's cache entry is dropped (so the next run asks the
// registry again) and urn is pinned to its fallback for the rest of this
// Resolver's life. The caller retries its request once at the fallback.
func (r *Resolver) FailOver(urn string) {
	r.Forget(urn)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.down == nil {
		r.down = map[string]bool{}
	}
	r.down[urn] = true
}

func (r *Resolver) ttl() time.Duration {
	if r.TTL > 0 {
		return r.TTL
	}
	return DefaultTTL
}

// credentialHostSuffix is the only domain a verified listing may move a
// credentialed call to, off the base host. A constant, not
// AllowedHostSuffixes: widening what anonymous discovery accepts must not widen
// where a credential goes.
const credentialHostSuffix = "civitai.com"

// checkCredentialHost rejects ep unless pinHost is "" (no credential), or ep's
// host (port included, case-insensitive) is exactly pinHost, or — off the base
// host — status is StatusVerified, ep is https on a civitai.com host with no
// explicit port, and pinHost is itself a civitai.com host with no port.
// reason says why an entity is not verified, for the error.
func checkCredentialHost(ep, pinHost string, status SigStatus, reason string) error {
	if pinHost == "" {
		return nil
	}
	u, err := url.Parse(ep)
	if err != nil {
		return fmt.Errorf("endpoint %q does not parse: %v", ep, err)
	}
	h := strings.ToLower(u.Host)
	if h == pinHost {
		return nil
	}
	if status != StatusVerified {
		if status == "" {
			status = StatusUnsigned
		}
		why := string(status)
		if reason != "" {
			why += ": " + reason
		}
		return fmt.Errorf("endpoint host %q is not the base host %q a credential may be sent to, and its listing is not verified (%s)", h, pinHost, why)
	}
	if u.Scheme != "https" || u.Port() != "" || !onSuffix(u.Hostname(), credentialHostSuffix) ||
		strings.Contains(pinHost, ":") || !onSuffix(pinHost, credentialHostSuffix) {
		return fmt.Errorf("endpoint host %q is verified but neither it nor the base host %q may carry a credential off the base host", h, pinHost)
	}
	return nil
}

// lookup reads urn's endpoint out of a snapshot.
func lookup(snap map[string]entState, schema, urn string) (string, error) {
	e, ok := snap[urn]
	if !ok {
		return "", fmt.Errorf("registry does not advertise %s", urn)
	}
	if e.bad != "" {
		return "", fmt.Errorf("registry entity %s is refused: %s", urn, e.bad)
	}
	if !e.schemaOK {
		return "", fmt.Errorf("registry entity %s does not carry schema %s", urn, schema)
	}
	if e.endpoint == "" {
		return "", fmt.Errorf("registry entity %s has no endpoint", urn)
	}
	return e.endpoint, nil
}

func (r *Resolver) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// validate accepts only an absolute https URL, with no userinfo, on an allowed
// host suffix, with a non-root path and no query or fragment.
func (r *Resolver) validate(ep string) error {
	u, err := url.Parse(ep)
	if err != nil {
		return fmt.Errorf("endpoint %q does not parse: %v", ep, err)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("endpoint %q is not https", ep)
	}
	if u.User != nil {
		return fmt.Errorf("endpoint %q carries userinfo", ep)
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return fmt.Errorf("endpoint %q has no host", ep)
	}
	// Callers append a route ("/submit-version", "/{slug}") or a query to the
	// endpoint, so it must be a bare base: a real path, no query, no fragment.
	if u.Path == "" || u.Path == "/" {
		return fmt.Errorf("endpoint %q has no path", ep)
	}
	if u.RawQuery != "" || u.ForceQuery {
		return fmt.Errorf("endpoint %q carries a query", ep)
	}
	if u.Fragment != "" || strings.Contains(ep, "#") {
		return fmt.Errorf("endpoint %q carries a fragment", ep)
	}
	for _, s := range r.AllowedHostSuffixes {
		s = strings.ToLower(strings.TrimPrefix(s, "."))
		if s != "" && (host == s || strings.HasSuffix(host, "."+s)) {
			return nil
		}
	}
	return fmt.Errorf("endpoint host %q is not on an allowed suffix (%s)", host, strings.Join(r.AllowedHostSuffixes, ", "))
}

// parseEntity reads an upsert's entity ONCE, by exact member name, into the
// values both resolution (urn, schemas, body.endpoint) and the signature
// (signing.go) use — so no member can be read one way to verify and another
// way to resolve. encoding/json's struct decoding matches member names
// case-insensitively, last match winning: a relay appending "Body" after a
// signed "body" would steer a struct-decoded endpoint while the signature still
// covered the original. So nothing that influences resolution is decoded into
// a struct, and an entity whose own members, or whose body's members, are
// duplicated or collide after case folding is marked bad: invalid, and never
// resolved. ok is false when raw holds no entity object with a string urn.
func parseEntity(raw json.RawMessage, schema string) (urn string, e entState, ok bool) {
	v, err := parseIJSON(raw)
	if err != nil {
		// Not I-JSON (a duplicate member, invalid UTF-8, …): find the urn the
		// same exact way, only to mark that URN bad.
		var m map[string]json.RawMessage
		if json.Unmarshal(raw, &m) != nil || json.Unmarshal(m["urn"], &urn) != nil || urn == "" {
			return "", entState{}, false
		}
		return urn, entState{bad: "entity is not I-JSON: " + err.Error()}, true
	}
	obj, isObj := v.(map[string]any)
	if !isObj {
		return "", entState{}, false
	}
	if urn, _ = obj["urn"].(string); urn == "" {
		return "", entState{}, false
	}
	if k := foldCollision(obj); k != "" {
		return urn, entState{bad: fmt.Sprintf("entity members collide after case folding (%q)", k)}, true
	}
	body, _ := obj["body"].(map[string]any)
	if k := foldCollision(body); k != "" {
		return urn, entState{bad: fmt.Sprintf("body members collide after case folding (%q)", k)}, true
	}
	e.endpoint, _ = body["endpoint"].(string)
	schemas, _ := obj["schemas"].([]any)
	for _, s := range schemas {
		if s == schema {
			e.schemaOK = true
		}
	}
	e.obj = obj
	return urn, e, true
}

// foldCollision returns a member name of m that equals another one under
// Unicode case folding (strings.EqualFold, which folds as encoding/json
// does, Kelvin sign and long s included), or "".
func foldCollision(m map[string]any) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := range keys {
		for j := i + 1; j < len(keys); j++ {
			if strings.EqualFold(keys[i], keys[j]) {
				return keys[i]
			}
		}
	}
	return ""
}

// fetch subscribes to schema, reads the snapshot up to `live`, and returns
// every entity in it, each with its signature status (verifySnapshot) set
// before anything is cached. Upserts and deletes are applied in order, so a
// delete after an upsert leaves that URN missing. Verification has its own
// Timeout budget and never fails the fetch.
func (r *Resolver) fetch(parent context.Context, schema string) (map[string]entState, error) {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()

	base, err := url.Parse(strings.TrimRight(r.BaseURL, "/") + "/subscribe")
	if err != nil {
		return nil, fmt.Errorf("registry URL %q does not parse: %v", r.BaseURL, err)
	}
	q := url.Values{}
	q.Set("schema", schema)
	base.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("registry request: %v", err)
	}
	req.Header.Set("Accept", "text/event-stream")
	client := r.HTTPClient
	if client == nil {
		client = NewHTTPClient(nil)
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("registry timed out after %s", timeout)
		}
		return nil, fmt.Errorf("registry unreachable: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("registry answered HTTP %d", resp.StatusCode)
	}

	var (
		snap  = map[string]entState{}
		event string
		data  []string
	)
	sc := bufio.NewScanner(io.LimitReader(resp.Body, maxStreamBytes))
	sc.Buffer(make([]byte, 0, 64*1024), maxStreamBytes)
	for sc.Scan() {
		line := sc.Text()
		if line != "" {
			if strings.HasPrefix(line, ":") {
				continue // SSE comment / keepalive
			}
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "event":
				event = value
			case "data":
				data = append(data, value)
			}
			continue
		}
		// Blank line: dispatch.
		ev, payload := event, strings.Join(data, "\n")
		event, data = "", nil
		if ev == "" && payload == "" {
			continue
		}
		switch ev {
		case "upsert":
			var d map[string]json.RawMessage
			if err := json.Unmarshal([]byte(payload), &d); err != nil {
				return nil, fmt.Errorf("registry sent a malformed upsert")
			}
			urn, e, ok := parseEntity(d["entity"], schema)
			if !ok {
				return nil, fmt.Errorf("registry sent a malformed upsert")
			}
			snap[urn] = e
		case "delete":
			var d map[string]json.RawMessage
			var urn string
			if err := json.Unmarshal([]byte(payload), &d); err != nil || json.Unmarshal(d["urn"], &urn) != nil {
				return nil, fmt.Errorf("registry sent a malformed delete")
			}
			delete(snap, urn)
		case "live":
			cancel() // the stream is done; verification has its own budget
			r.verifySnapshot(parent, snap)
			return snap, nil
		case "end":
			return nil, fmt.Errorf("registry ended the stream before live")
		case "error":
			return nil, fmt.Errorf("registry sent an error event")
		default:
			// `progress` moves only the cursor; an event this consumer does not
			// know is skipped, as an SSE client skips one.
		}
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, fmt.Errorf("registry timed out after %s", timeout)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("registry stream: %v", err)
	}
	return nil, fmt.Errorf("registry stream closed before live")
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// cacheEntry is one cached resolution. Registry records which registry answered,
// so pointing EnvBaseURL elsewhere does not serve another registry's answer.
type cacheEntry struct {
	Endpoint  string    `json:"endpoint"`
	Registry  string    `json:"registry"`
	FetchedAt time.Time `json:"fetched_at"`
	// Status is the entity's signature status when it was fetched (only
	// fetch sets it, after verifying); "" — an entry from an older CLI —
	// counts as not verified.
	Status SigStatus `json:"status,omitempty"`
	Seq    string    `json:"seq,omitempty"`
	Reason string    `json:"status_reason,omitempty"`
}

type cacheFile struct {
	Entries map[string]cacheEntry `json:"entries"`
	// Negative records a registry read that failed, so later processes do not
	// each spend the bounded wait on it again until NegativeTTL has passed.
	Negative *negativeEntry `json:"negative,omitempty"`
}

// negativeEntry is a failed registry read.
type negativeEntry struct {
	Registry string    `json:"registry"`
	Schema   string    `json:"schema"`
	Reason   string    `json:"reason"`
	FailedAt time.Time `json:"failed_at"`
}

func (r *Resolver) negativeTTL() time.Duration {
	if r.NegativeTTL > 0 {
		return r.NegativeTTL
	}
	return DefaultNegativeTTL
}

// negativeCached reports a fresh on-disk marker for a failed read of this
// registry and schema, and the reason to give for falling back.
func (r *Resolver) negativeCached(schema string, now time.Time) (string, bool) {
	n := r.readCache().Negative
	if n == nil || n.Registry != r.BaseURL || n.Schema != schema || n.FailedAt.IsZero() {
		return "", false
	}
	if age := now.Sub(n.FailedAt); age < 0 || age >= r.negativeTTL() {
		return "", false
	}
	return fmt.Sprintf("registry failed %s ago (%s); not asked again until %s",
		now.Sub(n.FailedAt).Round(time.Second), n.Reason, n.FailedAt.Add(r.negativeTTL()).Format(time.RFC3339)), true
}

// storeNegative writes the failed-read marker; a failed write is ignored.
func (r *Resolver) storeNegative(schema string, cause error, now time.Time) {
	if r.CachePath == "" {
		return
	}
	c := r.readCache()
	c.Negative = &negativeEntry{Registry: r.BaseURL, Schema: schema, Reason: cause.Error(), FailedAt: now}
	r.writeCache(c)
}

func (r *Resolver) readCache() cacheFile {
	var c cacheFile
	if r.CachePath == "" {
		return c
	}
	b, err := os.ReadFile(r.CachePath)
	if err != nil {
		return c
	}
	if json.Unmarshal(b, &c) != nil {
		return cacheFile{}
	}
	return c
}

// cached returns a fresh, still-valid cached endpoint and its entry. The
// endpoint is re-validated: the cache file is on disk and may have been edited.
func (r *Resolver) cached(urn string, now time.Time) (string, cacheEntry, bool) {
	e, ok := r.readCache().Entries[urn]
	if !ok || e.Registry != r.BaseURL || e.FetchedAt.IsZero() {
		return "", cacheEntry{}, false
	}
	if age := now.Sub(e.FetchedAt); age < 0 || age >= r.ttl() {
		return "", cacheEntry{}, false
	}
	if r.validate(e.Endpoint) != nil {
		return "", cacheEntry{}, false
	}
	return e.Endpoint, e, true
}

// storeSnapshot caches every entity of snap that is usable (carries the
// schema, has an endpoint, passes validate) under one fetched_at, so one
// subscribe serves every service the CLI resolves until the TTL.
func (r *Resolver) storeSnapshot(snap map[string]entState, now time.Time) {
	if r.CachePath == "" {
		return
	}
	c := r.readCache()
	if c.Entries == nil {
		c.Entries = map[string]cacheEntry{}
	}
	for urn, e := range snap {
		if !e.schemaOK || e.endpoint == "" || r.validate(e.endpoint) != nil {
			continue
		}
		ce := cacheEntry{Endpoint: e.endpoint, Registry: r.BaseURL, FetchedAt: now, Status: e.status, Reason: e.reason}
		if e.status == StatusVerified {
			ce.Seq = e.seq
		}
		c.Entries[urn] = ce
	}
	if c.Negative != nil && c.Negative.Registry == r.BaseURL {
		c.Negative = nil
	}
	r.writeCache(c)
	r.storeSeqs()
}

// Forget drops urn's cached endpoint, so the next Endpoint call asks the
// registry again. Callers use it when the endpoint they were given failed.
func (r *Resolver) Forget(urn string) {
	r.mu.Lock()
	r.snap, r.snapKey, r.snapAt = nil, "", time.Time{}
	r.mu.Unlock()
	if r.CachePath == "" {
		return
	}
	c := r.readCache()
	if _, ok := c.Entries[urn]; !ok {
		return
	}
	delete(c.Entries, urn)
	r.writeCache(c)
}

// writeCache writes c atomically (temp + rename); a failed write is ignored.
func (r *Resolver) writeCache(c cacheFile) {
	writeJSONAtomic(r.CachePath, c)
}

// seqsFileName is the file, beside the cache, holding the highest seq
// accepted per URN. It is a SEPARATE file because the cache file is rewritten
// whole by every CLI version that reads the registry — including ones older
// than signature verification, which would drop a member they do not know —
// and the rollback check (signing.go, step 4) is only as good as the history
// it keeps. No older binary writes this file.
const seqsFileName = "registry-seqs.json"

// seqsFile is the seqs file's content.
type seqsFile struct {
	Seqs map[string]string `json:"seqs"`
}

// seqsPath is the seqs file's path, "" when there is no cache.
func (r *Resolver) seqsPath() string {
	if r.CachePath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(r.CachePath), seqsFileName)
}

// readSeqs returns the persisted accepted seqs (none when unreadable).
func (r *Resolver) readSeqs() map[string]string {
	var f seqsFile
	if p := r.seqsPath(); p != "" {
		if b, err := os.ReadFile(p); err == nil && json.Unmarshal(b, &f) == nil {
			return f.Seqs
		}
	}
	return nil
}

// storeSeqs merges the in-memory accepted seqs into the seqs file (a seq only
// ever grows) and writes it atomically when anything grew.
func (r *Resolver) storeSeqs() {
	p := r.seqsPath()
	if p == "" || len(r.seqs) == 0 {
		return
	}
	cur := r.readSeqs()
	if cur == nil {
		cur = map[string]string{}
	}
	grew := false
	for urn, s := range r.seqs {
		if s > cur[urn] {
			cur[urn], grew = s, true
		}
	}
	if grew {
		writeJSONAtomic(p, seqsFile{Seqs: cur})
	}
}

// writeJSONAtomic writes v as JSON to path atomically (temp + rename); a
// failed write is ignored.
func writeJSONAtomic(path string, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	dir := filepath.Dir(path)
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	tmp, err := os.CreateTemp(dir, "."+strings.TrimSuffix(filepath.Base(path), ".json")+"-*.json.tmp")
	if err != nil {
		return
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return
	}
	if tmp.Close() != nil {
		return
	}
	_ = os.Rename(name, path)
}
