package registry

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeNet is a hermetic transport: each host is served in-process by its
// handler; any other host is an error, so no test reaches the network. It
// counts requests per host+path and records each request's scheme.
type fakeNet struct {
	mu      sync.Mutex
	hosts   map[string]http.Handler
	hits    map[string]int
	schemes map[string]string
}

func newFakeNet() *fakeNet {
	return &fakeNet{hosts: map[string]http.Handler{}, hits: map[string]int{}, schemes: map[string]string{}}
}

func (f *fakeNet) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	h, ok := f.hosts[req.URL.Host]
	f.hits[req.URL.Host+req.URL.Path]++
	f.schemes[req.URL.Host] = req.URL.Scheme
	f.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("hermetic test: no route to %s", req.URL.Host)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if err := req.Context().Err(); err != nil {
		return nil, err
	}
	return rec.Result(), nil
}

func (f *fakeNet) count(hostPath string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits[hostPath]
}

func (f *fakeNet) hostHits(host string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for k, v := range f.hits {
		if strings.HasPrefix(k, host+"/") {
			n += v
		}
	}
	return n
}

const (
	testRegistryHost = "registry.test.civitai.com"
	civitaiSchema    = "urn:schema:civitai.com:service@v1"
)

// sseHandler serves body as the snapshot of any schema (the body is read
// through a func so a test can change it between processes).
func sseHandler(body func() string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(body()))
	})
}

// keyHost serves a signer's RFC 9728 metadata and JWKS. jwks is read on each
// request; cc is the JWKS response's Cache-Control.
func keyHost(meta string, jwks func() string, cc string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			_, _ = w.Write([]byte(meta))
		case "/.well-known/jwks.json":
			if cc != "" {
				w.Header().Set("Cache-Control", cc)
			}
			_, _ = w.Write([]byte(jwks()))
		default:
			http.NotFound(w, r)
		}
	})
}

func readTestdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// netResolver is a resolver whose every request goes through net, reading the
// registry at testRegistryHost.
func netResolver(t *testing.T, net *fakeNet, cachePath string) *Resolver {
	t.Helper()
	t.Setenv(EnvDisable, "")
	t.Setenv(EnvBaseURL, "https://"+testRegistryHost)
	if cachePath == "" {
		cachePath = filepath.Join(t.TempDir(), "registry-cache.json")
	}
	r := New(cachePath)
	r.HTTPClient = NewHTTPClient(net)
	r.Timeout = 2 * time.Second
	return r
}

// liveNet serves the captured live fixtures: the apps.civitai.com snapshot
// (signed by the Node signer) and the civitai.com snapshot (signed by the
// dotnet signer), with both signers' captured metadata and keys.
func liveNet(t *testing.T, appsSnapshot string) *fakeNet {
	net := newFakeNet()
	civ := readTestdata(t, "civitai-service-snapshot.sse")
	net.hosts[testRegistryHost] = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if r.URL.Query().Get("schema") == civitaiSchema {
			_, _ = w.Write([]byte(civ))
			return
		}
		_, _ = w.Write([]byte(appsSnapshot))
	})
	appsJWKS, schemasJWKS := readTestdata(t, "apps-jwks.json"), readTestdata(t, "schemas-jwks.json")
	net.hosts["apps.civitai.com"] = keyHost(readTestdata(t, "apps-oauth-protected-resource.json"), func() string { return appsJWKS }, "public, max-age=300")
	net.hosts["schemas.civitai.com"] = keyHost(readTestdata(t, "schemas-oauth-protected-resource.json"), func() string { return schemasJWKS }, "")
	return net
}

// The eight URNs of the captured apps.civitai.com snapshot.
var liveAppsURNs = []string{
	"urn:apps.civitai.com:runtime/iframe@1",
	"urn:apps.civitai.com:service/app-catalog@1",
	"urn:apps.civitai.com:service/app-storage@1",
	"urn:apps.civitai.com:service/app-workflows@1",
	"urn:apps.civitai.com:service/app-submit@1",
	"urn:apps.civitai.com:service/app-search@1",
	"urn:apps.civitai.com:service/app-data@1",
	"urn:apps.civitai.com:service/block-token-exchange@1",
}

