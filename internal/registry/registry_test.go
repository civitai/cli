package registry

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testURN      = "urn:apps.civitai.com:service/app-search@1"
	testFallback = "https://fallback.example.invalid/search"
	// liveEndpoint is deliberately NOT the fallback and NOT the production
	// endpoint, so a resolver that hardcodes either cannot pass.
	liveEndpoint = "https://search-7f3a.apps.civitai.com/search"
)

func upsert(urn, endpoint string) string {
	return fmt.Sprintf("event: upsert\ndata: {\"entity\":{\"urn\":%q,\"schemas\":[%q],\"rev\":\"r1\",\"body\":{\"kind\":\"search\",\"endpoint\":%q}},\"cursor\":\"\"}\nid: \n\n",
		urn, ServiceSchema, endpoint)
}

const liveEvent = "event: live\ndata: {\"cursor\":\"c1\"}\nid: c1\n\n"

// server serves body as an SSE stream and counts requests. When hold is true it
// keeps the stream open after writing body (a live registry never closes).
func server(t *testing.T, status int, body string, hold bool) (*httptest.Server, *int32) {
	t.Helper()
	var n int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&n, 1)
		if r.URL.Path != "/subscribe" {
			t.Errorf("path = %q, want /subscribe", r.URL.Path)
		}
		if got := r.URL.Query().Get("schema"); got != ServiceSchema {
			t.Errorf("schema = %q", got)
		}
		// One subscribe serves every URN: the whole schema is read, so the
		// request names no urn.
		if r.URL.Query().Has("urn") {
			t.Errorf("urn = %q, want no urn filter", r.URL.Query().Get("urn"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hold {
			<-r.Context().Done()
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func resolver(t *testing.T, base string) *Resolver {
	t.Helper()
	t.Setenv(EnvDisable, "")
	t.Setenv(EnvBaseURL, base)
	r := New(filepath.Join(t.TempDir(), "registry-cache.json"))
	r.Timeout = 2 * time.Second
	return r
}

func TestEndpointHappyPathReadsSnapshotUpToLive(t *testing.T) {
	// The stream stays open after live, as the real registry's does: the
	// resolver must stop at live rather than wait for EOF.
	body := ": keepalive\n\n" +
		upsert("urn:apps.civitai.com:service/app-data@1", "https://apps.civitai.com/data/v1") +
		upsert(testURN, liveEndpoint) + liveEvent
	srv, n := server(t, 200, body, true)
	r := resolver(t, srv.URL)
	start := time.Now()
	got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback)
	if got.URL != liveEndpoint || got.Source != SourceRegistry {
		t.Fatalf("got %+v, want %s from registry", got, liveEndpoint)
	}
	if el := time.Since(start); el > time.Second {
		t.Errorf("took %s: did not stop at live", el)
	}
	if *n != 1 {
		t.Errorf("requests = %d, want 1", *n)
	}
}

func TestEndpointFallsBack(t *testing.T) {
	cases := []struct {
		name, body string
		status     int
		hold       bool
		reason     string
	}{
		{"timeout: no live ever", upsert(testURN, liveEndpoint), 200, true, "timed out"},
		{"non-200", `{"error":"bad_request"}`, 400, false, "HTTP 400"},
		{"missing entity", upsert("urn:apps.civitai.com:service/app-data@1", "https://apps.civitai.com/data/v1") + liveEvent, 200, false, "does not advertise"},
		{"deleted after upsert", upsert(testURN, liveEndpoint) + "event: delete\ndata: {\"urn\":\"" + testURN + "\",\"cursor\":\"\"}\n\n" + liveEvent, 200, false, "does not advertise"},
		{"non-https endpoint", upsert(testURN, "http://apps.civitai.com/search") + liveEvent, 200, false, "not https"},
		{"foreign host", upsert(testURN, "https://apps.civitai.com.evil.example/search") + liveEvent, 200, false, "not on an allowed suffix"},
		{"suffix without dot boundary", upsert(testURN, "https://notcivitai.com/search") + liveEvent, 200, false, "not on an allowed suffix"},
		{"userinfo", upsert(testURN, "https://user@apps.civitai.com/search") + liveEvent, 200, false, "userinfo"},
		{"malformed upsert", "event: upsert\ndata: {not json\n\n" + liveEvent, 200, false, "malformed"},
		{"end before live", "event: end\ndata: {}\n\n", 200, false, "ended"},
		{"error event", "event: error\ndata: {\"error\":\"x\"}\n\n", 200, false, "error event"},
		{"closed before live", upsert(testURN, liveEndpoint), 200, false, "closed before live"},
		{"empty endpoint", upsert(testURN, "") + liveEvent, 200, false, "no endpoint"},
		{"right URN without the service schema", fmt.Sprintf("event: upsert\ndata: {\"entity\":{\"urn\":%q,\"schemas\":[\"urn:schema:apps.civitai.com:other@v1\"],\"body\":{\"endpoint\":%q}}}\n\n", testURN, liveEndpoint) + liveEvent, 200, false, "does not carry schema"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := server(t, tc.status, tc.body, tc.hold)
			r := resolver(t, srv.URL)
			r.Timeout = 300 * time.Millisecond
			got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback)
			if got.URL != testFallback || got.Source != SourceFallback {
				t.Fatalf("got %+v, want fallback", got)
			}
			if !strings.Contains(got.Reason, tc.reason) {
				t.Errorf("reason %q does not name %q", got.Reason, tc.reason)
			}
			// A rejected or missing endpoint is never cached. (A successful
			// subscribe still caches the snapshot's OTHER valid entities, and
			// a failed read leaves a negative marker; neither is an entry for
			// this URN.)
			if e, ok := r.readCache().Entries[testURN]; ok {
				t.Errorf("fallback cached an entry for %s: %+v", testURN, e)
			}
		})
	}
}

func TestEndpointUnreachableRegistryFallsBack(t *testing.T) {
	r := resolver(t, "http://127.0.0.1:1")
	got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback)
	if got.URL != testFallback || got.Source != SourceFallback || !strings.Contains(got.Reason, "unreachable") {
		t.Fatalf("got %+v", got)
	}
}

