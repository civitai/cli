package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/civitai/cli/internal/registry"
)

// appSearchRig is a registry and a search service, both reached by https
// hostnames on civitai.com, so the PRODUCTION host allowlist runs unchanged:
// every dial goes to one local TLS server that routes on the Host header.
type appSearchRig struct {
	mu       sync.Mutex
	searches []string // Host + RequestURI of every search request
	authSeen []string
	registry int
	// searchFail, keyed by search Host, is how that host answers instead of
	// the hit list: an HTTP status, or failAbort to drop the connection with
	// no HTTP answer. redirectTo, keyed by search Host + path, makes that
	// request 302 there.
	searchFail map[string]int
	redirectTo map[string]string
	cachePath  string
}

const failAbort = -1

const (
	rigRegistryHost = "registry-rig.civitai.com"
	// rigSearchHost is NOT the fallback host, so a command that ignored the
	// resolver and used the fallback cannot satisfy the positive control.
	rigSearchHost = "search-rig.apps.civitai.com"
)

func newAppSearchRig(t *testing.T, advertised string) *appSearchRig {
	t.Helper()
	rig := &appSearchRig{searchFail: map[string]int{}, redirectTo: map[string]string{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rig.mu.Lock()
		defer rig.mu.Unlock()
		switch r.Host {
		case rigRegistryHost:
			rig.registry++
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "event: upsert\ndata: {\"entity\":{\"urn\":%q,\"schemas\":[%q],\"rev\":\"r\",\"body\":{\"endpoint\":%q}},\"cursor\":\"\"}\n\n",
				appSearchURN, registry.ServiceSchema, advertised)
			fmt.Fprint(w, "event: live\ndata: {\"cursor\":\"c\"}\n\n")
		default:
			rig.searches = append(rig.searches, r.Host+r.URL.RequestURI())
			rig.authSeen = append(rig.authSeen, r.Header.Get("Authorization"))
			if loc, ok := rig.redirectTo[r.Host+r.URL.Path]; ok {
				http.Redirect(w, r, loc, http.StatusFound)
				return
			}
			switch code := rig.searchFail[r.Host]; code {
			case 0:
			case failAbort:
				panic(http.ErrAbortHandler)
			default:
				w.WriteHeader(code)
				return
			}
			_, _ = w.Write([]byte(`{"results":[{"urn":"urn:apps.civitai.com:app/pano","slug":"pano","name":"Panorama","kind":"onsite","category":"generation","creator":"zed"}]}`))
		}
	}))
	t.Cleanup(srv.Close)

	addr := srv.Listener.Addr().String()
	client := srv.Client()
	tr := client.Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = tr.TLSClientConfig.Clone()
	tr.TLSClientConfig.ServerName = "example.com" // httptest's certificate name
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}

	cachePath := filepath.Join(t.TempDir(), registryCacheName)
	rig.cachePath = cachePath
	origR, origT := newAppSearchResolver, appSearchTransport
	t.Cleanup(func() { newAppSearchResolver, appSearchTransport = origR, origT })
	t.Setenv(registry.EnvBaseURL, "https://"+rigRegistryHost)
	t.Setenv(registry.EnvDisable, "")
	t.Setenv("CIVITAI_TOKEN", "tok-must-not-leak")
	newAppSearchResolver = func() *registry.Resolver {
		r := registry.New(cachePath)
		// Only the transport is swapped: the production client (and its
		// redirect policy) stays.
		r.HTTPClient.Transport = tr
		return r
	}
	appSearchTransport = tr
	return rig
}

// TestAppSearchUsesTheRegistryEndpoint is the positive control: the endpoint
// the registry advertises is the one the command requests.
func TestAppSearchUsesTheRegistryEndpoint(t *testing.T) {
	rig := newAppSearchRig(t, "https://"+rigSearchHost+"/search")
	out, errOut, err := run(t, "app", "search", "pano", "studio", "--kind", "onsite", "--limit", "5", "--verbose")
	if err != nil {
		t.Fatalf("app search: %v\n%s", err, errOut)
	}
	if rig.registry != 1 {
		t.Errorf("registry requests = %d, want 1", rig.registry)
	}
	if len(rig.searches) != 1 {
		t.Fatalf("search requests = %v, want 1", rig.searches)
	}
	got := rig.searches[0]
	if !strings.HasPrefix(got, rigSearchHost+"/search?") {
		t.Errorf("search went to %q, want the registry-advertised %s/search", got, rigSearchHost)
	}
	for _, want := range []string{"q=pano+studio", "kind=onsite", "limit=5"} {
		if !strings.Contains(got, want) {
			t.Errorf("search %q missing %s", got, want)
		}
	}
	if rig.authSeen[0] != "" {
		t.Errorf("a credential was sent to the discovered endpoint: %q", rig.authSeen[0])
	}
	if !strings.Contains(errOut, "app-search endpoint: https://"+rigSearchHost+"/search (source: registry)") {
		t.Errorf("--verbose did not report the registry endpoint:\n%s", errOut)
	}
	if !strings.Contains(out, "Panorama") || !strings.Contains(out, "pano") {
		t.Errorf("output missing the hit:\n%s", out)
	}

	// Second run: served from the cache, no registry request.
	if _, errOut, err = run(t, "app", "search", "pano", "--verbose"); err != nil {
		t.Fatalf("second: %v", err)
	}
	if rig.registry != 1 || len(rig.searches) != 2 || !strings.HasPrefix(rig.searches[1], rigSearchHost+"/") {
		t.Errorf("cache run: registry=%d searches=%v", rig.registry, rig.searches)
	}
	if !strings.Contains(errOut, "(source: cache)") {
		t.Errorf("second run not from cache:\n%s", errOut)
	}
}