// TestLiveFixturesVerifyAcrossImplementations: every entity of both captured
// live snapshots verifies — the apps.civitai.com ones signed by the Node
// signer, the schemas.civitai.com one by the dotnet signer — so this package's
// payload rebuild and RFC 8785 agree with two independent implementations.
func TestLiveFixturesVerifyAcrossImplementations(t *testing.T) {
	net := liveNet(t, readTestdata(t, "apps-service-snapshot.sse"))
	r := netResolver(t, net, "")
	snap, err := r.fetch(context.Background(), ServiceSchema)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap) != 8 {
		t.Fatalf("snapshot has %d entities, want 8", len(snap))
	}
	for _, urn := range liveAppsURNs {
		if e := snap[urn]; e.status != StatusVerified || e.seq == "" {
			t.Errorf("%s: %q seq=%q (%s), want verified", urn, e.status, e.seq, e.reason)
		}
	}
	snap, err = r.fetch(context.Background(), civitaiSchema)
	if err != nil {
		t.Fatal(err)
	}
	const dotnetURN = "urn:schemas.civitai.com:services/search"
	if e := snap[dotnetURN]; len(snap) != 1 || e.status != StatusVerified || e.seq != "2026-11-16T15:00:00.000Z" {
		t.Errorf("dotnet-signed %s: %+v (%d entities), want verified", dotnetURN, e, len(snap))
	}
	if s := net.schemes["apps.civitai.com"]; s != "https" {
		t.Errorf("keys fetched over %q, want https", s)
	}
}

// rewriteSnapshot re-serialises every upsert of an SSE snapshot through
// encoding/json (sorting keys, escaping <>&, as a relay might), applying mutate
// to the entity whose urn is target.
func rewriteSnapshot(t *testing.T, sse, target string, mutate func(e map[string]any)) string {
	t.Helper()
	var out strings.Builder
	sc := bufio.NewScanner(strings.NewReader(sse))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if data, ok := strings.CutPrefix(line, "data: "); ok && strings.Contains(data, `"entity"`) {
			dec := json.NewDecoder(strings.NewReader(data))
			dec.UseNumber()
			var d map[string]any
			if err := dec.Decode(&d); err != nil {
				t.Fatal(err)
			}
			e := d["entity"].(map[string]any)
			if e["urn"] == target && mutate != nil {
				mutate(e)
			}
			b, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			line = "data: " + string(b)
		}
		out.WriteString(line + "\n")
	}
	return out.String()
}

func signingOf(e map[string]any) map[string]any {
	return e["meta"].(map[string]any)["signing"].(map[string]any)
}

