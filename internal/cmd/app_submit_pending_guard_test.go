package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/civitai/cli/internal/appapi"
)

// TESTS FOR THE VERSION-IN-REVIEW GUARD (civitai/civitai#11502: a new submit
// replaces the author's own version in review).
//
// The fixture puts the pending row BETWEEN a newer withdrawn row and an older
// approved one, with another app's pending row first, and every version
// distinct: a guard reading the newest row, the wrong status or the wrong app
// compares against a different version and cannot pass by coincidence.

const pendingSlug = "pixel-garden"

func pendingFixture() []appapi.Submission {
	return []appapi.Submission{
		{ID: "pubreq_otherapp", BlockID: "moon-phase", Version: "0.3.0", Status: "pending"},
		{ID: "pubreq_withdrawn", BlockID: pendingSlug, Version: "0.2.5", Status: "withdrawn"},
		{ID: "pubreq_inreview", BlockID: pendingSlug, Version: "0.2.4", Status: "pending"},
		{ID: "pubreq_live", BlockID: pendingSlug, Version: "0.1.9", Status: "approved"},
	}
}

func listerOf(subs []appapi.Submission, err error) (submissionLister, *int) {
	calls := 0
	return func(context.Context, string) ([]appapi.Submission, error) {
		calls++
		return subs, err
	}, &calls
}

func TestPendingGuard_SameVersionRefusedWithTheExactBump(t *testing.T) {
	lister, _ := listerOf(pendingFixture(), nil)
	var out, warn bytes.Buffer
	err := checkPendingReplace(context.Background(), lister, strings.NewReader(""), &out, &warn, pendingSlug, "0.2.4", true)
	if !errors.Is(err, ErrSameVersionInReview) {
		t.Fatalf("want ErrSameVersionInReview, got %v", err)
	}
	want := `pixel-garden@0.2.4 is already waiting for review (pubreq_inreview); set "version" to 0.2.5 in block.manifest.json, then submit again — the new submit replaces the version in review`
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("refusal\n got: %s\nwant to contain: %s", err.Error(), want)
	}
}

func TestPendingGuard_DifferentVersionUnderYesIsAnnouncedNotAsked(t *testing.T) {
	lister, _ := listerOf(pendingFixture(), nil)
	var out, warn bytes.Buffer
	if err := checkPendingReplace(context.Background(), lister, strings.NewReader(""), &out, &warn, pendingSlug, "0.3.1", true); err != nil {
		t.Fatalf("want nil, got %v", err)
	}
	if !strings.Contains(warn.String(), "This submit replaces pixel-garden@0.2.4, the version waiting for review (pubreq_inreview), with 0.3.1.") {
		t.Fatalf("announcement missing: %q", warn.String())
	}
	if out.Len() != 0 {
		t.Fatalf("--yes must not prompt, got %q", out.String())
	}
}

func TestPendingGuard_TTYAsksAndOnlyAnExplicitYesProceeds(t *testing.T) {
	prev := stdinIsTTY
	stdinIsTTY = func() bool { return true }
	t.Cleanup(func() { stdinIsTTY = prev })
	for _, tc := range []struct {
		answer string
		ok     bool
	}{{"y\n", true}, {"yes\n", true}, {"\n", false}, {"n\n", false}} {
		lister, _ := listerOf(pendingFixture(), nil)
		var out, warn bytes.Buffer
		err := checkPendingReplace(context.Background(), lister, strings.NewReader(tc.answer), &out, &warn, pendingSlug, "0.3.1", false)
		if (err == nil) != tc.ok {
			t.Fatalf("answer %q: err=%v, want ok=%v", tc.answer, err, tc.ok)
		}
		if !strings.Contains(out.String(), "Replace the version in review? [y/N]") {
			t.Fatalf("answer %q: no prompt in %q", tc.answer, out.String())
		}
	}
}

func TestPendingGuard_NothingInReviewOrAnotherAppsRowIsSilent(t *testing.T) {
	// Only another app's pending row, and this app's decided rows.
	subs := []appapi.Submission{pendingFixture()[0], pendingFixture()[1], pendingFixture()[3]}
	lister, _ := listerOf(subs, nil)
	var out, warn bytes.Buffer
	// The other app's pending version, submitted for THIS app: not a same-version refusal.
	if err := checkPendingReplace(context.Background(), lister, strings.NewReader(""), &out, &warn, pendingSlug, "0.3.0", true); err != nil {
		t.Fatalf("want nil, got %v", err)
	}
	if warn.Len() != 0 || out.Len() != 0 {
		t.Fatalf("want silence, got out=%q warn=%q", out.String(), warn.String())
	}
}

