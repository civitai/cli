package registry

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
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
			// Positive control: the same snapshot's valid entity resolves —
			// from the cache, since the subscribe cached the snapshot.
			if ep, src, _ := r.Resolve(context.Background(), URNAppSubmit); ep != liveSubmit || src != "cache" {
				t.Fatalf("submit: %q %q; want %s from cache", ep, src, liveSubmit)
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

// TestResolveCredentialedPinsTheBaseHost: for an UNSIGNED entity, a
// credentialed lookup follows only an endpoint on EXACTLY the base host. A
// sibling *.civitai.com endpoint is rejected (fallback) while the anonymous
// lookup of the same snapshot accepts it. (A verified sibling is followed:
// TestCredentialedFollowsOnlyVerifiedSiblingHosts.)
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
		// The validated snapshot IS cached (the pin belongs to the lookup, and
		// is re-checked on every cache hit), so the same answer, anonymous, is
		// accepted from the cache.
		if ep, src, _ := r.Resolve(ctx, URNAppSubmit); ep != liveSubmit || src != "cache" {
			t.Errorf("anonymous: %q %q; want %s from cache", ep, src, liveSubmit)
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
			ep, src, err := r.ResolveCredentialed(ctx, URNAppSubmit, bad)
			if err == nil || ep != "" || src != "fallback" {
				t.Errorf("base %q: %q %q %v; an unusable base must pin nothing open — no endpoint, an error", bad, ep, src, err)
			}
		}
	})

	t.Run("fallback off the base host is an error, not a URL", func(t *testing.T) {
		// A non-production base: the registry's civitai.com answer AND the
		// civitai.com fallback are both off its host, so no URL comes back.
		srv, _ := server(t, 200, snapshotBody(liveCatalog, "https://civitai.com/api/v2/blocks"), false)
		r := resolver(t, srv.URL)
		ep, src, err := r.ResolveCredentialed(ctx, URNAppSubmit, "https://civitai.red")
		if err == nil || ep != "" || src != "fallback" || !strings.Contains(err.Error(), "off the base host") {
			t.Errorf("civitai.red base: %q %q %v; want no endpoint and an off-base-host error", ep, src, err)
		}
		// Disabled discovery on that base: the fallback alone is still refused.
		r = resolver(t, srv.URL)
		r.Disabled = true
		if ep, _, err := r.ResolveCredentialed(ctx, URNAppSubmit, "https://civitai.red"); err == nil || ep != "" {
			t.Errorf("disabled, civitai.red base: %q %v; want an error", ep, err)
		}
		// Control: on the production base the same fallback is returned.
		if ep, src, err := r.ResolveCredentialed(ctx, URNAppSubmit, base); err != nil || ep != "https://civitai.com/api/v1/blocks" || src != "fallback" {
			t.Errorf("disabled, prod base: %q %q %v; want the fallback", ep, src, err)
		}
	})
}

// TestValidateRejectsNonBaseEndpoints: an endpoint is a base the caller
// appends a route or query to, so a root/empty path, any query and any
// fragment are invalid — the URN falls back and nothing is cached for it.
func TestValidateRejectsNonBaseEndpoints(t *testing.T) {
	for ep, reason := range map[string]string{
		"https://civitai.com":                    "no path",
		"https://civitai.com/":                   "no path",
		"https://civitai.com/api/v1/blocks?x=1":  "query",
		"https://civitai.com/api/v1/blocks?":     "query",
		"https://civitai.com/api/v1/blocks#frag": "fragment",
		"https://civitai.com/api/v1/blocks#":     "fragment",
	} {
		t.Run(ep, func(t *testing.T) {
			srv, _ := server(t, 200, snapshotBody(liveCatalog, ep), false)
			r := resolver(t, srv.URL)
			got, src, err := r.ResolveCredentialed(context.Background(), URNAppSubmit, "https://civitai.com")
			if err != nil || got != "https://civitai.com/api/v1/blocks" || src != "fallback" {
				t.Fatalf("%q %q %v; want the fallback", got, src, err)
			}
			res := r.Endpoint(context.Background(), ServiceSchema, URNAppSubmit, "fb")
			if res.Source != SourceFallback || !strings.Contains(res.Reason, reason) {
				t.Errorf("Endpoint: %+v; want a fallback naming %q", res, reason)
			}
			if e, ok := r.readCache().Entries[URNAppSubmit]; ok {
				t.Errorf("an invalid endpoint was cached: %+v", e)
			}
			// Control: the snapshot's valid entity was cached and resolves.
			if got, src, _ := r.Resolve(context.Background(), URNAppCatalog); got != liveCatalog || src != "cache" {
				t.Errorf("control: %q %q", got, src)
			}
		})
	}
}