// TestLiveFixtureNegativeControls: each change to one signed live entity makes
// it invalid (or unsigned) while every other entity of the same snapshot —
// re-serialised the same way — still verifies.
func TestLiveFixtureNegativeControls(t *testing.T) {
	const target = URNAppCatalog
	orig := readTestdata(t, "apps-service-snapshot.sse")
	for name, tc := range map[string]struct {
		mutate func(e map[string]any)
		want   SigStatus
		reason string
	}{
		"re-serialised only (control)": {nil, StatusVerified, ""},
		"body endpoint changed": {func(e map[string]any) {
			e["body"].(map[string]any)["endpoint"] = "https://evil.civitai.com/api/v1/apps"
		}, StatusInvalid, "does not verify"},
		"body member added": {func(e map[string]any) { e["body"].(map[string]any)["x"] = true }, StatusInvalid, "does not verify"},
		"rev changed":       {func(e map[string]any) { e["rev"] = "0000000000000000" }, StatusInvalid, "does not verify"},
		"schemas changed":   {func(e map[string]any) { e["schemas"] = []any{ServiceSchema, "urn:schema:x@v1"} }, StatusInvalid, "does not verify"},
		"seq changed":       {func(e map[string]any) { signingOf(e)["seq"] = "2099-01-01T00:00:00.000Z" }, StatusInvalid, "does not verify"},
		"seq dropped":       {func(e map[string]any) { delete(signingOf(e), "seq") }, StatusInvalid, "seq"},
		"seq not a string":  {func(e map[string]any) { signingOf(e)["seq"] = json.Number("1") }, StatusInvalid, "seq"},
		"signing dropped":   {func(e map[string]any) { delete(e["meta"].(map[string]any), "signing") }, StatusUnsigned, "no meta.signing"},
		"rev dropped":       {func(e map[string]any) { delete(e, "rev") }, StatusInvalid, "no rev"},
		"signature byte flipped": {func(e map[string]any) {
			s := signingOf(e)
			jws := s["jws"].(string)
			parts := strings.Split(jws, ".")
			sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
			sig[0] ^= 1
			s["jws"] = parts[0] + ".." + base64.RawURLEncoding.EncodeToString(sig)
		}, StatusInvalid, "does not verify"},
		// The payload attached, and CORRECT — a verifier that ignored the
		// middle segment would verify this, so only the detached check refuses it.
		"attached payload": {func(e map[string]any) {
			s := signingOf(e)
			raw, _ := json.Marshal(e)
			var fields map[string]json.RawMessage
			_ = json.Unmarshal(raw, &fields)
			p, err := signingPayload(target, fields, s["seq"].(string))
			if err != nil {
				t.Fatal(err)
			}
			parts := strings.Split(s["jws"].(string), ".")
			s["jws"] = parts[0] + "." + base64.RawURLEncoding.EncodeToString(p) + "." + parts[2]
		}, StatusInvalid, "attached"},
	} {
		t.Run(name, func(t *testing.T) {
			net := liveNet(t, rewriteSnapshot(t, orig, target, tc.mutate))
			r := netResolver(t, net, "")
			snap, err := r.fetch(context.Background(), ServiceSchema)
			if err != nil {
				t.Fatal(err)
			}
			if e := snap[target]; e.status != tc.want || !strings.Contains(e.reason, tc.reason) {
				t.Errorf("%s: %q (%s), want %q naming %q", target, e.status, e.reason, tc.want, tc.reason)
			}
			for _, urn := range liveAppsURNs {
				if urn != target && snap[urn].status != StatusVerified {
					t.Errorf("control %s: %q (%s)", urn, snap[urn].status, snap[urn].reason)
				}
			}
		})
	}
}

// TestLiveFixtureWrongKid: a JWKS that does not hold the signature's kid makes
// every entity invalid, and the keys are fetched again — exactly once — for
// the unknown kid before giving up.
func TestLiveFixtureWrongKid(t *testing.T) {
	net := liveNet(t, readTestdata(t, "apps-service-snapshot.sse"))
	jwks := strings.Replace(readTestdata(t, "apps-jwks.json"), `"kid":"Rqxy9wmM`, `"kid":"XXXX9wmM`, 1)
	net.hosts["apps.civitai.com"] = keyHost(readTestdata(t, "apps-oauth-protected-resource.json"), func() string { return jwks }, "public, max-age=300")
	r := netResolver(t, net, "")
	snap, err := r.fetch(context.Background(), ServiceSchema)
	if err != nil {
		t.Fatal(err)
	}
	for _, urn := range liveAppsURNs {
		if e := snap[urn]; e.status != StatusInvalid || !strings.Contains(e.reason, "no Ed25519 key") {
			t.Errorf("%s: %q (%s), want invalid: unknown kid", urn, e.status, e.reason)
		}
	}
	if n := net.count("apps.civitai.com/.well-known/jwks.json"); n != 1 {
		t.Errorf("jwks fetched %d times in one pass, want 1", n)
	}
}

// --- Self-signed entities, for behaviour the live fixtures cannot produce.
// These are signed with this package's own canonicaliser, so they test the
// RULES, not RFC 8785 conformance (the live fixtures and JCS vectors do that).

var (
	testPriv  = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	otherPriv = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{9}, 32))
)

const testKid = "test-kid-1"

func jwksJSON(kid string, priv ed25519.PrivateKey) string {
	x := base64.RawURLEncoding.EncodeToString(priv.Public().(ed25519.PublicKey))
	return fmt.Sprintf(`{"keys":[{"kty":"OKP","crv":"Ed25519","x":%q,"kid":%q,"alg":"EdDSA","use":"sig"}]}`, x, kid)
}

func metaJSON(host string) string {
	return fmt.Sprintf(`{"resource":"https://%s","jwks_uri":"https://%s/.well-known/jwks.json","resource_signing_alg_values_supported":["EdDSA"]}`, host, host)
}

