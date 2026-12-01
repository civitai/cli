package cmd

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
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
}

const (
	rigRegistryHost = "registry-rig.civitai.com"
	// rigSearchHost is NOT the fallback host, so a command that ignored the
	// resolver and used the fallback cannot satisfy the positive control.
	rigSearchHost = "search-rig.apps.civitai.com"
)

func newAppSearchRig(t *testing.T, advertised string) *appSearchRig {
	t.Helper()
	rig := &appSearchRig{}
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
	client = &http.Client{Transport: tr}

	cachePath := filepath.Join(t.TempDir(), registryCacheName)
	origR, origC := newAppSearchResolver, appSearchHTTPClient
	t.Cleanup(func() { newAppSearchResolver, appSearchHTTPClient = origR, origC })
	t.Setenv(registry.EnvBaseURL, "https://"+rigRegistryHost)
	t.Setenv(registry.EnvDisable, "")
	t.Setenv("CIVITAI_TOKEN", "tok-must-not-leak")
	newAppSearchResolver = func() *registry.Resolver {
		r := registry.New(cachePath)
		r.HTTPClient = client
		return r
	}
	appSearchHTTPClient = func() *http.Client { return client }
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