// TestAppSearchForeignEndpointFallsBack: a registry advertising a non-civitai
// host is not followed; the command uses the fallback URL and still succeeds.
func TestAppSearchForeignEndpointFallsBack(t *testing.T) {
	rig := newAppSearchRig(t, "https://search.evil.example/search")
	_, errOut, err := run(t, "app", "search", "x", "--verbose")
	if err != nil {
		t.Fatalf("app search must not fail on a bad registry answer: %v", err)
	}
	if len(rig.searches) != 1 || !strings.HasPrefix(rig.searches[0], "apps.civitai.com/search?") {
		t.Errorf("searches = %v, want the fallback apps.civitai.com/search", rig.searches)
	}
	if !strings.Contains(errOut, "source: fallback") || !strings.Contains(errOut, "not on an allowed suffix") {
		t.Errorf("--verbose did not report the fallback:\n%s", errOut)
	}
}

// TestAppSearchDisabledDiscoveryUsesFallback: CIVITAI_NO_REGISTRY=1 makes no
// registry request at all.
func TestAppSearchDisabledDiscoveryUsesFallback(t *testing.T) {
	rig := newAppSearchRig(t, "https://"+rigSearchHost+"/search")
	t.Setenv(registry.EnvDisable, "1")
	if _, _, err := run(t, "app", "search", "x", "--json"); err != nil {
		t.Fatalf("app search: %v", err)
	}
	if rig.registry != 0 {
		t.Errorf("registry requests = %d with discovery disabled", rig.registry)
	}
	if len(rig.searches) != 1 || !strings.HasPrefix(rig.searches[0], "apps.civitai.com/search") {
		t.Errorf("searches = %v", rig.searches)
	}
}

func TestAppSearchRejectsBadKind(t *testing.T) {
	newAppSearchRig(t, "https://"+rigSearchHost+"/search")
	if _, _, err := run(t, "app", "search", "--kind", "all"); err == nil {
		t.Fatal("--kind all is not a value the service documents; want a usage error")
	}
}

// TestAppSearchSanitizesServerText: every table cell is search-service text,
// so each goes through safeTermSingle — an invisible-class rune is stripped and
// a newline cannot forge a row.
func TestAppSearchSanitizesServerText(t *testing.T) {
	c, out, _ := genCmd("")
	printAppSearch(c, []appSearchHit{{
		Name:     hostileField("asname") + "\nFORGED-ROW",
		Slug:     hostileField("asslug"),
		Kind:     hostileField("askind"),
		Category: hostileField("ascat"),
		Creator:  hostileField("ascreator") + "\tFORGED-CELL",
	}})
	got := out.String()
	for _, label := range []string{"asname", "asslug", "askind", "ascat", "ascreator"} {
		if !strings.Contains(got, wantStripped(label)) {
			t.Errorf("cell %s not rendered stripped:\n%q", label, got)
		}
	}
	if strings.Contains(got, classProbe) {
		t.Errorf("invisible-class probe reached the terminal:\n%q", got)
	}
	if n := strings.Count(got, "\n"); n != 2 {
		t.Errorf("%d lines, want header + 1 row (a server newline forged a row):\n%s", n, got)
	}
}

// TestAppSearchVerboseSanitizesTheEndpoint: the --verbose line quotes the
// registry-supplied endpoint; a bidi override in its path must not reach the
// terminal.
func TestAppSearchVerboseSanitizesTheEndpoint(t *testing.T) {
	newAppSearchRig(t, "https://"+rigSearchHost+"/search\u202e")
	_, errOut, err := run(t, "app", "search", "x", "--verbose")
	if err != nil {
		t.Fatalf("app search: %v", err)
	}
	if !strings.Contains(errOut, "(source: registry)") {
		t.Fatalf("the hostile endpoint was not taken from the registry, so this test reaches nothing:\n%s", errOut)
	}
	if strings.ContainsRune(errOut, '\u202e') {
		t.Errorf("a bidi override from the registry reached the terminal:\n%q", errOut)
	}
}