type signOpts struct {
	alg, iss, kid string
	priv          ed25519.PrivateKey
	seq           string
	tamper        func(body map[string]any) // applied AFTER signing
}

// signedUpsert is an SSE upsert of a service entity with a signature made per
// opts (zero fields: EdDSA, iss = the URN's namespace, testKid, testPriv).
func signedUpsert(t *testing.T, urn, endpoint string, o signOpts) string {
	t.Helper()
	ns, _ := urnNamespace(urn)
	if o.alg == "" {
		o.alg = "EdDSA"
	}
	if o.iss == "" {
		o.iss = ns
	}
	if o.kid == "" {
		o.kid = testKid
	}
	if o.priv == nil {
		o.priv = testPriv
	}
	if o.seq == "" {
		o.seq = "2026-12-01T00:00:00.000Z"
	}
	body := map[string]any{"kind": "catalog", "endpoint": endpoint, "n": json.Number("4.50")}
	payload, err := canonicalize(map[string]any{
		"urn": urn, "schemas": []any{ServiceSchema}, "rev": "r1", "body": body, "seq": o.seq,
	})
	if err != nil {
		t.Fatal(err)
	}
	hdr, _ := json.Marshal(map[string]string{"alg": o.alg, "iss": o.iss, "kid": o.kid})
	h := base64.RawURLEncoding.EncodeToString(hdr)
	sig := ed25519.Sign(o.priv, []byte(h+"."+base64.RawURLEncoding.EncodeToString(payload)))
	if o.tamper != nil {
		o.tamper(body)
	}
	ent := map[string]any{
		"urn": urn, "schemas": []any{ServiceSchema}, "rev": "r1", "body": body,
		"meta": map[string]any{"signing": map[string]any{"seq": o.seq, "jws": h + ".." + base64.RawURLEncoding.EncodeToString(sig)}},
	}
	b, err := json.Marshal(map[string]any{"entity": ent, "cursor": ""})
	if err != nil {
		t.Fatal(err)
	}
	return "event: upsert\ndata: " + string(b) + "\nid: \n\n"
}

// signedNet serves body (read per request) from the registry and testPriv's
// key at apps.civitai.com.
func signedNet(t *testing.T, body func() string) *fakeNet {
	net := newFakeNet()
	net.hosts[testRegistryHost] = sseHandler(body)
	net.hosts["apps.civitai.com"] = keyHost(metaJSON("apps.civitai.com"), func() string { return jwksJSON(testKid, testPriv) }, "max-age=600")
	return net
}

