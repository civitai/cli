package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/civitai/cli/internal/config"
	"github.com/civitai/cli/internal/ui"
	"github.com/civitai/cli/pkg/civitai"
	"github.com/spf13/cobra"
)

// withdrawKeepsListing is the ONE sentence naming what a withdraw does to the
// store listing, stated once so `--help`, the confirmation prompt, the refusal
// and the line printed after the withdraw lands cannot drift apart. Three
// separate copies of one claim are how issue #350 happened.
//
// WHAT THE SERVER DOES, traced in `civitai/civitai` (#12500), not assumed:
// `withdrawRequest` no longer deletes the pre-approval draft listing that
// `app submit` minted for a FIRST version. It keeps the draft (owner unchanged,
// name, links, icon, cover, screenshots and captions all on it) and only
// touches its `updatedAt`, which restarts the draft's 14-day activity clock. A
// later submit of the same slug by the same owner REUSES that draft. The server
// never deletes an idle draft on its own: one with no pending or approved
// request and no activity for 14 days can be taken over when ANOTHER user claims
// that name (draft-listing-reservation.ts). The 5-draft limit there applies only
// when App Assistant creates a draft, never to `app submit`, so this CLI does
// not mention it. A withdraw of a later version leaves the
// app's live listing untouched — except a moderator-required re-review, whose
// withdraw takes the listing down until a moderator relists it.
//
// Before #12500 the same call deleted the draft and everything on it; this CLI
// said so (#350). Do not reintroduce that claim without re-checking the server.
//
// SCOPED, because the CLI cannot tell which case a publish-request id is: it
// has only the id, and finding out would cost new reads on a path that must
// work when something is already wrong. So the sentence names the first-version
// case and the approved-app case, with the re-review exception, and the runtime
// surfaces point at --help (withdrawListingNote) for the detail.
const withdrawKeepsListing = "For a first version, the draft store listing and its media are kept — a new submit picks them up; " +
	"with nothing in review, someone else can claim its name after 14 days without activity. " +
	"An approved app keeps its live listing, unless this was a moderator-required re-review"

// withdrawListingNote is withdrawKeepsListing as printed at the point of use
// (after the withdraw, in the prompt, in the refusal), where --help is the
// place the re-review exception is explained.
const withdrawListingNote = withdrawKeepsListing + " (see --help)."

// withdrawListingCaveat is the qualification that accompanies every place this
// CLI tells an author their listing media "carries forward".
//
// 🔴 IT IS ONE CONSTANT BECAUSE THREE COPIES OF ONE CLAIM WAS THE BUG (#350).
// The README quickstart, `app listing --help` and `app submit`'s success output
// each make the claim; TestCarriesForwardClaimsAreQualifiedEverywhere is the
// ledger, and it covers the README too (which cannot import a Go constant, so
// the guard is what keeps the prose and the help in step).
//
// WHAT IT CLAIMS. Approval carries the media onto the live listing; a withdraw
// or a moderator's reject keeps the draft (civitai/civitai#12500), so a new
// submit of the same app picks it up; with nothing in review, another user can
// claim its name after 14 days without activity. A moderator can still remove a listing as a
// deliberate action, which this sentence does not promise against.
//
// ON-SITE ONLY: an off-site reject still deletes its draft. Both surfaces that
// print it (`app submit`'s heads-up and `app listing --help`, right after
// "`civitai app submit` mints your listing as a DRAFT") are about the draft
// `app submit` mints, which is always on-site; do not reuse it on an off-site
// surface.
//
// It is interpolated mid-sentence after "they " and after "It will", so it must
// open with a verb that reads after both.
const withdrawListingCaveat = "carry forward on approval and stay on the draft for your next submit if it is withdrawn or rejected " +
	"(with nothing in review, someone else can claim its name after 14 days without activity)"

