package appapi

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/civitai/cli/pkg/civitai"
)

// fakeSubmitServices is a ServiceResolver answering one fixed endpoint.
type fakeSubmitServices struct {
	mu         sync.Mutex
	endpoint   string
	resolved   []string
	credBases  []string // baseURL of each ResolveCredentialed call
	anonymous  int      // Resolve calls: the submit family must make none
	failedOver []string
}

func (f *fakeSubmitServices) Resolve(_ context.Context, urn string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolved = append(f.resolved, urn)
	f.anonymous++
	return f.endpoint, "registry", nil
}

func (f *fakeSubmitServices) ResolveCredentialed(_ context.Context, urn, baseURL string) (string, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolved = append(f.resolved, urn)
	f.credBases = append(f.credBases, baseURL)
	return f.endpoint, "registry", nil
}

func (f *fakeSubmitServices) FailOver(urn string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failedOver = append(f.failedOver, urn)
}

const movedSubmitHost = "submit-0b7c.civitai.com"

// submitRig is one TLS server reached by every https host (the dial is
// rewritten), routing on the Host header: civitai.com is the fixed endpoint,
// movedSubmitHost a registry-advertised one. Requests are recorded as full
// URLs, so composition is asserted on what really went on the wire.
type submitRig struct {
	mu       sync.Mutex
	urls     []string
	movedDo  string // "", "500", "abort" (drop after reading the body), "nodial"
	client   *http.Client
	services *fakeSubmitServices
}

func newSubmitRig(t *testing.T) *submitRig {
	t.Helper()
	rig := &submitRig{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		rig.mu.Lock()
		rig.urls = append(rig.urls, "https://"+r.Host+r.URL.RequestURI())
		mode := rig.movedDo
		rig.mu.Unlock()
		if r.Host == movedSubmitHost {
			switch mode {
			case "500":
				w.WriteHeader(500)
				return
			case "abort":
				panic(http.ErrAbortHandler)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/submit-version") {
			_, _ = io.WriteString(w, `{"publishRequestId":"pr_1","slug":"s","version":"1.0.0","status":"pending"}`)
			return
		}
		_, _ = io.WriteString(w, `{"submissions":[{"id":"pr_1","blockId":"s","version":"1.0.0","status":"pending","submittedAt":"2026-12-05T00:00:00Z"}]}`)
	}))
	t.Cleanup(srv.Close)
	addr := srv.Listener.Addr().String()
	tr := srv.Client().Transport.(*http.Transport).Clone()
	tr.TLSClientConfig = tr.TLSClientConfig.Clone()
	tr.TLSClientConfig.ServerName = "example.com" // httptest's certificate name
	tr.DialContext = func(ctx context.Context, network, hostport string) (net.Conn, error) {
		rig.mu.Lock()
		mode := rig.movedDo
		rig.mu.Unlock()
		if mode == "nodial" && strings.HasPrefix(hostport, movedSubmitHost) {
			return nil, &net.OpError{Op: "dial", Net: network, Err: errors.New("connection refused")}
		}
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	rig.client = &http.Client{Transport: tr, Timeout: 10 * time.Second}
	return rig
}

func (rig *submitRig) clientFor(endpoint, submitPath string) *Client {
	c := NewWithSource("https://civitai.com", civitai.StaticToken("tok"), submitPath)
	c.HTTP = rig.client
	if endpoint != "" {
		rig.services = &fakeSubmitServices{endpoint: endpoint}
		c.Services = rig.services
	}
	zero := time.Duration(0)
	c.SubmitPollDelay = &zero
	return c
}

func (rig *submitRig) calls() []string {
	rig.mu.Lock()
	defer rig.mu.Unlock()
	return append([]string(nil), rig.urls...)
}

// TestAppSubmitURLComposition pins the composed submit-version and
// submissions URLs as literals: hard-coded (no resolver), a registry endpoint
// EQUAL to the live one (https://civitai.com/api/v1/blocks, read from
// registry.civitai.com on 2026-12-05), and a moved one. The first two must be
// byte-identical.
func TestAppSubmitURLComposition(t *testing.T) {
	for _, tc := range []struct {
		name, endpoint     string
		wantSubmit, wantLs string
	}{
		{"no resolver (hard-coded)", "",
			"https://civitai.com/api/v1/blocks/submit-version",
			"https://civitai.com/api/v1/blocks/submissions?blockId=s"},
		{"registry endpoint = live", "https://civitai.com/api/v1/blocks",
			"https://civitai.com/api/v1/blocks/submit-version",
			"https://civitai.com/api/v1/blocks/submissions?blockId=s"},
		// Composition only: the fake does not apply the host pin, which the
		// real resolver enforces for credentialed lookups (registry tests).
		{"registry endpoint moved", "https://" + movedSubmitHost + "/v2/blocks/",
			"https://" + movedSubmitHost + "/v2/blocks/submit-version",
			"https://" + movedSubmitHost + "/v2/blocks/submissions?blockId=s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newSubmitRig(t)
			c := rig.clientFor(tc.endpoint, "")
			if _, err := c.SubmitVersion(context.Background(), []byte("zip"), "s", "1.0.0", Provenance{}); err != nil {
				t.Fatalf("SubmitVersion: %v", err)
			}
			if _, err := c.ListSubmissions(context.Background(), "s"); err != nil {
				t.Fatalf("ListSubmissions: %v", err)
			}
			got := rig.calls()
			if len(got) != 2 || got[0] != tc.wantSubmit || got[1] != tc.wantLs {
				t.Errorf("requested %q, want [%q %q]", got, tc.wantSubmit, tc.wantLs)
			}
			if rig.services != nil && (len(rig.services.resolved) != 2 || rig.services.resolved[0] != "urn:apps.civitai.com:service/app-submit@1") {
				t.Errorf("resolved %v, want the app-submit URN twice", rig.services.resolved)
			}
			// Every app-submit request carries a credential: both lookups are
			// credentialed, pinned to the client's base, and none is anonymous.
			if rig.services != nil && (rig.services.anonymous != 0 || strings.Join(rig.services.credBases, ",") != "https://civitai.com,https://civitai.com") {
				t.Errorf("credentialed lookups %v, anonymous %d; want 2 pinned to https://civitai.com and 0 anonymous",
					rig.services.credBases, rig.services.anonymous)
			}
		})
	}
}

