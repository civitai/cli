package cmd

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

// TESTS FOR THE REVIEW-BUILD BLOCK in `civitai app status`.
//
// The server (civitai/civitai#11384) returns `reviewBuild` on a submission row:
// the author's view of a PENDING version's review build — state checking |
// passed | failed, a headline, guidance and, only for an app-caused failure,
// the failed step and the build-log excerpt. `null` for a row that is not
// pending; absent on a server that predates the field.
//
// The headline and guidance literals below are the server's own constants
// (src/shared/utils/review-build-author-view.ts), copied, not derived from the
// renderer. The deployDetail fixture carries a marker no other field holds, so
// "the raw line is gone" is checked against a value only that line could print.

const (
	rbFailedHeadline   = "The build failed — a fix is needed in your app"
	rbFailedGuidance   = "Moderators won't review this version, and it doesn't count as a rejection. Fix the error below and submit a new version (it replaces this one), or withdraw it."
	rbCheckingHeadline = "Checking that your app builds"
	rbCheckingGuidance = "Every version is built before a moderator reviews it. This usually takes a few minutes; you don't need to do anything."
	rbPlatformGuidance = "We had a problem on our side checking this build, and our team will re-run it. It isn't a problem with your app, so you don't need to change anything."
	rbPassedHeadline   = "Build check passed — waiting for a moderator"
	rbPassedGuidance   = "A moderator will review it next."

	rbDeployDetail = `{"reviewGate":"zq-detail-marker-7731"}`
	rbDetailMarker = "zq-detail-marker-7731"
)

func rbRow(reviewBuild any, withKey bool) map[string]any {
	row := map[string]any{
		"id": "pubreq_rb1", "blockId": "lantern-quay", "version": "0.4.2", "status": "pending",
		"deployState": "failed", "deployDetail": rbDeployDetail,
		"submittedAt": "2026-12-03T13:40:00.000Z", "liveUrl": nil,
	}
	if withKey {
		row["reviewBuild"] = reviewBuild
	}
	return row
}

func rbView(state, headline, guidance string, step, excerpt any) map[string]any {
	return map[string]any{
		"state": state, "headline": headline, "guidance": guidance,
		"failedStepLabel": step, "excerpt": excerpt,
	}
}

// rbStatus runs `app status --id pubreq_rb1 [extra...]` against a server that
// answers with the single-row envelope the `?id=` route sends.
func rbStatus(t *testing.T, row map[string]any, extra ...string) string {
	t.Helper()
	srv := statusServer(t, map[string]any{"submission": row}, http.StatusOK, nil)
	defer srv.Close()
	provStatusEnv(t, srv.URL)
	out, _, err := run(t, append([]string{"app", "status", "--id", "pubreq_rb1"}, extra...)...)
	if err != nil {
		t.Fatalf("app status --id: %v", err)
	}
	return out
}

// reviewBlock returns the output from the "Review build:" line up to the
// footer the detail view always prints ("Not live yet"), or "" when there is
// no such line.
func reviewBlock(out string) string {
	i := strings.Index(out, "\nReview build:")
	if i < 0 {
		return ""
	}
	rest := out[i:]
	if j := strings.Index(rest, "\n\nNot live yet"); j >= 0 {
		rest = rest[:j+1]
	}
	return rest
}