func TestEndpointDisabledMakesNoRequest(t *testing.T) {
	srv, n := server(t, 200, upsert(testURN, liveEndpoint)+liveEvent, false)
	r := resolver(t, srv.URL)
	t.Setenv(EnvDisable, "1")
	r = New(r.CachePath)
	got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback)
	if got.URL != testFallback || got.Source != SourceFallback {
		t.Fatalf("got %+v", got)
	}
	if *n != 0 {
		t.Errorf("requests = %d, want 0 when disabled", *n)
	}
}

func TestEndpointCacheHitAvoidsNetwork(t *testing.T) {
	srv, n := server(t, 200, upsert(testURN, liveEndpoint)+liveEvent, false)
	r := resolver(t, srv.URL)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }

	if got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback); got.Source != SourceRegistry {
		t.Fatalf("first: %+v", got)
	}
	now = now.Add(23 * time.Hour)
	got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback)
	if got.URL != liveEndpoint || got.Source != SourceCache {
		t.Fatalf("second: %+v, want cache hit", got)
	}
	if *n != 1 {
		t.Fatalf("requests = %d after a cache hit, want 1", *n)
	}
	// Past the TTL it asks again.
	now = now.Add(2 * time.Hour)
	if got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback); got.Source != SourceRegistry {
		t.Fatalf("after TTL: %+v", got)
	}
	if *n != 2 {
		t.Errorf("requests = %d after TTL, want 2", *n)
	}
}

func TestEndpointCacheIsKeyedByRegistry(t *testing.T) {
	srv, n := server(t, 200, upsert(testURN, liveEndpoint)+liveEvent, false)
	r := resolver(t, srv.URL)
	if got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback); got.Source != SourceRegistry {
		t.Fatalf("first: %+v", got)
	}
	r.BaseURL = "http://127.0.0.1:1"
	got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback)
	if got.Source != SourceFallback {
		t.Fatalf("another registry served the first one's cached answer: %+v", got)
	}
	if *n != 1 {
		t.Errorf("requests = %d", *n)
	}
}

func TestEndpointTamperedCacheIsRevalidated(t *testing.T) {
	srv, n := server(t, 200, upsert(testURN, liveEndpoint)+liveEvent, false)
	r := resolver(t, srv.URL)
	now := time.Now()
	evil := fmt.Sprintf(`{"entries":{%q:{"endpoint":"https://evil.example/search","registry":%q,"fetched_at":%q}}}`,
		testURN, r.BaseURL, now.Format(time.RFC3339Nano))
	if err := os.WriteFile(r.CachePath, []byte(evil), 0o600); err != nil {
		t.Fatal(err)
	}
	got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback)
	if got.URL != liveEndpoint || got.Source != SourceRegistry {
		t.Fatalf("got %+v: a foreign cached endpoint was used", got)
	}
	if *n != 1 {
		t.Errorf("requests = %d", *n)
	}
}

func TestValidateHostSuffix(t *testing.T) {
	r := New("")
	for ep, ok := range map[string]bool{
		"https://apps.civitai.com/search":       true,
		"https://civitai.com/x":                 true,
		"https://APPS.CIVITAI.COM/search":       true,
		"https://apps.civitai.com:8443/search":  true,
		"https://civitai.com.evil.example/x":    false,
		"https://evilcivitai.com/x":             false,
		"http://apps.civitai.com/search":        false,
		"//apps.civitai.com/search":             false,
		"https://u:p@apps.civitai.com/search":   false,
		"https:///search":                       false,
		"javascript:alert(1)":                   false,
		"https://apps.civitai.com.:443/search?": false,
	} {
		if err := r.validate(ep); (err == nil) != ok {
			t.Errorf("validate(%q) err=%v, want ok=%v", ep, err, ok)
		}
	}
}

