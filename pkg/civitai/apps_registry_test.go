package civitai

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeServices is a ServiceResolver answering one fixed endpoint.
type fakeServices struct {
	endpoint, source string
	err              error
	resolved         []string
	credBases        []string // baseURL of each ResolveCredentialed call
	failedOver       []string
}

func (f *fakeServices) ResolveCredentialed(_ context.Context, urn, baseURL string) (string, string, error) {
	f.resolved = append(f.resolved, urn)
	f.credBases = append(f.credBases, baseURL)
	return f.endpoint, f.source, f.err
}

func (f *fakeServices) FailOver(urn string) { f.failedOver = append(f.failedOver, urn) }

// recordingRT records every requested URL and answers by host: a status from
// fail (failTransport for no HTTP answer), else 200 with body.
type recordingRT struct {
	mu   sync.Mutex
	urls []string
	fail map[string]int
	body string
	// onRT, when set, runs before each answer (a test cancels its ctx here).
	onRT func()
}

const failTransport = -1

func (rt *recordingRT) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.urls = append(rt.urls, req.URL.String())
	code := rt.fail[req.URL.Host]
	onRT := rt.onRT
	rt.mu.Unlock()
	if onRT != nil {
		onRT()
	}
	if code == failTransport {
		return nil, &url.Error{Op: "Get", URL: req.URL.String(), Err: errors.New("connection refused")}
	}
	if code == 0 {
		code = 200
	}
	return &http.Response{
		StatusCode: code,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(rt.body)),
		Request:    req,
	}, nil
}

func catalogClient(t *testing.T, base string, svc ServiceResolver, rt *recordingRT) *Client {
	return catalogClientWithToken(t, base, "tok", svc, rt)
}

func catalogClientWithToken(t *testing.T, base, token string, svc ServiceResolver, rt *recordingRT) *Client {
	t.Helper()
	c := New(base, token)
	c.HTTP = &http.Client{Transport: rt}
	zero := time.Duration(0)
	c.RetryBackoffBase = &zero
	c.Stderr = &bytes.Buffer{}
	if svc != nil {
		c.Services = svc
	}
	return c
}

const catalogListBody = `{"items":[],"metadata":{}}`
const catalogDetailBody = `{"slug":"my-app","name":"My App"}`

// TestCatalogURLComposition pins the composed request URLs as literals: the
// hard-coded route (no resolver), a registry endpoint EQUAL to the live one
// (https://civitai.com/api/v1/apps, read from registry.civitai.com on
// 2026-12-05), and a moved endpoint. The first two must be byte-identical.
func TestCatalogURLComposition(t *testing.T) {
	cases := []struct {
		name     string
		svc      ServiceResolver
		wantList string
		wantOne  string
	}{
		{"no resolver (hard-coded)", nil,
			"https://civitai.com/api/v1/apps?kind=onsite&limit=5",
			"https://civitai.com/api/v1/apps/my-app"},
		{"registry endpoint = live", &fakeServices{endpoint: "https://civitai.com/api/v1/apps", source: "registry"},
			"https://civitai.com/api/v1/apps?kind=onsite&limit=5",
			"https://civitai.com/api/v1/apps/my-app"},
		{"registry endpoint with a trailing slash", &fakeServices{endpoint: "https://civitai.com/api/v1/apps/", source: "cache"},
			"https://civitai.com/api/v1/apps?kind=onsite&limit=5",
			"https://civitai.com/api/v1/apps/my-app"},
		// Composition only: the fake does not apply the host pin, which the
		// real resolver enforces for credentialed lookups (registry tests).
		{"registry endpoint moved", &fakeServices{endpoint: "https://catalog-5d1e.civitai.com/v2/apps", source: "registry"},
			"https://catalog-5d1e.civitai.com/v2/apps?kind=onsite&limit=5",
			"https://catalog-5d1e.civitai.com/v2/apps/my-app"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := &recordingRT{body: catalogListBody}
			c := catalogClient(t, "https://civitai.com", tc.svc, rt)
			if _, err := c.SearchApps(context.Background(), url.Values{"kind": {"onsite"}, "limit": {"5"}}); err != nil {
				t.Fatalf("SearchApps: %v", err)
			}
			rt.body = catalogDetailBody
			if _, _, err := c.GetApp(context.Background(), "my-app"); err != nil {
				t.Fatalf("GetApp: %v", err)
			}
			if len(rt.urls) != 2 || rt.urls[0] != tc.wantList || rt.urls[1] != tc.wantOne {
				t.Errorf("requested %q, want [%q %q]", rt.urls, tc.wantList, tc.wantOne)
			}
			if f, ok := tc.svc.(*fakeServices); ok && (len(f.resolved) != 2 || f.resolved[0] != "urn:apps.civitai.com:service/app-catalog@1") {
				t.Errorf("resolved %v, want the app-catalog URN twice", f.resolved)
			}
		})
	}
}