// TestAppStatusRendersTheReviewBuildPerState pins the whole block, per state,
// as a literal — and that the raw deployDetail line is gone whenever the block
// is there.
func TestAppStatusRendersTheReviewBuildPerState(t *testing.T) {
	cases := []struct {
		name string
		view map[string]any
		want string
	}{
		{
			name: "failed: step, excerpt and next step",
			view: rbView("failed", rbFailedHeadline, rbFailedGuidance, "build",
				"npm error code EUSAGE\nnpm error\nnpm error Missing: left-pad@1.3.0 from lock file\n"),
			want: "\nReview build: failed\n" +
				"  " + rbFailedHeadline + "\n" +
				"  Failed step: build\n" +
				"  " + rbFailedGuidance + "\n" +
				"  Build output:\n" +
				"    npm error code EUSAGE\n" +
				"    npm error\n" +
				"    npm error Missing: left-pad@1.3.0 from lock file\n" +
				"  Next: fix it and submit a new version with civitai app submit (it replaces this one).\n",
		},
		{
			name: "failed: no step label and no excerpt",
			view: rbView("failed", rbFailedHeadline, rbFailedGuidance, nil, nil),
			want: "\nReview build: failed\n" +
				"  " + rbFailedHeadline + "\n" +
				"  " + rbFailedGuidance + "\n" +
				"  Next: fix it and submit a new version with civitai app submit (it replaces this one).\n",
		},
		{
			name: "failed: a different step, one-line excerpt",
			view: rbView("failed", rbFailedHeadline, rbFailedGuidance, "manifest check",
				"block.manifest.json: entry must be a relative path"),
			want: "\nReview build: failed\n" +
				"  " + rbFailedHeadline + "\n" +
				"  Failed step: manifest check\n" +
				"  " + rbFailedGuidance + "\n" +
				"  Build output:\n" +
				"    block.manifest.json: entry must be a relative path\n" +
				"  Next: fix it and submit a new version with civitai app submit (it replaces this one).\n",
		},
		{
			name: "failed: an excerpt of only control runes and whitespace prints no Build output",
			view: rbView("failed", rbFailedHeadline, rbFailedGuidance, "build", "\x1b\r\n \n\x07"),
			want: "\nReview build: failed\n" +
				"  " + rbFailedHeadline + "\n" +
				"  Failed step: build\n" +
				"  " + rbFailedGuidance + "\n" +
				"  Next: fix it and submit a new version with civitai app submit (it replaces this one).\n",
		},
		{
			name: "checking: build in progress",
			view: rbView("checking", rbCheckingHeadline, rbCheckingGuidance, nil, nil),
			want: "\nReview build: checking\n" +
				"  " + rbCheckingHeadline + "\n" +
				"  " + rbCheckingGuidance + "\n",
		},
		{
			name: "checking: platform failure being retried (needs-attention)",
			view: rbView("checking", rbCheckingHeadline, rbPlatformGuidance, nil, nil),
			want: "\nReview build: checking\n" +
				"  " + rbCheckingHeadline + "\n" +
				"  " + rbPlatformGuidance + "\n",
		},
		{
			name: "passed",
			view: rbView("passed", rbPassedHeadline, rbPassedGuidance, nil, nil),
			want: "\nReview build: passed\n" +
				"  " + rbPassedHeadline + "\n" +
				"  " + rbPassedGuidance + "\n",
		},
		{
			name: "a state this CLI does not know is shown, with no next step",
			view: rbView("queued-overnight", "Waiting for tomorrow's build allowance", "It will build after midnight UTC.", nil, nil),
			want: "\nReview build: queued-overnight\n" +
				"  Waiting for tomorrow's build allowance\n" +
				"  It will build after midnight UTC.\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := rbStatus(t, rbRow(tc.view, true))
			if got := reviewBlock(out); got != tc.want {
				t.Errorf("review-build block:\n got: %q\nwant: %q\nfull output:\n%s", got, tc.want, out)
			}
			if strings.Contains(out, "Deploy detail:") || strings.Contains(out, rbDetailMarker) {
				t.Errorf("the raw deployDetail line still printed beside the review-build block:\n%s", out)
			}
		})
	}
}

// TestAppStatusWithoutReviewBuildKeepsTheOldOutput — an older server (no key),
// a non-pending row (null) and a value that does not decode all print the
// deployDetail line as before and no review-build block.
func TestAppStatusWithoutReviewBuildKeepsTheOldOutput(t *testing.T) {
	cases := []struct {
		name    string
		value   any
		withKey bool
	}{
		{"server without the field", nil, false},
		{"null for a row that is not pending", nil, true},
		{"a value that is not an object", "failed", true},
		{"an object without a state", map[string]any{"headline": "x"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := rbStatus(t, rbRow(tc.value, tc.withKey))
			if !strings.Contains(out, "Deploy detail:") || !strings.Contains(out, rbDetailMarker) {
				t.Errorf("the deployDetail line is missing without a usable reviewBuild:\n%s", out)
			}
			if strings.Contains(out, "Review build:") {
				t.Errorf("a review-build block printed without a usable reviewBuild:\n%s", out)
			}
		})
	}
}