// TestEndpointFutureCacheEntryIsRejected: a fetched_at in the future (clock
// skew, or a hand-edited file) would otherwise be trusted for TTL + skew; it is
// treated as no entry and the registry is asked.
func TestEndpointFutureCacheEntryIsRejected(t *testing.T) {
	srv, n := server(t, 200, upsert(testURN, liveEndpoint)+liveEvent, false)
	r := resolver(t, srv.URL)
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return now }
	// A valid allowlisted endpoint, distinct from what the registry says, so
	// only the fetched_at check can reject it.
	const cachedEP = "https://cached-91c2.apps.civitai.com/search"
	entry := fmt.Sprintf(`{"entries":{%q:{"endpoint":%q,"registry":%q,"fetched_at":%q}}}`,
		testURN, cachedEP, r.BaseURL, now.Add(time.Hour).Format(time.RFC3339Nano))
	if err := os.WriteFile(r.CachePath, []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback)
	if got.URL != liveEndpoint || got.Source != SourceRegistry {
		t.Fatalf("got %+v: a future-dated cache entry was used", got)
	}
	if *n != 1 {
		t.Errorf("requests = %d, want 1", *n)
	}
	// Control: the same entry dated 1h in the PAST is served from the cache.
	entry = strings.Replace(entry, now.Add(time.Hour).Format(time.RFC3339Nano), now.Add(-time.Hour).Format(time.RFC3339Nano), 1)
	if err := os.WriteFile(r.CachePath, []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback); got.URL != cachedEP || got.Source != SourceCache {
		t.Fatalf("control: got %+v, want the past-dated entry from cache", got)
	}
}

// TestForgetDropsOnlyThatURN: Forget removes the URN's entry and keeps others.
func TestForgetDropsOnlyThatURN(t *testing.T) {
	srv, n := server(t, 200, upsert(testURN, liveEndpoint)+liveEvent, false)
	r := resolver(t, srv.URL)
	now := time.Now()
	r.storeSnapshot(map[string]entState{"urn:other": {endpoint: "https://other.civitai.com/x", schemaOK: true}}, now)
	if got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback); got.Source != SourceRegistry {
		t.Fatalf("first: %+v", got)
	}
	r.Forget(testURN)
	c := r.readCache()
	if _, ok := c.Entries[testURN]; ok {
		t.Errorf("Forget left %s in the cache", testURN)
	}
	if _, ok := c.Entries["urn:other"]; !ok {
		t.Errorf("Forget dropped an unrelated entry: %+v", c.Entries)
	}
	if got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback); got.Source != SourceRegistry || *n != 2 {
		t.Errorf("after Forget: %+v requests=%d, want a fresh registry read", got, *n)
	}
}

// TestRegistryRefusesCrossHostRedirect: the resolver's production client does
// not follow the registry off its own host. The control (same-host redirect)
// shows redirects are followed at all.
func TestRegistryRefusesCrossHostRedirect(t *testing.T) {
	var foreign int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&foreign, 1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(upsert(testURN, liveEndpoint) + liveEvent))
	}))
	t.Cleanup(other.Close)
	// other listens on 127.0.0.1 too; "localhost" makes it a different host.
	otherURL := strings.Replace(other.URL, "127.0.0.1", "localhost", 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subscribe":
			http.Redirect(w, r, otherURL+"/subscribe?"+r.URL.RawQuery, http.StatusFound)
		case "/same/subscribe":
			http.Redirect(w, r, "/subscribe2?"+r.URL.RawQuery, http.StatusFound)
		case "/subscribe2":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(upsert(testURN, liveEndpoint) + liveEvent))
		}
	}))
	t.Cleanup(srv.Close)

	r := resolver(t, srv.URL)
	got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback)
	if got.Source != SourceFallback || !strings.Contains(got.Reason, "cross-host redirect") {
		t.Errorf("got %+v, want fallback naming the refused cross-host redirect", got)
	}
	if foreign != 0 {
		t.Errorf("the foreign host was reached %d times", foreign)
	}

	r = resolver(t, srv.URL+"/same")
	if got := r.Endpoint(context.Background(), ServiceSchema, testURN, testFallback); got.URL != liveEndpoint || got.Source != SourceRegistry {
		t.Errorf("control: same-host redirect not followed: %+v", got)
	}
}

func TestCheckRedirect(t *testing.T) {
	mk := func(u string) *http.Request {
		req, err := http.NewRequest(http.MethodGet, u, nil)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	from := []*http.Request{mk("https://registry.civitai.com/subscribe")}
	for target, want := range map[string]string{
		"https://registry.civitai.com/other":  "",
		"https://REGISTRY.civitai.com/other":  "",
		"http://registry.civitai.com/other":   "https to http",
		"https://evil.example/subscribe":      "cross-host",
		"https://registry.civitai.com:8443/x": "cross-host",
		"https://apps.civitai.com/subscribe":  "cross-host",
	} {
		err := CheckRedirect(mk(target), from)
		if want == "" {
			if err != nil {
				t.Errorf("%s: refused (%v), want followed", target, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err=%v, want %q", target, err, want)
		}
	}
	many := make([]*http.Request, 10)
	for i := range many {
		many[i] = from[0]
	}
	if err := CheckRedirect(mk("https://registry.civitai.com/x"), many); err == nil {
		t.Error("an 11th hop was followed")
	}
}