// TestCatalogFailsOverOnDownEndpoint: a resolved endpoint answering a 5xx, or
// giving no HTTP answer from a host other than the fallback's (a verified
// sibling host), is failed over and the request retried ONCE at BaseURL. A 4xx
// is the catalog's answer.
func TestCatalogFailsOverOnDownEndpoint(t *testing.T) {
	const moved = "catalog-5d1e.civitai.com"
	for _, tc := range []struct {
		name     string
		code     int
		failOver bool
	}{
		{"500", 500, true},
		{"503 after retries", 503, true},
		{"no HTTP answer from a sibling host", failTransport, true},
		{"404 is an answer", 404, false},
		{"400 is an answer", 400, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeServices{endpoint: "https://" + moved + "/api/v1/apps", source: "registry"}
			rt := &recordingRT{body: catalogDetailBody, fail: map[string]int{moved: tc.code}}
			c := catalogClient(t, "https://civitai.com", svc, rt)
			_, _, err := c.GetApp(context.Background(), "my-app")
			last := rt.urls[len(rt.urls)-1]
			if tc.failOver {
				if err != nil {
					t.Fatalf("GetApp failed despite the fallback: %v", err)
				}
				if last != "https://civitai.com/api/v1/apps/my-app" {
					t.Errorf("last request %q, want the fallback", last)
				}
				if len(svc.failedOver) != 1 || svc.failedOver[0] != AppCatalogURN {
					t.Errorf("FailOver calls = %v", svc.failedOver)
				}
				return
			}
			if err == nil {
				t.Fatal("the failure was not returned")
			}
			if len(svc.failedOver) != 0 || strings.Contains(strings.Join(rt.urls, " "), "https://civitai.com/") {
				t.Errorf("a non-5xx failed over: urls=%v failOver=%v", rt.urls, svc.failedOver)
			}
		})
	}
}

// TestCatalogFallbackEndpointIsNotRetried: when the resolver hands back the
// fixed URL itself (its fallback), a 5xx there is returned, not retried.
func TestCatalogFallbackEndpointIsNotRetried(t *testing.T) {
	svc := &fakeServices{endpoint: "https://civitai.com/api/v1/apps", source: "fallback"}
	rt := &recordingRT{fail: map[string]int{"civitai.com": 500}}
	c := catalogClient(t, "https://civitai.com", svc, rt)
	if _, _, err := c.GetApp(context.Background(), "my-app"); err == nil {
		t.Fatal("a 5xx at the fallback was swallowed")
	}
	if len(rt.urls) != 1 || len(svc.failedOver) != 0 {
		t.Errorf("urls=%v failOver=%v, want one request and no fail-over", rt.urls, svc.failedOver)
	}
}

// TestCatalogAlwaysResolvesCredentialed: every catalog lookup is credentialed
// and pinned to BaseURL — with a token and, since the anonymous branch is gone,
// without one too.
func TestCatalogAlwaysResolvesCredentialed(t *testing.T) {
	for _, token := range []string{"tok", ""} {
		svc := &fakeServices{endpoint: "https://civitai.com/api/v1/apps", source: "registry"}
		rt := &recordingRT{body: catalogDetailBody}
		c := catalogClientWithToken(t, "https://civitai.com", token, svc, rt)
		if _, _, err := c.GetApp(context.Background(), "my-app"); err != nil {
			t.Fatalf("token %q: %v", token, err)
		}
		if strings.Join(svc.credBases, ",") != "https://civitai.com" {
			t.Errorf("token %q: credentialed lookups %v, want one pinned to https://civitai.com", token, svc.credBases)
		}
	}
}

