package registry

import (
	"context"
	"os"
	"strings"
	"testing"
)

// Endpoints deliberately unlike both the fallbacks and production, so a
// resolver that hardcodes either cannot pass.
const (
	liveCatalog = "https://catalog-5d1e.civitai.com/api/v1/apps"
	liveSubmit  = "https://submit-0b7c.civitai.com/api/v1/blocks"
)

// snapshotBody is a schema-wide snapshot advertising three services.
func snapshotBody(catalog, submit string) string {
	return upsert(URNAppCatalog, catalog) + upsert(URNAppSubmit, submit) + upsert(testURN, liveEndpoint) + liveEvent
}

// TestFallbackConstantsArePinned: each fallback is the URL the CLI hard-coded
// before discovery. Literals, not derived from anything the code computes.
func TestFallbackConstantsArePinned(t *testing.T) {
	for urn, want := range map[string]string{
		"urn:apps.civitai.com:service/app-search@1":  "https://apps.civitai.com/search",
		"urn:apps.civitai.com:service/app-catalog@1": "https://civitai.com/api/v1/apps",
		"urn:apps.civitai.com:service/app-submit@1":  "https://civitai.com/api/v1/blocks",
	} {
		if got, ok := Fallback(urn); !ok || got != want {
			t.Errorf("Fallback(%s) = %q, %v; want %q", urn, got, ok, want)
		}
	}
	if _, ok := Fallback("urn:apps.civitai.com:service/app-storage@1"); ok {
		t.Error("a fallback exists for a service no caller resolves")
	}
}

// TestResolveOneSubscribeServesEveryURN: the first Resolve reads the whole
// schema once and caches every entity, so a second URN is a cache hit.
func TestResolveOneSubscribeServesEveryURN(t *testing.T) {
	srv, n := server(t, 200, snapshotBody(liveCatalog, liveSubmit), false)
	r := resolver(t, srv.URL)
	ctx := context.Background()

	ep, src, err := r.Resolve(ctx, URNAppCatalog)
	if err != nil || ep != liveCatalog || src != "registry" {
		t.Fatalf("catalog: %q %q %v", ep, src, err)
	}
	ep, src, err = r.Resolve(ctx, URNAppSubmit)
	if err != nil || ep != liveSubmit || src != "cache" {
		t.Fatalf("submit: %q %q %v; want %s from cache", ep, src, err, liveSubmit)
	}
	// A new Resolver (the next process) reads all three from disk.
	r2 := New(r.CachePath)
	r2.BaseURL = r.BaseURL
	for urn, want := range map[string]string{URNAppCatalog: liveCatalog, URNAppSubmit: liveSubmit, URNAppSearch: liveEndpoint} {
		if ep, src, _ := r2.Resolve(ctx, urn); ep != want || src != "cache" {
			t.Errorf("next run %s: %q %q, want %s from cache", urn, ep, src, want)
		}
	}
	if *n != 1 {
		t.Errorf("requests = %d, want 1 subscribe for every URN", *n)
	}
}

// TestResolveUnreachableRegistryFallsBackOnce: an unreachable registry gives
// every URN its fallback, never an error, and is not asked twice.
func TestResolveUnreachableRegistryFallsBackOnce(t *testing.T) {
	srv, n := server(t, 503, "", false)
	r := resolver(t, srv.URL)
	for _, urn := range []string{URNAppCatalog, URNAppSubmit, URNAppCatalog} {
		ep, src, err := r.Resolve(context.Background(), urn)
		want, _ := Fallback(urn)
		if err != nil || ep != want || src != "fallback" {
			t.Errorf("%s: %q %q %v; want fallback %s", urn, ep, src, err, want)
		}
	}
	if *n != 1 {
		t.Errorf("requests = %d, want 1: a failed registry is not asked again in the same run", *n)
	}
	r = resolver(t, "http://127.0.0.1:1")
	if ep, src, err := r.Resolve(context.Background(), URNAppSubmit); err != nil || ep != "https://civitai.com/api/v1/blocks" || src != "fallback" {
		t.Errorf("refused connection: %q %q %v", ep, src, err)
	}
}