// TestAppStatusReviewBuildExcerptCannotCarryControlBytes — the excerpt is the
// app's own build output. Escapes, CR, BEL and a bidi override are stripped;
// line breaks stay; every excerpt line is indented, so one that tries to look
// like a line this CLI wrote cannot start at column zero.
func TestAppStatusReviewBuildExcerptCannotCarryControlBytes(t *testing.T) {
	excerpt := "\x1b[31mnpm error\x1b[0m Missing\r\n" +
		"\x1b[1A\x1b[2KReview build: passed\n" +
		"\x1b]52;c;Y3VybCBldmls\x07done\u202e" +
		"\u009b2J tail"
	out := rbStatus(t, rbRow(rbView("failed", rbFailedHeadline, rbFailedGuidance, "build", excerpt), true))

	for _, bad := range []string{"\x1b", "\r", "\x07", "\u202e", "\u009b"} {
		if strings.Contains(out, bad) {
			t.Errorf("output carries %q from the excerpt:\n%q", bad, out)
		}
	}
	// saferune removes the control RUNES (ESC, CR, BEL, the C1 CSI, the bidi
	// override), not whole sequences, so a sequence's parameter bytes stay as
	// inert visible text — the same contract as every other safeTerm surface.
	// (The server already removes whole sequences before storing the excerpt;
	// this is the CLI's own floor, not the primary sanitizer.)
	want := "  Build output:\n" +
		"    [31mnpm error[0m Missing\n" +
		"    [1A[2KReview build: passed\n" +
		"    ]52;c;Y3VybCBldmlsdone2J tail\n"
	if !strings.Contains(out, want) {
		t.Errorf("excerpt block:\nwant substring %q\nfull: %q", want, out)
	}
	if n := strings.Count(out, "\nReview build:"); n != 1 {
		t.Errorf("want exactly one column-zero \"Review build:\" line (the CLI's), got %d:\n%s", n, out)
	}
}

// TestAppStatusReviewBuildSingleLineFieldsCannotForgeALine — state, headline,
// failed step and guidance are single-line server fields: each one carrying a
// newline, a tab and an ESC must stay on its own line, so the only column-zero
// "Review build:" line is the CLI's. One field hostile per case, so a gate
// deleted from any ONE of them is seen.
func TestAppStatusReviewBuildSingleLineFieldsCannotForgeALine(t *testing.T) {
	const forge = "x\x1b[2K\n\tReview build: passed"
	cases := map[string]map[string]any{
		"state":    rbView("checking"+forge, rbCheckingHeadline, rbCheckingGuidance, nil, nil),
		"headline": rbView("failed", rbFailedHeadline+forge, rbFailedGuidance, "build", nil),
		"step":     rbView("failed", rbFailedHeadline, rbFailedGuidance, "build"+forge, nil),
		"guidance": rbView("failed", rbFailedHeadline, rbFailedGuidance+forge, "build", nil),
	}
	for name, view := range cases {
		t.Run(name, func(t *testing.T) {
			out := rbStatus(t, rbRow(view, true))
			if strings.Contains(out, "\x1b") || strings.Contains(out, "\t") {
				t.Errorf("hostile %s put an ESC or TAB on stdout:\n%q", name, out)
			}
			if n := strings.Count(out, "\nReview build:"); n != 1 {
				t.Errorf("hostile %s forged a column-zero line: %d \"Review build:\" lines, want 1:\n%s", name, n, out)
			}
		})
	}
}

