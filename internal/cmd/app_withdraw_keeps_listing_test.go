package cmd

import (
	"bytes"
	"strings"
	"testing"
)

// Coverage for the withdraw copy after civitai/civitai#12500: the platform now
// KEEPS a first version's pre-approval draft listing on withdraw (and on
// reject) — name, links, icon, cover and screenshots — and a new submit of the
// same app reuses it. With nothing in review, another user can claim the
// draft's name after 14 days without activity.
//
// Every string here is a LITERAL, whole, so the file compiles against the
// pre-change code and can be watched to fail there: before this change the CLI
// told the author the listing "went with it" and to re-attach the media, which
// was the exact opposite of what the server does.
//
// The structural guarantees of the #350 gate (a refusal issues no request, the
// prompt defaults to No, the note is on stderr) stay in
// app_withdraw_confirm_test.go; this file pins what the words now claim.

// The line printed after a successful withdraw. A `--yes` run never sees the
// prompt, so this is its only signal about the listing (#350) — it must still
// be printed, and it must now say the listing is KEPT.
func TestAppWithdrawSuccessLineSaysTheListingIsKept(t *testing.T) {
	withStdinTTY(t, false)
	srv, hits := countingWithdrawServer(t, 200)
	withdrawEnv(t, srv.URL)

	out, errb, err := run(t, "app", "withdraw", "pubreq_01H", "--yes")
	if err != nil {
		t.Fatalf("app withdraw --yes: %v", err)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("--yes issued %d request(s), want exactly 1", n)
	}
	const wantErr = "For a first version, the draft store listing and its media are kept — a new submit picks them up; " +
		"with nothing in review, someone else can claim its name after 14 days without activity. " +
		"An approved app keeps its live listing, unless this was a moderator-required re-review (see --help).\n"
	if errb != wantErr {
		t.Errorf("post-withdraw note:\n  got  %q\n  want %q", errb, wantErr)
	}
	if out != "✓ Withdrew pubreq_01H\n" {
		t.Errorf("stdout must carry only the success line, got %q", out)
	}
}

// The non-interactive refusal, whole.
func TestAppWithdrawRefusalSaysTheListingIsKept(t *testing.T) {
	withStdinTTY(t, false)
	c, out := newConfirmCmd("")
	err := confirmWithdraw(c, "pubreq_01H", false)
	if err == nil {
		t.Fatal("a non-TTY withdraw without --yes must refuse")
	}
	const want = "refusing to withdraw without --yes in a non-interactive shell — it takes pubreq_01H out of review. " +
		"For a first version, the draft store listing and its media are kept — a new submit picks them up; " +
		"with nothing in review, someone else can claim its name after 14 days without activity. " +
		"An approved app keeps its live listing, unless this was a moderator-required re-review (see --help). " +
		"Pass --yes to confirm, or raise the version and run `civitai app submit` to update it instead"
	if err.Error() != want {
		t.Errorf("refusal:\n  got  %q\n  want %q", err.Error(), want)
	}
	if out.String() != "" {
		t.Errorf("a refusal must not also print a prompt: %q", out.String())
	}
}

// The interactive prompt, whole.
func TestConfirmWithdrawPromptSaysTheListingIsKept(t *testing.T) {
	withStdinTTY(t, true)
	c, out := newConfirmCmd("n\n")
	if err := confirmWithdraw(c, "pubreq_01H", false); err == nil {
		t.Fatal("answering n must abort")
	}
	const want = "About to withdraw pubreq_01H.\n" +
		"It leaves review; to UPDATE it instead, raise the version and run `civitai app submit` again.\n" +
		"For a first version, the draft store listing and its media are kept — a new submit picks them up; " +
		"with nothing in review, someone else can claim its name after 14 days without activity. " +
		"An approved app keeps its live listing, unless this was a moderator-required re-review (see --help).\n" +
		"Withdraw it? [y/N]: "
	if out.String() != want {
		t.Errorf("prompt:\n  got  %q\n  want %q", out.String(), want)
	}
}

// `app withdraw --help` states the kept-listing facts and no longer the
// deletion it used to describe.
func TestWithdrawHelpSaysTheListingIsKept(t *testing.T) {
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	out, _, err := run(t, "app", "withdraw", "--help")
	if err != nil {
		t.Fatalf("app withdraw --help: %v", err)
	}
	got := norm(out)
	for _, want := range []string{
		"WHAT HAPPENS TO THE STORE LISTING — For a first version, the draft store listing and its media are kept — " +
			"a new submit picks them up; with nothing in review, someone else can claim its name after 14 days " +
			"without activity. An approved app keeps its live listing, unless this was a moderator-required re-review.",
		// Through "relists it." so the re-review exception cannot be deleted silently.
		"For a first version that listing is a draft: its name, links, icon, cover and screenshots stay on it, " +
			"and a submit of the same app reuses it. An app that is already approved keeps its live listing; " +
			"the one exception is a re-review a moderator required, whose withdraw takes the listing down until " +
			"a moderator relists it.",
		"Withdrawing is idempotent: withdrawing an already-withdrawn request still succeeds.",
		"CONFIRMATION: a withdraw takes the submission out of review — only a new submit puts it back, and a " +
			"withdrawn moderator-required re-review leaves the listing down until a moderator relists it — so an " +
			"interactive run asks first. Pass --yes/-y to skip the prompt in a script; a non-interactive " +
			"shell without --yes REFUSES rather than withdrawing silently.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("`app withdraw --help` does not say:\n  %s\n--- help ---\n%s", want, out)
		}
	}
	for _, gone := range []string{"DELETES", "deleting a listing", "EMPTY listing", "does not come back",
		"copy the captions", "NOT A FREE REPAIR", "WITH RESPECT TO THE SUBMISSION ONLY", "expires", "at most 5"} {
		if strings.Contains(got, gone) {
			t.Errorf("`app withdraw --help` still carries the retracted claim %q", gone)
		}
	}
}

// The carries-forward caveat, whole, on all three surfaces that print it.
func TestListingCaveatSaysWithdrawAndRejectKeepTheMedia(t *testing.T) {
	norm := func(s string) string { return strings.Join(strings.Fields(s), " ") }
	const caveat = "carry forward on approval and stay on the draft for your next submit if it is withdrawn or " +
		"rejected (with nothing in review, someone else can claim its name after 14 days without activity)"

	var submitHeadsUp bytes.Buffer
	printListingFloorHeadsUp(&submitHeadsUp)
	listingHelp, _, err := run(t, "app", "listing", "--help")
	if err != nil {
		t.Fatalf("app listing --help: %v", err)
	}
	for _, s := range []struct{ name, body, sentence string }{
		{"`app submit` success output", submitHeadsUp.String(),
			"You can add them NOW, while the app is in review — they " + caveat + ":"},
		{"`app listing --help`", listingHelp,
			"so its media is settable while pending review. It will " + caveat + ". Source files are checked"},
		{"README.md", readREADME(t),
			"A resubmit's store-listing media — icon, cover, screenshots — " + caveat + ".** " +
				"`civitai app withdraw` still asks first and needs `--yes` in a script: it takes the submission " +
				"out of review, and only a new submit puts it back."},
	} {
		if !strings.Contains(norm(s.body), s.sentence) {
			t.Errorf("%s does not render the caveat as the sentence:\n  %s", s.name, s.sentence)
		}
		for _, gone := range []string{"deletes the listing", "Do not hand-caption", "is therefore destructive",
			"expires after 14 days"} {
			if strings.Contains(norm(s.body), gone) {
				t.Errorf("%s still carries the retracted claim %q", s.name, gone)
			}
		}
	}
}