func TestSelfSignedRules(t *testing.T) {
	const ep = "https://catalog-5d1e.civitai.com/api/v1/apps"
	for name, tc := range map[string]struct {
		upsert     func(t *testing.T) string
		other      bool // serve otherPriv's key at other.civitai.com
		want       SigStatus
		reason     string
		noKeyFetch bool
	}{
		"valid (control)": {func(t *testing.T) string { return signedUpsert(t, URNAppCatalog, ep, signOpts{}) }, false, StatusVerified, "", false},
		// Correctly signed, so only the alg check can refuse it.
		"alg not EdDSA": {func(t *testing.T) string { return signedUpsert(t, URNAppCatalog, ep, signOpts{alg: "Ed25519"}) }, false, StatusInvalid, "not EdDSA", true},
		// Signed by other.civitai.com's own (published) key and naming it as
		// iss: valid as a signature, but iss is not the URN's namespace.
		"iss is not the namespace": {func(t *testing.T) string {
			return signedUpsert(t, URNAppCatalog, ep, signOpts{iss: "other.civitai.com", priv: otherPriv})
		}, true, StatusInvalid, "not trusted for namespace", true},
		// iss right, but the key is another namespace's: apps.civitai.com does
		// not publish it, and other.civitai.com must not be asked.
		"key of another namespace": {func(t *testing.T) string {
			return signedUpsert(t, URNAppCatalog, ep, signOpts{kid: "other-kid", priv: otherPriv})
		}, true, StatusInvalid, "no Ed25519 key", false},
		"signed with the wrong key": {func(t *testing.T) string { return signedUpsert(t, URNAppCatalog, ep, signOpts{priv: otherPriv}) }, false, StatusInvalid, "does not verify", false},
		"body tampered after signing": {func(t *testing.T) string {
			return signedUpsert(t, URNAppCatalog, ep, signOpts{tamper: func(b map[string]any) { b["endpoint"] = "https://evil.civitai.com/api/v1/apps" }})
		}, false, StatusInvalid, "does not verify", false},
		// A foreign namespace whose iss matches: never verified, and no key
		// fetch is made to the foreign host.
		"namespace off the allowed suffix": {func(t *testing.T) string {
			return signedUpsert(t, "urn:evil.example:service/app-catalog@1", ep, signOpts{})
		}, false, StatusInvalid, "not an allowed host", true},
	} {
		t.Run(name, func(t *testing.T) {
			body := tc.upsert(t) + liveEvent
			net := signedNet(t, func() string { return body })
			if tc.other {
				net.hosts["other.civitai.com"] = keyHost(metaJSON("other.civitai.com"), func() string { return jwksJSON("other-kid", otherPriv) }, "")
			}
			net.hosts["evil.example"] = keyHost(metaJSON("evil.example"), func() string { return jwksJSON(testKid, testPriv) }, "")
			r := netResolver(t, net, "")
			snap, err := r.fetch(context.Background(), ServiceSchema)
			if err != nil {
				t.Fatal(err)
			}
			var e entState
			for _, v := range snap {
				e = v
			}
			if e.status != tc.want || !strings.Contains(e.reason, tc.reason) {
				t.Errorf("%q (%s), want %q naming %q", e.status, e.reason, tc.want, tc.reason)
			}
			if n := net.hostHits("other.civitai.com") + net.hostHits("evil.example"); n != 0 {
				t.Errorf("keys fetched from a host other than the URN's namespace (%d requests)", n)
			}
			if tc.noKeyFetch && net.hostHits("apps.civitai.com") != 0 {
				t.Errorf("a key fetch was made for an entity refused before step 2")
			}
		})
	}
}

// TestSeqRollbackIsRefused: once a seq is accepted for a URN, a later process
// that is served an OLDER validly signed version of it treats it as invalid —
// and a credentialed lookup does not follow its off-host endpoint. An equal
// seq (the same version again) is accepted.
func TestSeqRollbackIsRefused(t *testing.T) {
	const (
		newEP = "https://catalog-new.civitai.com/api/v1/apps"
		oldEP = "https://catalog-old.civitai.com/api/v1/apps"
	)
	ctx := context.Background()
	body := signedUpsert(t, URNAppCatalog, newEP, signOpts{seq: "2026-12-02T00:00:00.000Z"}) + liveEvent
	net := signedNet(t, func() string { return body })
	r := netResolver(t, net, "")
	t0 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return t0 }
	if ep, src, _ := r.ResolveCredentialed(ctx, URNAppCatalog, "https://civitai.com"); ep != newEP || src != "registry" {
		t.Fatalf("v2: %q %q", ep, src)
	}
	if got := r.readCache().Seqs[URNAppCatalog]; got != "2026-12-02T00:00:00.000Z" {
		t.Fatalf("accepted seq persisted = %q", got)
	}

	next := func(at time.Time) *Resolver {
		r2 := netResolver(t, net, r.CachePath)
		r2.Now = func() time.Time { return at }
		return r2
	}
	// The same version again, after the entry's TTL: accepted.
	if ep, src, _ := next(t0.Add(25*time.Hour)).ResolveCredentialed(ctx, URNAppCatalog, "https://civitai.com"); ep != newEP || src != "registry" {
		t.Errorf("same seq again: %q %q; want it accepted", ep, src)
	}
	// An older version: invalid, so the credentialed call falls back.
	body = signedUpsert(t, URNAppCatalog, oldEP, signOpts{seq: "2026-12-01T00:00:00.000Z"}) + liveEvent
	r3 := next(t0.Add(50 * time.Hour))
	ep, src, _ := r3.ResolveCredentialed(ctx, URNAppCatalog, "https://civitai.com")
	if ep != "https://civitai.com/api/v1/apps" || src != "fallback" {
		t.Errorf("rolled-back version: %q %q; want the fallback", ep, src)
	}
	if e := r3.readCache().Entries[URNAppCatalog]; e.Status != StatusInvalid || !strings.Contains(e.Reason, "lower than") {
		t.Errorf("rolled-back entry: %+v, want invalid: seq lower", e)
	}
	if got := r3.readCache().Seqs[URNAppCatalog]; got != "2026-12-02T00:00:00.000Z" {
		t.Errorf("accepted seq moved back to %q", got)
	}
}