// TestResolveRejectsDisallowedEndpoints: an http endpoint and a foreign host
// are each refused (fallback) and are not cached, while a valid entity of the
// same snapshot still resolves.
func TestResolveRejectsDisallowedEndpoints(t *testing.T) {
	for name, bad := range map[string]string{
		"http":         "http://civitai.com/api/v1/apps",
		"foreign host": "https://civitai.com.evil.example/api/v1/apps",
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := server(t, 200, snapshotBody(bad, liveSubmit), false)
			r := resolver(t, srv.URL)
			ep, src, err := r.Resolve(context.Background(), URNAppCatalog)
			if err != nil || ep != "https://civitai.com/api/v1/apps" || src != "fallback" {
				t.Fatalf("catalog: %q %q %v; want the fallback", ep, src, err)
			}
			// Positive control: the same snapshot's valid entity resolves.
			if ep, src, _ := r.Resolve(context.Background(), URNAppSubmit); ep != liveSubmit || src != "registry" {
				t.Fatalf("submit: %q %q; want %s from registry", ep, src, liveSubmit)
			}
			b, err := os.ReadFile(r.CachePath)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(b), bad) || strings.Contains(string(b), URNAppCatalog) {
				t.Errorf("the rejected endpoint was cached: %s", b)
			}
		})
	}
}

// TestFailOverDropsCacheAndPinsFallback: after FailOver the URN's cache entry
// is gone and this run uses the fallback without asking the registry; the
// next run asks the registry again.
func TestFailOverDropsCacheAndPinsFallback(t *testing.T) {
	srv, n := server(t, 200, snapshotBody(liveCatalog, liveSubmit), false)
	r := resolver(t, srv.URL)
	ctx := context.Background()
	if ep, _, _ := r.Resolve(ctx, URNAppCatalog); ep != liveCatalog {
		t.Fatalf("first: %q", ep)
	}
	r.FailOver(URNAppCatalog)
	if _, ok := r.readCache().Entries[URNAppCatalog]; ok {
		t.Error("FailOver left the cache entry")
	}
	if _, ok := r.readCache().Entries[URNAppSubmit]; !ok {
		t.Error("FailOver dropped another URN's entry")
	}
	ep, src, err := r.Resolve(ctx, URNAppCatalog)
	if err != nil || ep != "https://civitai.com/api/v1/apps" || src != "fallback" {
		t.Errorf("after FailOver: %q %q %v; want the fallback", ep, src, err)
	}
	if *n != 1 {
		t.Errorf("requests = %d, want 1: a failed-over URN does not re-ask in the same run", *n)
	}
	r2 := New(r.CachePath)
	r2.BaseURL = r.BaseURL
	if ep, src, _ := r2.Resolve(ctx, URNAppCatalog); ep != liveCatalog || src != "registry" || *n != 2 {
		t.Errorf("next run: %q %q requests=%d; want a fresh registry read", ep, src, *n)
	}
}

// TestResolveUnknownURNWithoutFallbackErrors: only a URN with no fixed
// fallback can error, and only when discovery gives nothing.
func TestResolveUnknownURNWithoutFallbackErrors(t *testing.T) {
	const urn = "urn:apps.civitai.com:service/app-data@1"
	srv, _ := server(t, 200, snapshotBody(liveCatalog, liveSubmit), false)
	r := resolver(t, srv.URL)
	if _, _, err := r.Resolve(context.Background(), urn); err == nil || !strings.Contains(err.Error(), "does not advertise") {
		t.Errorf("err = %v", err)
	}
	srv, _ = server(t, 200, upsert(urn, "https://apps.civitai.com/data/v1")+liveEvent, false)
	r = resolver(t, srv.URL)
	if ep, src, err := r.Resolve(context.Background(), urn); err != nil || ep != "https://apps.civitai.com/data/v1" || src != "registry" {
		t.Errorf("advertised: %q %q %v", ep, src, err)
	}
}