// cachedURNs lists the URNs in the rig's registry cache file.
func (rig *appSearchRig) cachedURNs(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(rig.cachePath)
	if err != nil {
		t.Fatalf("read cache: %v", err)
	}
	var c struct {
		Entries map[string]json.RawMessage `json:"entries"`
	}
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatalf("parse cache: %v", err)
	}
	var out []string
	for k := range c.Entries {
		out = append(out, k)
	}
	return out
}

// TestAppSearchDownEndpointRetriesAtFallback: a discovered endpoint that
// answers 5xx, or no HTTP answer at all, is retried ONCE at the fallback, and
// its cache entry is dropped so the next run asks the registry again.
func TestAppSearchDownEndpointRetriesAtFallback(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail int
	}{{"503", http.StatusServiceUnavailable}, {"500", http.StatusInternalServerError}, {"connection dropped", failAbort}} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newAppSearchRig(t, "https://"+rigSearchHost+"/search")
			rig.searchFail[rigSearchHost] = tc.fail
			out, errOut, err := run(t, "app", "search", "pano", "--verbose")
			if err != nil {
				t.Fatalf("app search must succeed via the fallback: %v\n%s", err, errOut)
			}
			if len(rig.searches) != 2 ||
				!strings.HasPrefix(rig.searches[0], rigSearchHost+"/search?") ||
				!strings.HasPrefix(rig.searches[1], "apps.civitai.com/search?q=pano") {
				t.Errorf("searches = %v, want the discovered host then the fallback", rig.searches)
			}
			if !strings.Contains(out, "Panorama") {
				t.Errorf("output missing the fallback's hit:\n%s", out)
			}
			if got := rig.cachedURNs(t); len(got) != 0 {
				t.Errorf("cache still holds %v after the endpoint failed", got)
			}
		})
	}
}

// TestAppSearchClientErrorIsNotRetried is the control for the fallback retry:
// a 4xx from the discovered endpoint is the service's real answer, so the
// command fails, makes no second request, and keeps the cache entry.
func TestAppSearchClientErrorIsNotRetried(t *testing.T) {
	rig := newAppSearchRig(t, "https://"+rigSearchHost+"/search")
	rig.searchFail[rigSearchHost] = http.StatusBadRequest
	_, _, err := run(t, "app", "search", "pano")
	if err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("err = %v, want the service's HTTP 400", err)
	}
	if len(rig.searches) != 1 {
		t.Errorf("searches = %v, want exactly the one to the discovered host", rig.searches)
	}
	if got := rig.cachedURNs(t); len(got) != 1 || got[0] != appSearchURN {
		t.Errorf("cache = %v, want the %s entry kept", got, appSearchURN)
	}
}

// TestAppSearchRefusesCrossHostRedirect: the search client does not follow a
// redirect off the discovered host (the rig routes EVERY host to one server,
// so a followed redirect would show up as a search on the foreign host).
func TestAppSearchRefusesCrossHostRedirect(t *testing.T) {
	rig := newAppSearchRig(t, "https://"+rigSearchHost+"/search")
	rig.redirectTo[rigSearchHost+"/search"] = "https://redirect-target.civitai.com/search"
	_, errOut, err := run(t, "app", "search", "pano", "--verbose")
	if err != nil {
		t.Fatalf("app search: %v\n%s", err, errOut)
	}
	for _, s := range rig.searches {
		if strings.HasPrefix(s, "redirect-target.civitai.com") {
			t.Errorf("followed a cross-host redirect: searches = %v", rig.searches)
		}
	}
	if !strings.Contains(errOut, "cross-host redirect") {
		t.Errorf("--verbose did not name the refused redirect:\n%s", errOut)
	}
}

// TestAppSearchFollowsSameHostRedirect is the positive control for the redirect
// policy: a same-host redirect is followed, with no fallback.
func TestAppSearchFollowsSameHostRedirect(t *testing.T) {
	rig := newAppSearchRig(t, "https://"+rigSearchHost+"/old")
	rig.redirectTo[rigSearchHost+"/old"] = "https://" + rigSearchHost + "/search"
	out, errOut, err := run(t, "app", "search", "pano", "--verbose")
	if err != nil {
		t.Fatalf("app search: %v\n%s", err, errOut)
	}
	if len(rig.searches) != 2 || !strings.HasPrefix(rig.searches[1], rigSearchHost+"/search") {
		t.Errorf("searches = %v, want /old then the same-host /search", rig.searches)
	}
	if strings.Contains(errOut, "retrying") || !strings.Contains(out, "Panorama") {
		t.Errorf("same-host redirect not followed:\nstdout=%s\nstderr=%s", out, errOut)
	}
}