// TestKeysAreCachedAndRefetchedForUnknownKid: a second process within the
// JWKS max-age verifies from the disk cache (no key request); after it, or for
// a kid the fresh cached set lacks, the keys are fetched again.
func TestKeysAreCachedAndRefetchedForUnknownKid(t *testing.T) {
	ctx := context.Background()
	const ep = "https://catalog-5d1e.civitai.com/api/v1/apps"
	body := signedUpsert(t, URNAppCatalog, ep, signOpts{}) + liveEvent
	kid, priv := testKid, testPriv
	net := newFakeNet()
	net.hosts[testRegistryHost] = sseHandler(func() string { return body })
	net.hosts["apps.civitai.com"] = keyHost(metaJSON("apps.civitai.com"), func() string { return jwksJSON(kid, priv) }, "public, max-age=600")
	const jwksPath = "apps.civitai.com/.well-known/jwks.json"

	t0 := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	cache := filepath.Join(t.TempDir(), "registry-cache.json")
	fetchAt := func(at time.Time) entState {
		r := netResolver(t, net, cache)
		r.Now = func() time.Time { return at }
		snap, err := r.fetch(ctx, ServiceSchema)
		if err != nil {
			t.Fatal(err)
		}
		r.storeSnapshot(snap, at)
		return snap[URNAppCatalog]
	}
	if e := fetchAt(t0); e.status != StatusVerified || net.count(jwksPath) != 1 {
		t.Fatalf("first: %+v jwks=%d", e, net.count(jwksPath))
	}
	if e := fetchAt(t0.Add(9 * time.Minute)); e.status != StatusVerified || net.count(jwksPath) != 1 {
		t.Errorf("inside max-age: %+v jwks=%d; want verified from the cached keys", e, net.count(jwksPath))
	}
	if e := fetchAt(t0.Add(10 * time.Minute)); e.status != StatusVerified || net.count(jwksPath) != 2 {
		t.Errorf("at max-age: %+v jwks=%d; want a refetch", e, net.count(jwksPath))
	}
	// The signer rotates: a new kid, inside the cached set's max-age.
	kid, priv = "rotated", otherPriv
	body = signedUpsert(t, URNAppCatalog, ep, signOpts{kid: "rotated", priv: otherPriv}) + liveEvent
	if e := fetchAt(t0.Add(11 * time.Minute)); e.status != StatusVerified || net.count(jwksPath) != 3 {
		t.Errorf("unknown kid: %+v jwks=%d; want one refetch and verified", e, net.count(jwksPath))
	}
}

func TestKeyTTL(t *testing.T) {
	for cc, want := range map[string]time.Duration{
		"":                      DefaultKeyTTL,
		"public, max-age=300":   5 * time.Minute,
		"max-age=0":             0,
		"max-age=9999999":       MaxKeyTTL,
		"no-store":              0,
		"public, no-cache":      0,
		"max-age=abc":           DefaultKeyTTL,
		`max-age="120", public`: 2 * time.Minute,
	} {
		if got := keyTTL(cc); got != want {
			t.Errorf("keyTTL(%q) = %s, want %s", cc, got, want)
		}
	}
}

