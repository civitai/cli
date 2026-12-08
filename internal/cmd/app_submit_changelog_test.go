package cmd

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/civitai/cli/internal/appapi"
)

// changelogSubmitEnv is a submit target that records every submit-version
// body and counts every request it gets, so a refusal can be shown to have
// contacted nothing.
type changelogSubmitEnv struct {
	dir string

	mu       sync.Mutex
	bodies   []map[string]json.RawMessage
	requests int
}

func newChangelogSubmitEnv(t *testing.T) *changelogSubmitEnv {
	t.Helper()
	e := &changelogSubmitEnv{dir: t.TempDir()}
	writeStaticManifest(t, e.dir)
	if err := os.WriteFile(filepath.Join(e.dir, "index.html"), []byte("<html></html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		e.requests++
		if r.URL.Path == "/api/v1/blocks/submit-version" {
			var body map[string]json.RawMessage
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("submit body is not JSON: %v", err)
			}
			e.bodies = append(e.bodies, body)
		}
		e.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"publishRequestId": "pr_cl", "slug": "demo-block", "version": "0.1.0", "status": "pending",
		})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CIVITAI_TOKEN", "tok-changelog")
	t.Setenv("CIVITAI_BASE_URL", srv.URL)
	t.Setenv("CIVITAI_SUBMIT_PATH", "")
	return e
}

// body returns the one submit body the run sent.
func (e *changelogSubmitEnv) body(t *testing.T) map[string]json.RawMessage {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.bodies) != 1 {
		t.Fatalf("submit-version was called %d times, want 1", len(e.bodies))
	}
	return e.bodies[0]
}

func (e *changelogSubmitEnv) requestCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.requests
}

func changelogOf(t *testing.T, body map[string]json.RawMessage) (string, bool) {
	t.Helper()
	raw, ok := body["changelog"]
	if !ok {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("changelog is not a JSON string: %s", raw)
	}
	return s, true
}

func TestSubmitChangelogFlagIsSent(t *testing.T) {
	e := newChangelogSubmitEnv(t)
	_, errOut, err := run(t, "app", "submit", e.dir, "--yes", "--changelog", "Adds dark mode")
	if err != nil {
		t.Fatalf("submit: %v\n%s", err, errOut)
	}
	got, ok := changelogOf(t, e.body(t))
	if !ok || got != "Adds dark mode" {
		t.Fatalf("changelog = %q (present %v), want %q", got, ok, "Adds dark mode")
	}
}

// Without the flag the key is ABSENT, so an older server sees the body it
// always saw. Whitespace-only notes are no notes, and must be absent too.
func TestSubmitChangelogAbsentWithoutNotes(t *testing.T) {
	for name, extra := range map[string][]string{
		"no flag":         nil,
		"whitespace only": {"--changelog", " \n\t "},
	} {
		t.Run(name, func(t *testing.T) {
			e := newChangelogSubmitEnv(t)
			args := append([]string{"app", "submit", e.dir, "--yes"}, extra...)
			_, errOut, err := run(t, args...)
			if err != nil {
				t.Fatalf("submit: %v\n%s", err, errOut)
			}
			body := e.body(t)
			if _, ok := body["bundleBase64"]; !ok {
				t.Fatal("CONTROL: the captured body has no bundleBase64, so it is not the submit body")
			}
			if raw, ok := body["changelog"]; ok {
				t.Fatalf("changelog sent without notes: %s", raw)
			}
		})
	}
}