// TestCatalogTransportErrorOnTheBaseHostIsNotRetried: a resolved endpoint on
// the fallback's own host (another path) that gives no HTTP answer is NOT
// failed over — the fallback is the same host and port, so retrying there is
// only a second dial — and the fixed URL is never requested.
func TestCatalogTransportErrorOnTheBaseHostIsNotRetried(t *testing.T) {
	svc := &fakeServices{endpoint: "https://civitai.com/v2/apps", source: "registry"}
	rt := &recordingRT{body: catalogDetailBody, fail: map[string]int{"civitai.com": failTransport}}
	c := catalogClient(t, "https://civitai.com", svc, rt)
	if _, _, err := c.GetApp(context.Background(), "my-app"); err == nil {
		t.Fatal("the failure was not returned")
	}
	for _, u := range rt.urls {
		if u != "https://civitai.com/v2/apps/my-app" {
			t.Errorf("requested %q: a second dial at the fallback", u)
		}
	}
	if len(rt.urls) == 0 || len(svc.failedOver) != 0 {
		t.Errorf("urls=%v failOver=%v; want the endpoint dialled and no fail-over", rt.urls, svc.failedOver)
	}
}

// TestCatalogCancelledContextIsNotFailedOver: a sibling-host transport error
// that arrives while the caller's context is cancelled says nothing about the
// endpoint: no fail-over, no retry at the fallback.
func TestCatalogCancelledContextIsNotFailedOver(t *testing.T) {
	const moved = "catalog-5d1e.civitai.com"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := &fakeServices{endpoint: "https://" + moved + "/api/v1/apps", source: "registry"}
	rt := &recordingRT{body: catalogDetailBody, fail: map[string]int{moved: failTransport}, onRT: cancel}
	c := catalogClient(t, "https://civitai.com", svc, rt)
	if _, _, err := c.GetApp(ctx, "my-app"); err == nil {
		t.Fatal("the failure was not returned")
	}
	if len(svc.failedOver) != 0 || strings.Contains(strings.Join(rt.urls, " "), "https://civitai.com/") {
		t.Errorf("urls=%v failOver=%v; want no fail-over and no fallback request", rt.urls, svc.failedOver)
	}
}

func TestResolvedEndpointDown(t *testing.T) {
	transport := &url.Error{Op: "Get", URL: "https://x", Err: errors.New("connection refused")}
	live := context.Background()
	dead, cancel := context.WithCancel(context.Background())
	cancel()
	const sib, base, fb = "https://catalog.civitai.com/api/v1/apps", "https://civitai.com/v2/apps", "https://civitai.com/api/v1/apps"
	for _, tc := range []struct {
		name     string
		ctx      context.Context
		ep       string
		status   int
		err      error
		wantDown bool
	}{
		{"5xx", live, base, 503, nil, true},
		{"5xx with error (exhausted retries)", live, base, 502, errors.New("x"), true},
		{"4xx", live, sib, 404, nil, false},
		{"transport, sibling host", live, sib, 0, transport, true},
		{"transport, same host", live, base, 0, transport, false},
		{"transport, same host other case", live, "https://CIVITAI.com/x", 0, transport, false},
		{"transport, sibling, ctx cancelled", dead, sib, 0, transport, false},
		{"non-transport error, sibling", live, sib, 0, errors.New("token source failed"), false},
		{"ok", live, sib, 200, nil, false},
	} {
		if got := ResolvedEndpointDown(tc.ctx, tc.ep, fb, tc.status, tc.err); got != tc.wantDown {
			t.Errorf("%s: down=%v, want %v", tc.name, got, tc.wantDown)
		}
	}
}