// TestResolveCredentialedPinsTheBaseHost: until service entities are signed, a
// credentialed lookup follows only an endpoint on EXACTLY the base host. A
// sibling *.civitai.com endpoint is rejected (fallback, nothing cached) while
// the anonymous lookup of the same snapshot accepts it.
func TestResolveCredentialedPinsTheBaseHost(t *testing.T) {
	const base = "https://civitai.com"
	ctx := context.Background()

	t.Run("sibling host: credentialed rejected", func(t *testing.T) {
		srv, n := server(t, 200, snapshotBody(liveCatalog, liveSubmit), false)
		r := resolver(t, srv.URL)
		ep, src, err := r.ResolveCredentialed(ctx, URNAppSubmit, base)
		if err != nil || ep != "https://civitai.com/api/v1/blocks" || src != "fallback" {
			t.Fatalf("credentialed: %q %q %v; want the fallback", ep, src, err)
		}
		if _, statErr := os.Stat(r.CachePath); !os.IsNotExist(statErr) {
			t.Errorf("a pinned rejection wrote the cache (stat err %v)", statErr)
		}
		// The same answer, anonymous: accepted.
		if ep, src, _ := r.Resolve(ctx, URNAppSubmit); ep != liveSubmit || src != "registry" {
			t.Errorf("anonymous: %q %q; want %s from registry", ep, src, liveSubmit)
		}
		// Served from the cache now, the credentialed lookup still refuses it.
		r2 := New(r.CachePath)
		r2.BaseURL = r.BaseURL
		if ep, src, _ := r2.ResolveCredentialed(ctx, URNAppSubmit, base); ep != "https://civitai.com/api/v1/blocks" || src != "fallback" {
			t.Errorf("credentialed from cache: %q %q; want the fallback", ep, src)
		}
		if ep, src, _ := r2.Resolve(ctx, URNAppSubmit); ep != liveSubmit || src != "cache" {
			t.Errorf("anonymous from cache: %q %q", ep, src)
		}
		if *n != 1 {
			t.Errorf("requests = %d, want 1", *n)
		}
	})

	t.Run("exact base host: credentialed accepted", func(t *testing.T) {
		// A path the fallback does not have, so only the registry can produce it.
		const onBase = "https://civitai.com/api/v2/blocks"
		srv, _ := server(t, 200, snapshotBody(liveCatalog, onBase), false)
		r := resolver(t, srv.URL)
		if ep, src, err := r.ResolveCredentialed(ctx, URNAppSubmit, base+"/"); err != nil || ep != onBase || src != "registry" {
			t.Fatalf("credentialed: %q %q %v; want %s from registry", ep, src, err, onBase)
		}
		if ep, src, _ := r.ResolveCredentialed(ctx, URNAppSubmit, "https://CIVITAI.com"); ep != onBase || src != "cache" {
			t.Errorf("credentialed, base host in another case: %q %q", ep, src)
		}
	})

	t.Run("port and unusable bases are not the base host", func(t *testing.T) {
		srv, _ := server(t, 200, upsert(URNAppSubmit, "https://civitai.com:8443/api/v1/blocks")+liveEvent, false)
		r := resolver(t, srv.URL)
		if ep, src, _ := r.ResolveCredentialed(ctx, URNAppSubmit, base); src != "fallback" || ep != "https://civitai.com/api/v1/blocks" {
			t.Errorf("other port: %q %q; want the fallback", ep, src)
		}
		srv, _ = server(t, 200, upsert(URNAppSubmit, "https://civitai.com/api/v2/blocks")+liveEvent, false)
		for _, bad := range []string{"", "http://civitai.com", "civitai.com", "://x"} {
			r = resolver(t, srv.URL)
			if _, src, _ := r.ResolveCredentialed(ctx, URNAppSubmit, bad); src != "fallback" {
				t.Errorf("base %q: source %q; an unusable base must pin nothing open", bad, src)
			}
		}
	})
}