// --changelog-file carries multi-line notes verbatim, less the surrounding
// whitespace (a file's trailing newline is not part of the notes).
func TestSubmitChangelogFileIsSent(t *testing.T) {
	e := newChangelogSubmitEnv(t)
	notes := filepath.Join(t.TempDir(), "NOTES.md")
	if err := os.WriteFile(notes, []byte("\n- Adds dark mode\n- Fixes the \"empty gallery\" crash\n\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, errOut, err := run(t, "app", "submit", e.dir, "--yes", "--changelog-file", notes)
	if err != nil {
		t.Fatalf("submit: %v\n%s", err, errOut)
	}
	want := "- Adds dark mode\n- Fixes the \"empty gallery\" crash"
	got, ok := changelogOf(t, e.body(t))
	if !ok || got != want {
		t.Fatalf("changelog = %q (present %v), want %q", got, ok, want)
	}
}

// The limit is the server's 2000, counted in UTF-16 code units as the server
// counts. 2000 is sent; 2001 is refused as a usage error (exit 2) before any
// request is made. The emoji rows are the reason for the unit: 1001 of them
// are 1001 runes (under any rune-counting limit) but 2002 code units, which the
// server would refuse with a 400 that fails the whole submit.
func TestSubmitChangelogLengthLimit(t *testing.T) {
	cases := []struct {
		name   string
		notes  string
		refuse bool
	}{
		{"2000 ASCII is sent", strings.Repeat("a", 2000), false},
		{"2001 ASCII is refused", strings.Repeat("a", 2001), true},
		{"1000 emoji (2000 units) is sent", strings.Repeat("\U0001F680", 1000), false},
		{"1001 emoji (2002 units) is refused", strings.Repeat("\U0001F680", 1001), true},
		{"2000 BMP non-ASCII is sent", strings.Repeat("é", 2000), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newChangelogSubmitEnv(t)
			_, errOut, err := run(t, "app", "submit", e.dir, "--yes", "--changelog", c.notes)
			if !c.refuse {
				if err != nil {
					t.Fatalf("submit: %v\n%s", err, errOut)
				}
				if got, _ := changelogOf(t, e.body(t)); got != c.notes {
					t.Fatalf("changelog sent was %d bytes, want the %d-byte notes unchanged", len(got), len(c.notes))
				}
				return
			}
			if err == nil {
				t.Fatal("over-limit notes were accepted")
			}
			if !errors.Is(err, ErrUsage) {
				t.Fatalf("over-limit refusal is not a usage error (exit 2): %v", err)
			}
			if !strings.Contains(err.Error(), "--changelog is ") || !strings.Contains(err.Error(), "the limit is 2000") {
				t.Fatalf("refusal does not name the flag and the limit: %v", err)
			}
			if n := e.requestCount(); n != 0 {
				t.Fatalf("the refusal contacted the server %d times; it must refuse before any request", n)
			}
		})
	}
}

func TestSubmitChangelogFileOverLimitIsRefused(t *testing.T) {
	e := newChangelogSubmitEnv(t)
	notes := filepath.Join(t.TempDir(), "NOTES.md")
	if err := os.WriteFile(notes, []byte(strings.Repeat("x", 2001)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := run(t, "app", "submit", e.dir, "--yes", "--changelog-file", notes)
	if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), "--changelog-file is 2001 characters") {
		t.Fatalf("want a usage refusal naming --changelog-file and 2001, got: %v", err)
	}
	if n := e.requestCount(); n != 0 {
		t.Fatalf("the refusal contacted the server %d times", n)
	}
}

func TestSubmitChangelogFileBadPathIsAUsageError(t *testing.T) {
	for name, path := range map[string]string{
		"missing":   filepath.Join(t.TempDir(), "nope.md"),
		"directory": t.TempDir(),
	} {
		t.Run(name, func(t *testing.T) {
			e := newChangelogSubmitEnv(t)
			_, _, err := run(t, "app", "submit", e.dir, "--yes", "--changelog-file", path)
			if !errors.Is(err, ErrUsage) || !strings.Contains(err.Error(), path) {
				t.Fatalf("want a usage error naming %s, got: %v", path, err)
			}
			if n := e.requestCount(); n != 0 {
				t.Fatalf("the refusal contacted the server %d times", n)
			}
		})
	}
}

// A notes file that exists and cannot be read is a filesystem failure (exit
// 1), not a mistake about the invocation — the split README's exit-code-2
// section publishes.
func TestSubmitChangelogFileUnreadableIsNotAUsageError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("file permissions cannot make a file unreadable here")
	}
	e := newChangelogSubmitEnv(t)
	notes := filepath.Join(t.TempDir(), "NOTES.md")
	if err := os.WriteFile(notes, []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	_, _, err := run(t, "app", "submit", e.dir, "--yes", "--changelog-file", notes)
	if err == nil || errors.Is(err, ErrUsage) {
		t.Fatalf("want an untagged (exit 1) read failure, got: %v", err)
	}
	if !strings.Contains(err.Error(), "--changelog-file") {
		t.Fatalf("the error does not name the flag: %v", err)
	}
	if n := e.requestCount(); n != 0 {
		t.Fatalf("the refusal contacted the server %d times", n)
	}
}

func TestSubmitChangelogFlagsAreMutuallyExclusive(t *testing.T) {
	e := newChangelogSubmitEnv(t)
	notes := filepath.Join(t.TempDir(), "NOTES.md")
	if err := os.WriteFile(notes, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err := run(t, "app", "submit", e.dir, "--yes", "--changelog", "y", "--changelog-file", notes)
	if !errors.Is(err, ErrUsage) {
		t.Fatalf("both flags together must be a usage error, got: %v", err)
	}
	if n := e.requestCount(); n != 0 {
		t.Fatalf("the refusal contacted the server %d times", n)
	}
}

// THE SEAM: a pending staff platform update is merged before packaging, and
// afterPlatformUpdateMerge rebuilds the provenance from the merged tree. The
// notes are not read from that tree, so they must be carried across, or a
// submit that merged an update silently drops them.
func TestSubmitChangelogSurvivesAPlatformUpdateMerge(t *testing.T) {
	e := newPUEnv(t, map[string]string{"block.manifest.json": manifestText(t, gitSlug, "0.6.1"), "index.html": "<html></html>"})
	sha := e.staffCommit(t, "main", puBranch, "Platform update", map[string]string{"UPDATE.md": "x\n"})
	e.fake.pending = []map[string]any{puUpdate(sha, false)}
	e.fake.verified[sha] = true
	before := e.head(t)

	_, errOut, err := run(t, "app", "submit", e.dir, "--yes", "--changelog", "Adds dark mode")
	if err != nil {
		t.Fatalf("submit: %v\n%s", err, errOut)
	}
	if e.head(t) == before {
		t.Fatal("CONTROL: the submit merged nothing, so this run never crossed the seam")
	}
	if e.fake.submitBody == nil {
		t.Fatal("the submit route was not reached")
	}
	got, ok := changelogOf(t, e.fake.submitBody)
	if !ok || got != "Adds dark mode" {
		t.Fatalf("after a platform-update merge, changelog = %q (present %v), want %q", got, ok, "Adds dark mode")
	}
}

// The limit this file asserts is the literal 2000 from the server contract,
// not the constant it is checking.
func TestMaxChangelogLengthIsTheServerContract(t *testing.T) {
	if appapi.MaxChangelogLength != 2000 {
		t.Fatalf("MaxChangelogLength = %d, the server's contract is 2000", appapi.MaxChangelogLength)
	}
}