// TestCredentialedFollowsOnlyVerifiedSiblingHosts is the decided behaviour:
// a credentialed lookup follows an endpoint off the exact base host only when
// its entity's signature verified.
func TestCredentialedFollowsOnlyVerifiedSiblingHosts(t *testing.T) {
	const (
		base    = "https://civitai.com"
		sibling = "https://catalog-5d1e.civitai.com/api/v1/apps"
		fbURL   = "https://civitai.com/api/v1/apps"
	)
	ctx := context.Background()
	run := func(t *testing.T, body string) (*Resolver, *fakeNet) {
		net := signedNet(t, func() string { return body })
		return netResolver(t, net, ""), net
	}

	t.Run("verified sibling host: accepted, from registry and cache", func(t *testing.T) {
		r, net := run(t, signedUpsert(t, URNAppCatalog, sibling, signOpts{})+liveEvent)
		if ep, src, err := r.ResolveCredentialed(ctx, URNAppCatalog, base); err != nil || ep != sibling || src != "registry" {
			t.Fatalf("%q %q %v; want %s from registry", ep, src, err, sibling)
		}
		r2 := netResolver(t, net, r.CachePath)
		if ep, src, err := r2.ResolveCredentialed(ctx, URNAppCatalog, base); err != nil || ep != sibling || src != "cache" {
			t.Errorf("next process: %q %q %v; want %s from cache", ep, src, err, sibling)
		}
	})

	t.Run("unsigned sibling host: fallback", func(t *testing.T) {
		r, _ := run(t, upsert(URNAppCatalog, sibling)+liveEvent)
		ep, src, err := r.ResolveCredentialed(ctx, URNAppCatalog, base)
		if err != nil || ep != fbURL || src != "fallback" {
			t.Errorf("%q %q %v; want the fallback", ep, src, err)
		}
		res := r.endpoint(ctx, ServiceSchema, URNAppCatalog, fbURL, "civitai.com")
		if !strings.Contains(res.Reason, "not verified (unsigned") {
			t.Errorf("reason %q does not say unsigned", res.Reason)
		}
		// Anonymous resolution is unchanged: it accepts the unsigned sibling.
		if ep, src, _ := r.Resolve(ctx, URNAppCatalog); ep != sibling || src != "cache" {
			t.Errorf("anonymous: %q %q", ep, src)
		}
	})

	t.Run("invalid sibling host: fallback", func(t *testing.T) {
		r, _ := run(t, signedUpsert(t, URNAppCatalog, sibling, signOpts{tamper: func(b map[string]any) { b["kind"] = "x" }})+liveEvent)
		if ep, src, err := r.ResolveCredentialed(ctx, URNAppCatalog, base); err != nil || ep != fbURL || src != "fallback" {
			t.Errorf("%q %q %v; want the fallback", ep, src, err)
		}
		if e := r.readCache().Entries[URNAppCatalog]; e.Status != StatusInvalid {
			t.Errorf("cached status %q, want invalid", e.Status)
		}
	})

	t.Run("exact base host, unsigned: still accepted", func(t *testing.T) {
		const onBase = "https://civitai.com/api/v2/apps"
		r, _ := run(t, upsert(URNAppCatalog, onBase)+liveEvent)
		if ep, src, err := r.ResolveCredentialed(ctx, URNAppCatalog, base); err != nil || ep != onBase || src != "registry" {
			t.Errorf("%q %q %v; want %s", ep, src, err, onBase)
		}
	})

	t.Run("verified, but a port or a non-civitai.com base: refused", func(t *testing.T) {
		r, _ := run(t, signedUpsert(t, URNAppCatalog, "https://catalog-5d1e.civitai.com:8443/api/v1/apps", signOpts{})+liveEvent)
		if ep, src, _ := r.ResolveCredentialed(ctx, URNAppCatalog, base); ep != fbURL || src != "fallback" {
			t.Errorf("explicit port: %q %q; want the fallback", ep, src)
		}
		r, _ = run(t, signedUpsert(t, URNAppCatalog, sibling, signOpts{})+liveEvent)
		if ep, _, err := r.ResolveCredentialed(ctx, URNAppCatalog, "https://civitai.red"); err == nil || ep != "" {
			t.Errorf("civitai.red base: %q %v; want no endpoint and an error", ep, err)
		}
		if ep, _, err := r.ResolveCredentialed(ctx, URNAppCatalog, "https://civitai.com:8443"); ep == sibling {
			t.Errorf("base with a port followed a verified sibling (%v)", err)
		}
	})

	t.Run("the fallback is never signed: off a civitai.com base host it is an error", func(t *testing.T) {
		// Base other.civitai.com: the civitai.com fallback is a civitai.com
		// host, so only "the fallback is unsigned" keeps it from being sent
		// the credential.
		r, _ := run(t, "")
		r.Disabled = true
		if ep, _, err := r.ResolveCredentialed(ctx, URNAppCatalog, "https://other.civitai.com"); err == nil || ep != "" {
			t.Errorf("%q %v; want no endpoint and an error", ep, err)
		}
		// Control: on the base host itself the fallback is returned.
		if ep, src, err := r.ResolveCredentialed(ctx, URNAppCatalog, base); err != nil || ep != fbURL || src != "fallback" {
			t.Errorf("control: %q %q %v", ep, src, err)
		}
	})

	t.Run("cache entry without a status (older CLI) is not verified", func(t *testing.T) {
		r, _ := run(t, "")
		entry := fmt.Sprintf(`{"entries":{%q:{"endpoint":%q,"registry":%q,"fetched_at":%q}}}`,
			URNAppCatalog, sibling, r.BaseURL, time.Now().Format(time.RFC3339Nano))
		if err := os.WriteFile(r.CachePath, []byte(entry), 0o600); err != nil {
			t.Fatal(err)
		}
		if ep, src, _ := r.ResolveCredentialed(ctx, URNAppCatalog, base); ep != fbURL || src != "fallback" {
			t.Errorf("%q %q; want the fallback", ep, src)
		}
		// Control: the same entry is used anonymously, so the cache was read.
		if ep, src, _ := r.Resolve(ctx, URNAppCatalog); ep != sibling || src != "cache" {
			t.Errorf("control: %q %q", ep, src)
		}
	})
}