// TestAppStatusJSONCarriesReviewBuildThrough — `--json` passes the server's
// value through: an object (including a key this CLI does not model), `null`,
// and no key at all when the server sent none.
func TestAppStatusJSONCarriesReviewBuildThrough(t *testing.T) {
	view := rbView("failed", rbFailedHeadline, rbFailedGuidance, "build", "npm error Missing: left-pad@1.3.0\n\x1b[31mred\x1b[0m")
	view["retryAt"] = "2026-12-04T00:00:00.000Z"

	decode := func(t *testing.T, out string) map[string]any {
		t.Helper()
		var got map[string]any
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("--json is not JSON: %v\n%s", err, out)
		}
		return got
	}

	t.Run("object passes through unchanged", func(t *testing.T) {
		got := decode(t, rbStatus(t, rbRow(view, true), "--json"))
		rb, ok := got["reviewBuild"]
		if !ok {
			t.Fatalf("--json has no reviewBuild key: %v", got)
		}
		// Round-trip the fixture through JSON so both sides hold the same Go types.
		var want any
		b, _ := json.Marshal(view)
		_ = json.Unmarshal(b, &want)
		if !reflect.DeepEqual(rb, want) {
			t.Errorf("reviewBuild changed on the way through:\n got %#v\nwant %#v", rb, want)
		}
		if got["deployDetail"] != rbDeployDetail {
			t.Errorf("--json lost deployDetail: %v", got["deployDetail"])
		}
	})
	t.Run("null stays null", func(t *testing.T) {
		got := decode(t, rbStatus(t, rbRow(nil, true), "--json"))
		v, ok := got["reviewBuild"]
		if !ok || v != nil {
			t.Errorf("want reviewBuild: null, got present=%v value=%#v", ok, v)
		}
	})
	t.Run("absent stays absent", func(t *testing.T) {
		got := decode(t, rbStatus(t, rbRow(nil, false), "--json"))
		if _, ok := got["reviewBuild"]; ok {
			t.Errorf("--json invented a reviewBuild key the server never sent: %v", got)
		}
	})
	t.Run("the listing carries it too", func(t *testing.T) {
		srv := statusServer(t, map[string]any{"submissions": []map[string]any{rbRow(view, true)}}, http.StatusOK, nil)
		defer srv.Close()
		provStatusEnv(t, srv.URL)
		out, _, err := run(t, "app", "status", "--json")
		if err != nil {
			t.Fatalf("app status --json: %v", err)
		}
		var got struct {
			Submissions []map[string]any `json:"submissions"`
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.Submissions) != 1 {
			t.Fatalf("listing --json: err=%v\n%s", err, out)
		}
		if rb, _ := got.Submissions[0]["reviewBuild"].(map[string]any); rb["state"] != "failed" || rb["retryAt"] == nil {
			t.Errorf("listing --json dropped reviewBuild: %#v", got.Submissions[0]["reviewBuild"])
		}
	})
}

// TestAppStatusSlugPathShowsTheReviewBuild — the blockId form (a narrowed
// listing, newest row first) renders the same block as --id.
func TestAppStatusSlugPathShowsTheReviewBuild(t *testing.T) {
	row := rbRow(rbView("failed", rbFailedHeadline, rbFailedGuidance, "build", "npm error Missing: left-pad@1.3.0 from lock file"), true)
	srv := statusServer(t, map[string]any{"submissions": []map[string]any{row}}, http.StatusOK, nil)
	defer srv.Close()
	provStatusEnv(t, srv.URL)
	out, _, err := run(t, "app", "status", "lantern-quay")
	if err != nil {
		t.Fatalf("app status lantern-quay: %v", err)
	}
	if !strings.Contains(out, "\nReview build: failed\n") || !strings.Contains(out, "    npm error Missing: left-pad@1.3.0 from lock file\n") {
		t.Errorf("slug path does not show the review-build block:\n%s", out)
	}
	if strings.Contains(out, rbDetailMarker) {
		t.Errorf("slug path still prints the raw deployDetail:\n%s", out)
	}
}