func newAppWithdrawCmd() *cobra.Command {
	var idFlag string
	var assumeYes bool

	cmd := &cobra.Command{
		Use:   "withdraw [pubreq-id]",
		Short: "Withdraw your own pending App submission",
		Long: `Withdraw your own pending App submission. To UPDATE a version that is still in
review, do not withdraw it: raise the version and run civitai app submit again,
which replaces the version in review and keeps its store listing.

WHAT HAPPENS TO THE STORE LISTING —
` + strings.Join(wrapRunes(withdrawKeepsListing+".", 78), "\n") + `

For a first version that listing is a draft: its name, links, icon, cover and
screenshots stay on it, and a submit of the same app reuses it. An app that is
already approved keeps its live listing; the one exception is a re-review a
moderator required, whose withdraw takes the listing down until a moderator
relists it. A moderator rejecting a submission keeps the draft for your
resubmit too.

Calls the token-authenticated, self-scoped withdraw route
(POST /api/v1/blocks/withdraw) with your stored credential — you can only ever
withdraw your OWN submissions. Both a personal API key and an OAuth login
(civitai login) work; the OAuth token must carry the Apps submit scope
(the same gate the submit route uses).

Only a submission still in the 'pending' review state can be withdrawn; an
already-approved/rejected (or already-withdrawn) request cannot. Withdrawing is
idempotent: withdrawing an already-withdrawn request still succeeds.

Pass the publish-request id as a positional argument or via --id (find it with
"civitai app status").

CONFIRMATION: a withdraw takes the submission out of review — only a new submit
puts it back, and a withdrawn moderator-required re-review leaves the listing
down until a moderator relists it — so an interactive run asks first. Pass --yes/-y to
skip the prompt in a script; a non-interactive shell without --yes REFUSES
rather than withdrawing silently.`,
		Example: `  civitai app withdraw pubreq_01H        # withdraw by publish-request id (asks first)
  civitai app withdraw --id pubreq_01H   # same, via the flag
  civitai app withdraw pubreq_01H --yes  # skip the prompt (scripts/CI)`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cfg, err := config.Load()
			if err != nil {
				return err
			}
			if cfg.Token() == "" {
				return civitai.Tag(civitai.ErrUnauthorized, fmt.Errorf("no token configured — run `civitai login` (or set CIVITAI_TOKEN)"))
			}

			// Both refusals below are about the INVOCATION (a mutually exclusive
			// pair, and a missing required id), so both are usage errors —
			// exit 2, like the bad-flag-name errors Cobra already tags.
			if idFlag != "" && len(args) == 1 {
				return asUsageError(fmt.Errorf("pass the publish-request id as an argument OR via --id, not both"))
			}
			id := idFlag
			if id == "" && len(args) == 1 {
				id = args[0]
			}
			id = strings.TrimSpace(id)
			if id == "" {
				return asUsageError(fmt.Errorf("a publish-request id is required — pass it as an argument or with --id (find it via `civitai app status`)"))
			}

			// 🔴 The gate runs BEFORE the client is even constructed, so a refusal
			// cannot have issued a request. "Nothing was sent" is then
			// structural rather than a claim — TestAppWithdrawNonTTYRefusalIssuesNoRequest
			// asserts the server saw zero hits.
			if err := confirmWithdraw(cmd, id, assumeYes); err != nil {
				return err
			}

			client := newAppAPIClient(cfg, "")
			ctx := context.Background()

			if err := client.WithdrawRequest(ctx, id); err != nil {
				return err
			}
			out, errw := cmd.OutOrStdout(), cmd.ErrOrStderr()
			fmt.Fprintln(out, ui.Success(fmt.Sprintf("Withdrew %s", id)))
			// 🔴 Repeated at the point of use, not just in --help: a `--yes` run
			// never saw the prompt, and the line printed after the thing happened is
			// the one place the author is guaranteed to read. Issue #350 was found by
			// a user whose only signal was a bare "Withdrew …" and rc=0. The fact it
			// states changed with civitai/civitai#12500 (the listing is now kept);
			// the reason to print it at all did not.
			fmt.Fprintln(errw, ui.For(errw).Dim(withdrawListingNote))
			return nil
		},
	}
	cmd.Flags().StringVar(&idFlag, "id", "", "the publish-request id to withdraw (pubreq_...)")
	cmd.Flags().BoolVarP(&assumeYes, "yes", "y", false, "skip the confirmation and withdraw (required in a non-interactive shell)")
	return cmd
}

// confirmWithdraw gates the withdraw mutation, mirroring confirmSubmit,
// confirmGenerate and confirmCancel.
//
// Withdraw was the one App mutation that did NOT gate (issue #350), back when
// it also deleted a first version's draft listing. The server keeps that
// listing now (civitai/civitai#12500), but a withdraw still takes the
// submission out of review — only a new submit puts it back — and it is not the
// way to UPDATE a version in review (a new submit replaces it). So the gate
// stays, and its copy says what a withdraw does and what to run instead.
//
//   - --yes/-y              → proceed without prompting.
//   - non-TTY without --yes → REFUSE (never hang, never withdraw silently).
//   - interactive TTY       → say what happens, prompt, proceed only on "y".
//
// Everything it prints goes to STDERR so stdout stays machine-clean.
//
// 🔴 The prompt DEFAULTS TO NO: the switch enumerates the ACCEPTING answers and
// everything else — including a bare Enter — aborts. Rewriting it to enumerate
// the refusing answers instead would turn `[y/N]` into `[Y/n]` and withdraw a
// submission on a stray keystroke.
//
// IT DOES NOT LOOK THE LISTING UP FIRST: the prompt states the server's rule
// rather than reading the listing, so a path whose job is to be reachable when
// something is already wrong does not gain three more reads.
//
// The id is the user's own positional argument and is echoed exactly, not
// sanitised — same rule as confirmCancel (civitai/cli#393).
func confirmWithdraw(cmd *cobra.Command, publishRequestID string, assumeYes bool) error {
	if assumeYes {
		return nil
	}
	if !stdinIsTTY() {
		return fmt.Errorf("refusing to withdraw without --yes in a non-interactive shell — it takes %s out of review. %s "+
			"Pass --yes to confirm, or raise the version and run `civitai app submit` to update it instead",
			publishRequestID, withdrawListingNote)
	}

	errw := cmd.ErrOrStderr()
	st := ui.For(errw)
	fmt.Fprintf(errw, "About to withdraw %s.\n", publishRequestID)
	fmt.Fprintln(errw, st.Dim("It leaves review; to UPDATE it instead, raise the version and run `civitai app submit` again."))
	fmt.Fprintln(errw, st.Dim(withdrawListingNote))
	fmt.Fprint(errw, "Withdraw it? [y/N]: ")

	r := bufio.NewReader(cmd.InOrStdin())
	line, _ := r.ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	default:
		return errors.New("withdraw aborted")
	}
}