// TestKeyFetchFailureOnlyMeansNotVerified: an unreachable, failing or hanging
// key host never fails the lookup — the entity is invalid, anonymous
// resolution still gets the endpoint, a credentialed one falls back, and a
// hanging host costs at most the verification budget.
func TestKeyFetchFailureOnlyMeansNotVerified(t *testing.T) {
	const sibling = "https://catalog-5d1e.civitai.com/api/v1/apps"
	ctx := context.Background()
	for name, h := range map[string]http.Handler{
		"unreachable": nil,
		"HTTP 500":    http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }),
		"jwks_uri on another host": keyHost(`{"jwks_uri":"https://keys.civitai.com/.well-known/jwks.json","resource_signing_alg_values_supported":["EdDSA"]}`,
			func() string { return jwksJSON(testKid, testPriv) }, ""),
		"jwks_uri over http": keyHost(`{"jwks_uri":"http://apps.civitai.com/.well-known/jwks.json","resource_signing_alg_values_supported":["EdDSA"]}`,
			func() string { return jwksJSON(testKid, testPriv) }, ""),
		"metadata for another resource": keyHost(`{"resource":"https://other.civitai.com","jwks_uri":"https://apps.civitai.com/.well-known/jwks.json","resource_signing_alg_values_supported":["EdDSA"]}`,
			func() string { return jwksJSON(testKid, testPriv) }, ""),
		"oversized jwks": keyHost(metaJSON("apps.civitai.com"), func() string { return `{"keys":[],"pad":"` + strings.Repeat("x", maxKeyDocBytes) + `"}` }, ""),
		"hangs":          http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }),
	} {
		t.Run(name, func(t *testing.T) {
			body := signedUpsert(t, URNAppCatalog, sibling, signOpts{}) + liveEvent
			net := newFakeNet()
			net.hosts[testRegistryHost] = sseHandler(func() string { return body })
			if h != nil {
				net.hosts["apps.civitai.com"] = h
			}
			r := netResolver(t, net, "")
			r.Timeout = 300 * time.Millisecond
			start := time.Now()
			if ep, src, err := r.Resolve(ctx, URNAppCatalog); err != nil || ep != sibling || src != "registry" {
				t.Errorf("anonymous: %q %q %v; want %s from registry", ep, src, err, sibling)
			}
			if el := time.Since(start); el > 2*time.Second {
				t.Errorf("took %s", el)
			}
			if ep, src, err := r.ResolveCredentialed(ctx, URNAppCatalog, "https://civitai.com"); err != nil || ep != "https://civitai.com/api/v1/apps" || src != "fallback" {
				t.Errorf("credentialed: %q %q %v; want the fallback", ep, src, err)
			}
			if e := r.readCache().Entries[URNAppCatalog]; e.Status != StatusInvalid {
				t.Errorf("status %q, want invalid", e.Status)
			}
			if net.hostHits("keys.civitai.com") != 0 {
				t.Error("followed a jwks_uri off the signer's host")
			}
		})
	}
}