// TestOffHostEntryDoesNotCostLaterProcessesASubscribe: a pinned lookup that
// rejects an off-host entry still leaves the validated snapshot on disk, so the
// next process reads it from the cache (pin re-checked) and does not subscribe.
func TestOffHostEntryDoesNotCostLaterProcessesASubscribe(t *testing.T) {
	srv, n := server(t, 200, snapshotBody(liveCatalog, liveSubmit), false)
	r := resolver(t, srv.URL)
	ctx := context.Background()
	if _, src, _ := r.ResolveCredentialed(ctx, URNAppSubmit, "https://civitai.com"); src != "fallback" {
		t.Fatalf("first: source %q, want fallback (off-host entry)", src)
	}
	r2 := New(r.CachePath)
	r2.BaseURL = r.BaseURL
	if ep, src, _ := r2.ResolveCredentialed(ctx, URNAppSubmit, "https://civitai.com"); ep != "https://civitai.com/api/v1/blocks" || src != "fallback" {
		t.Errorf("next process: %q %q; want the fallback", ep, src)
	}
	if *n != 1 {
		t.Errorf("requests = %d, want 1: the next process must read the cache, not subscribe", *n)
	}
}

// TestOutageIsNotRetriedByLaterProcessesUntilTheMarkerExpires: a registry that
// fails leaves an on-disk marker; a later process inside DefaultNegativeTTL
// falls back without subscribing, and one after it asks again.
func TestOutageIsNotRetriedByLaterProcessesUntilTheMarkerExpires(t *testing.T) {
	srv, n := server(t, 503, "", false)
	r := resolver(t, srv.URL)
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	r.Now = func() time.Time { return t0 }
	ctx := context.Background()
	if _, src, _ := r.ResolveCredentialed(ctx, URNAppSubmit, "https://civitai.com"); src != "fallback" || *n != 1 {
		t.Fatalf("first: source %q requests %d", src, *n)
	}
	next := func(at time.Time) Resolution {
		r2 := New(r.CachePath)
		r2.BaseURL = r.BaseURL
		r2.Now = func() time.Time { return at }
		return r2.Endpoint(ctx, ServiceSchema, URNAppSubmit, "https://civitai.com/api/v1/blocks")
	}
	if res := next(t0.Add(4*time.Minute + 59*time.Second)); res.Source != SourceFallback || *n != 1 || !strings.Contains(res.Reason, "not asked again until") {
		t.Errorf("inside the window: %+v requests=%d; want a fallback with no subscribe", res, *n)
	}
	if res := next(t0.Add(-time.Minute)); *n != 2 {
		t.Errorf("a marker dated in the future must be ignored: %+v requests=%d", res, *n)
	}
	if res := next(t0.Add(5 * time.Minute)); *n != 3 {
		t.Errorf("after the window: %+v requests=%d; want a fresh subscribe", res, *n)
	}
	// Another registry is not silenced by this one's marker. The read just
	// above (at t0+5m) failed and re-marked at t0+5m, so at t0+6m a marker IS
	// fresh: only its registry key can keep it from applying here.
	r3 := New(r.CachePath)
	r3.BaseURL = "http://127.0.0.1:1"
	r3.Now = func() time.Time { return t0.Add(6 * time.Minute) }
	if reason, ok := r.negativeCached(ServiceSchema, t0.Add(6*time.Minute)); !ok {
		t.Fatalf("CONTROL: no fresh marker for the first registry at t0+6m (%q)", reason)
	}
	if res := r3.Endpoint(ctx, ServiceSchema, URNAppSubmit, "fb"); !strings.Contains(res.Reason, "unreachable") {
		t.Errorf("another registry used this one's marker: %+v", res)
	}
}