// TestSubmissionsFailOverOnDownEndpoint: the submissions GET (idempotent) at a
// resolved endpoint that 5xxs, drops the connection, or cannot be dialled is
// failed over and retried ONCE at the fixed URL.
func TestSubmissionsFailOverOnDownEndpoint(t *testing.T) {
	for _, mode := range []string{"500", "abort", "nodial"} {
		t.Run(mode, func(t *testing.T) {
			rig := newSubmitRig(t)
			rig.movedDo = mode
			c := rig.clientFor("https://"+movedSubmitHost+"/api/v1/blocks", "")
			subs, err := c.ListSubmissions(context.Background(), "s")
			if err != nil || len(subs) != 1 {
				t.Fatalf("ListSubmissions: %v %v", subs, err)
			}
			got := rig.calls()
			if last := got[len(got)-1]; last != "https://civitai.com/api/v1/blocks/submissions?blockId=s" {
				t.Errorf("last request %q, want the fallback", last)
			}
			if len(rig.services.failedOver) != 1 {
				t.Errorf("FailOver calls = %v, want 1", rig.services.failedOver)
			}
		})
	}
}

// TestSubmitVersionReplaysOnlyWhenNothingWasSent: a submit is not idempotent.
// A resolved endpoint that cannot be dialled (nothing sent) is replayed at the
// fixed URL; one that answered 5xx or dropped after the body went out is failed
// over but NOT replayed — the error is returned and no second upload is made.
func TestSubmitVersionReplaysOnlyWhenNothingWasSent(t *testing.T) {
	const fixed = "https://civitai.com/api/v1/blocks/submit-version"
	for _, tc := range []struct {
		mode   string
		replay bool
	}{
		{"nodial", true},
		{"500", false},
		{"abort", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			rig := newSubmitRig(t)
			rig.movedDo = tc.mode
			c := rig.clientFor("https://"+movedSubmitHost+"/api/v1/blocks", "")
			res, err := c.SubmitVersion(context.Background(), []byte("zip"), "s", "1.0.0", Provenance{})
			got := rig.calls()
			uploads := 0
			for _, u := range got {
				if strings.HasSuffix(u, "/submit-version") {
					uploads++
				}
			}
			if len(rig.services.failedOver) != 1 {
				t.Errorf("FailOver calls = %v, want 1", rig.services.failedOver)
			}
			if tc.replay {
				if err != nil || res == nil || res.PublishRequestID != "pr_1" {
					t.Fatalf("SubmitVersion: %+v %v", res, err)
				}
				if uploads != 1 || got[len(got)-1] != fixed {
					t.Errorf("requests %q, want exactly one upload, at %s", got, fixed)
				}
				return
			}
			for _, u := range got {
				if u == fixed {
					t.Errorf("a submit that may have landed was replayed at the fixed URL: %q", got)
				}
			}
			if uploads != 1 {
				t.Errorf("uploads = %d (%q), want 1", uploads, got)
			}
			if tc.mode == "500" && err == nil {
				t.Error("a 5xx submit was reported as success")
			}
		})
	}
}

// TestSubmitPathOverrideAndUnadvertisedRoutesStayHardCoded: a CIVITAI_SUBMIT_PATH
// route is never resolved, and withdraw / dev-token (which app-submit does not
// advertise) never consult the resolver.
func TestSubmitPathOverrideAndUnadvertisedRoutesStayHardCoded(t *testing.T) {
	rig := newSubmitRig(t)
	c := rig.clientFor("https://"+movedSubmitHost+"/api/v1/blocks", "/api/v1/blocks/submit-version-dev")
	_, _ = c.SubmitVersion(context.Background(), []byte("zip"), "s", "1.0.0", Provenance{})
	_ = c.WithdrawRequest(context.Background(), "pr_1")
	_, _ = c.MintDevToken(context.Background(), "s", nil, nil, false)
	got := rig.calls()
	want := []string{
		"https://civitai.com/api/v1/blocks/submit-version-dev",
		"https://civitai.com/api/v1/blocks/withdraw",
		"https://civitai.com/api/v1/blocks/dev-token",
	}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("requested %q, want %q", got, want)
	}
	if len(rig.services.resolved) != 0 {
		t.Errorf("resolved %v, want no registry lookups", rig.services.resolved)
	}
}
