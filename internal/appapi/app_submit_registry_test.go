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

	"github.com/civitai/cli/internal/registry"
	"github.com/civitai/cli/pkg/civitai"
)

// fakeSubmitServices is a ServiceResolver answering one fixed endpoint.
type fakeSubmitServices struct {
	mu         sync.Mutex
	endpoint   string
	resolved   []string
	credBases  []string // baseURL of each ResolveCredentialed call
	failedOver []string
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
			// credentialed and pinned to the client's base.
			if rig.services != nil && strings.Join(rig.services.credBases, ",") != "https://civitai.com,https://civitai.com" {
				t.Errorf("credentialed lookups %v; want 2 pinned to https://civitai.com", rig.services.credBases)
			}
		})
	}
}

// TestSubmissionsFailOverOnlyOn5xx: the submissions GET (idempotent) at a
// resolved endpoint that answers 500 is failed over and retried ONCE at the
// fixed URL. A dropped connection or a failed dial is NOT failed over: under
// the base-host pin the fallback is the same host and port, so the error is
// returned and no request goes to the fixed URL.
func TestSubmissionsFailOverOnlyOn5xx(t *testing.T) {
	const fixed = "https://civitai.com/api/v1/blocks/submissions?blockId=s"
	for _, tc := range []struct {
		mode     string
		failOver bool
	}{
		{"500", true},
		{"abort", false},
		{"nodial", false},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			rig := newSubmitRig(t)
			rig.movedDo = tc.mode
			c := rig.clientFor("https://"+movedSubmitHost+"/api/v1/blocks", "")
			subs, err := c.ListSubmissions(context.Background(), "s")
			got := rig.calls()
			if tc.failOver {
				if err != nil || len(subs) != 1 {
					t.Fatalf("ListSubmissions: %v %v", subs, err)
				}
				if last := got[len(got)-1]; last != fixed {
					t.Errorf("last request %q, want the fallback", last)
				}
				if len(rig.services.failedOver) != 1 {
					t.Errorf("FailOver calls = %v, want 1", rig.services.failedOver)
				}
				return
			}
			if err == nil {
				t.Fatal("a failure with no HTTP answer was swallowed")
			}
			for _, u := range got {
				if u == fixed {
					t.Errorf("retried at the fixed URL: %q", got)
				}
			}
			if len(rig.services.failedOver) != 0 {
				t.Errorf("FailOver calls = %v, want 0", rig.services.failedOver)
			}
		})
	}
}

// TestSubmitVersionIsNeverReplayed: a submit is not idempotent. Whatever the
// resolved endpoint does — 500, drop after the body went out, or fail to dial —
// no second upload is made at the fixed URL. Only the 5xx is failed over.
func TestSubmitVersionIsNeverReplayed(t *testing.T) {
	const fixed = "https://civitai.com/api/v1/blocks/submit-version"
	for _, tc := range []struct {
		mode        string
		wantUploads int // uploads that reached the server
		failOver    int
	}{
		{"500", 1, 1},
		{"abort", 1, 0},
		{"nodial", 0, 0},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			rig := newSubmitRig(t)
			rig.movedDo = tc.mode
			c := rig.clientFor("https://"+movedSubmitHost+"/api/v1/blocks", "")
			_, err := c.SubmitVersion(context.Background(), []byte("zip"), "s", "1.0.0", Provenance{})
			got := rig.calls()
			uploads := 0
			for _, u := range got {
				if u == fixed {
					t.Errorf("the submit was replayed at the fixed URL: %q", got)
				}
				if strings.HasSuffix(u, "/submit-version") {
					uploads++
				}
			}
			if uploads != tc.wantUploads {
				t.Errorf("uploads = %d (%q), want %d", uploads, got, tc.wantUploads)
			}
			if len(rig.services.failedOver) != tc.failOver {
				t.Errorf("FailOver calls = %v, want %d", rig.services.failedOver, tc.failOver)
			}
			if err == nil {
				t.Error("a failed submit was reported as success")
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

// TestAppSubmitOnANonProductionBaseNeverLeavesIt: through the REAL resolver, a
// client on https://civitai.red whose registry advertises (and whose fallback
// is) civitai.com keeps every app-submit request on civitai.red — the
// credential never goes to another host. Both with the registry answering and
// with discovery disabled (fallback only).
func TestAppSubmitOnANonProductionBaseNeverLeavesIt(t *testing.T) {
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, `event: upsert`+"\n"+`data: {"entity":{"urn":"urn:apps.civitai.com:service/app-submit@1","schemas":["urn:schema:apps.civitai.com:service@v1"],"body":{"endpoint":"https://civitai.com/api/v1/blocks"}}}`+"\n\n"+
			"event: live\ndata: {}\n\n")
	}))
	t.Cleanup(reg.Close)
	for _, disabled := range []bool{false, true} {
		rig := newSubmitRig(t)
		res := registry.New(t.TempDir() + "/registry-cache.json")
		res.BaseURL = reg.URL
		res.Disabled = disabled
		c := NewWithSource("https://civitai.red", civitai.StaticToken("tok"), "")
		c.HTTP = rig.client
		c.Services = res
		base, resolved := c.appSubmitBase(context.Background())
		if base != "https://civitai.red/api/v1/blocks" || resolved {
			t.Errorf("disabled=%v: appSubmitBase = %q, %v; want https://civitai.red/api/v1/blocks unresolved", disabled, base, resolved)
		}
		if _, err := c.ListSubmissions(context.Background(), "s"); err != nil {
			t.Fatalf("disabled=%v: ListSubmissions: %v", disabled, err)
		}
		if _, err := c.SubmitVersion(context.Background(), []byte("zip"), "s", "1.0.0", Provenance{}); err != nil {
			t.Fatalf("disabled=%v: SubmitVersion: %v", disabled, err)
		}
		want := "https://civitai.red/api/v1/blocks/submissions?blockId=s https://civitai.red/api/v1/blocks/submit-version"
		if got := strings.Join(rig.calls(), " "); got != want {
			t.Errorf("disabled=%v: requested %q, want %q", disabled, got, want)
		}
	}
}