func TestPendingGuard_AFailedReadWarnsAndProceeds(t *testing.T) {
	lister, _ := listerOf(nil, errors.New("503 upstream"))
	var out, warn bytes.Buffer
	if err := checkPendingReplace(context.Background(), lister, strings.NewReader(""), &out, &warn, pendingSlug, "0.2.4", true); err != nil {
		t.Fatalf("want nil, got %v", err)
	}
	if !strings.Contains(warn.String(), "could not check whether a version of pixel-garden is waiting for review") {
		t.Fatalf("warning missing: %q", warn.String())
	}
}

func TestOnceLister_OneReadServesBothGuards(t *testing.T) {
	lister, calls := listerOf(pendingFixture(), nil)
	once := onceLister(lister)
	var warn bytes.Buffer
	if err := checkVersionNotRegression(context.Background(), once, &warn, pendingSlug, "0.3.1", false); err != nil {
		t.Fatalf("version guard: %v", err)
	}
	if err := checkPendingReplace(context.Background(), once, strings.NewReader(""), &warn, &warn, pendingSlug, "0.3.1", true); err != nil {
		t.Fatalf("pending guard: %v", err)
	}
	if *calls != 1 {
		t.Fatalf("want 1 submissions read, got %d", *calls)
	}
}

func TestNextPatchVersion(t *testing.T) {
	for in, want := range map[string]string{
		"0.1.0":         "0.1.1",
		"1.2.9":         "1.2.10",
		"2.0.0-beta.3":  "2.0.1",
		"3.4.5+build.7": "3.4.6",
		"not-a-version": "",
	} {
		if got := nextPatchVersion(in); got != want {
			t.Fatalf("nextPatchVersion(%q) = %q, want %q", in, got, want)
		}
	}
}

// END TO END: the real `app submit` against a fake server, so the wiring (the
// guard's call site, the shared read, the success line) is what is tested, not
// only the function. regressionFixture holds this app's approved 0.5.2 and its
// pending 0.7.1.

// pendingE2EServer answers the submissions route (counting reads), the listing
// read, and the submit route (recording the hit, answering `replaced`).
func pendingE2EServer(t *testing.T) (srv *httptest.Server, reads *int, submitted *bool) {
	t.Helper()
	reads, submitted = new(int), new(bool)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, appapi.SubmissionsPath):
			*reads++
			_ = json.NewEncoder(w).Encode(map[string]any{"submissions": regressionFixture()})
		case strings.HasPrefix(r.URL.Path, listMineTestPath):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"result": map[string]any{"data": map[string]any{"json": []any{}}},
			})
		default:
			*submitted = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"publishRequestId": "pubreq_new", "slug": guardSlug, "version": "0.8.0", "status": "pending",
				"replaced": map[string]any{"publishRequestId": "pubreq_pending", "version": "0.7.1"},
			})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, reads, submitted
}

func TestAppSubmit_SameVersionInReviewIsRefusedBeforeUploading(t *testing.T) {
	withStdinTTY(t, false)
	tmp := t.TempDir()
	writeManifestVersion(t, tmp, guardSlug, "0.7.1")
	srv, _, submitted := pendingE2EServer(t)
	withGuardEnv(t, srv)

	stdout, _, err := run(t, "app", "submit", tmp, "--yes")
	if !errors.Is(err, ErrSameVersionInReview) {
		t.Fatalf("want ErrSameVersionInReview (exit 1), got %v\nstdout:\n%s", err, stdout)
	}
	if !strings.Contains(err.Error(), `set "version" to 0.7.2 in block.manifest.json`) {
		t.Errorf("refusal must name the exact bump, got: %s", err.Error())
	}
	if *submitted {
		t.Error("the submit route was hit; the guard must refuse before uploading")
	}
}

func TestAppSubmit_ANewVersionReplacesTheOneInReviewAndSaysSo(t *testing.T) {
	withStdinTTY(t, false)
	tmp := t.TempDir()
	writeManifestVersion(t, tmp, guardSlug, "0.8.0")
	srv, reads, submitted := pendingE2EServer(t)
	withGuardEnv(t, srv)

	stdout, stderr, err := run(t, "app", "submit", tmp, "--yes")
	if err != nil {
		t.Fatalf("0.8.0 must submit; got %v\nstdout:\n%s\nstderr:\n%s", err, stdout, stderr)
	}
	if !*submitted {
		t.Fatal("the submit route was never hit")
	}
	if !strings.Contains(stderr, "This submit replaces custom-generators@0.7.1, the version waiting for review (pubreq_pending), with 0.8.0.") {
		t.Errorf("the replace must be announced on stderr, got:\n%s", stderr)
	}
	if !strings.Contains(stdout, "It replaces pubreq_pending (0.7.1), which was waiting for review") {
		t.Errorf("the success output must name the replaced submission, got:\n%s", stdout)
	}
	// One read of the submissions route serves the version guard and this one.
	if *reads != 1 {
		t.Errorf("want 1 submissions read, got %d", *reads)
	}
}
