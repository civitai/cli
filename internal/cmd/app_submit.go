package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/civitai/cli/internal/appapi"
	"github.com/civitai/cli/internal/config"
	"github.com/civitai/cli/internal/credscan"
	"github.com/civitai/cli/internal/manifest"
	"github.com/civitai/cli/internal/pkgzip"
	"github.com/civitai/cli/internal/ui"
	"github.com/civitai/cli/internal/validate"
	"github.com/civitai/cli/pkg/civitai"
	"github.com/spf13/cobra"
)

// submitDiagnosisEntries is how many bundle entries the failure diagnosis names.
// Small on purpose: the list is printed under an error the author is already
// reading, and #423's cause (a directory of review screenshots) is visible in
// the first few rows because the offending files were the big ones. A longer
// list would bury the size line above it, which is the more important fact.
const submitDiagnosisEntries = 5

// printSubmitSizeDiagnosis writes what the CLI knows about the bundle whose
// upload just failed: the size of the request it put on the connection, and the
// largest entries those bytes were made of.
//
// 🔴 IT IS AN ACCOUNT OF WHAT WAS SENT, NOT A DIAGNOSIS OF WHY IT WAS REFUSED,
// and the wording keeps that line. The CLI cannot see the server's limits: it
// does not know this failure is about size, and it must not imply it does —
// this same block prints under a 500 that has nothing to do with the bundle.
// See issue #423 for the failure that made the distinction matter, and pkgzip's
// cap comment for why the honest move is to report rather than refuse.
//
// 🔴 "up to", AND THAT WORD IS THE WHOLE OF A SECOND MEASURED DEFECT. This block
// used to print only when httptrace reported the request written CLEANLY, so the
// count was exact. #637 widened that — a submit cut short mid-body had genuinely
// sent bytes and was being told it had sent none — and widening WHEN the block
// prints without touching WHAT IT SAYS left it asserting a full body count over a
// partial transfer. Measured: a mid-body timeout printed 8,388,627 bytes where
// the server had received 233,266, and a connection dropped at accept printed the
// same number on 4 of 5 runs having delivered essentially nothing. That is #423's
// own defect — "the server received 0 bytes while the CLI reported 12,587,785" —
// reached through a different door. The number is an upper bound on what arrived
// and the line now says so. printSubmitSizeRefusal keeps the exact form: nothing
// was sent there, so there is no transfer to fall short of.
//
// It is on the FAILURE path only. On a success there is nothing to diagnose,
// and the size already appears on the `Packaged …` line for anyone who wants
// it — printing an entry table after every submit would train people to skip
// the block, which is precisely when it is worth reading.
func printSubmitSizeDiagnosis(w io.Writer, zipBytes []byte, prov appapi.Provenance) {
	fmt.Fprintf(w, "\nWhat this CLI sent (it cannot tell whether that is why the submit failed):\n")
	fmt.Fprintf(w, "  up to %d bytes on the wire — a %d-byte zip, base64-encoded into a JSON body.\n",
		appapi.SubmitBodySize(len(zipBytes), prov), len(zipBytes))

	entries, err := pkgzip.LargestEntries(zipBytes, submitDiagnosisEntries)
	if err == nil && len(entries) > 0 {
		fmt.Fprintf(w, "  largest entries in the bundle (compressed / original):\n")
		for _, e := range entries {
			fmt.Fprintf(w, "    %10d / %-10d  %s\n", e.Compressed, e.Uncompressed, e.Name)
		}
	}

	for _, line := range wrapRunes("The size the server applies any request-body limit to is the first number, "+
		"not the zip. This CLI's own size caps are not the server's and are much higher, so clearing them is "+
		"not a prediction that a submit will be accepted (issue #423). If the bundle carries files the platform "+
		"build does not need, drop them and retry:", 78) {
		fmt.Fprintf(w, "  %s\n", line)
	}
	fmt.Fprintf(w, "    %s   # writes the exact .zip, so you can list it before retrying\n",
		ui.Code("civitai app submit --package-only"))
}

// printSubmitSizeRefusal writes what the CLI WOULD have sent, for a bundle it
// declined to upload at all.
//
// 🔴 THE TENSE IS THE WHOLE POINT. printSubmitSizeDiagnosis says "What this CLI
// sent" and "it cannot tell whether that is why the submit failed" — both true
// on the upload-failed path and both FALSE here: nothing was sent, and the CLI
// knows exactly why, because it decided. Reusing that block for this case was a
// measured defect (the server received 0 bytes while the CLI reported
// 12,587,785 on the wire), so this is a separate function rather than a flag on
// that one — the two blocks disagree about the facts, not just the wording.
//
// It keeps the entry list, because the refusal's own message tells the author
// that `civitai app submit` lists the largest entries; dropping it would make
// that sentence false in the other direction.
func printSubmitSizeRefusal(w io.Writer, zipBytes []byte, prov appapi.Provenance) {
	fmt.Fprintf(w, "\nWhat this CLI would have sent (nothing was uploaded — it stopped before contacting the server):\n")
	fmt.Fprintf(w, "  %d bytes on the wire — a %d-byte zip, base64-encoded into a JSON body.\n",
		appapi.SubmitBodySize(len(zipBytes), prov), len(zipBytes))

	entries, err := pkgzip.LargestEntries(zipBytes, submitDiagnosisEntries)
	if err == nil && len(entries) > 0 {
		fmt.Fprintf(w, "  largest entries in the bundle (compressed / original):\n")
		for _, e := range entries {
			fmt.Fprintf(w, "    %10d / %-10d  %s\n", e.Compressed, e.Uncompressed, e.Name)
		}
	}

	for _, line := range wrapRunes("The first number is what the limit applies to, not the zip. Drop what the "+
		"platform build does not need and retry. If you believe the server now accepts more than this CLI "+
		"expects, --allow-oversize submits anyway:", 78) {
		fmt.Fprintf(w, "  %s\n", line)
	}
	fmt.Fprintf(w, "    %s   # writes the exact .zip, so you can list it before retrying\n",
		ui.Code("civitai app submit --package-only"))
}

// skippedListCap is how many skipped paths the `Skipped …` line names before it
// truncates. Measured over six real Vite-shaped block projects the skipped set
// was 3–4 entries (`node_modules/`, `dist/`, usually `.git/` or `.venv/`, plus
// 0–1 pattern-matched), so this is a monorepo tail-guard and not the normal
// path: on a real project nothing is ever elided. It is deliberately generous
// for that reason — a cap that bites routinely would hide the one entry the
// author needed, which is the failure this whole line exists to fix.
const skippedListCap = 12

// renderSkippedLine renders pkgzip's skip decisions as the one line printed
// under `Packaged …`, or "" when nothing was skipped.
//
// 🔴 THIS IS THE ONE PLACE THE SKIP LIST IS RENDERED. pkgzip returns data and no
// String() — a second renderer is how the count and the list start disagreeing.
//
// 🔴 THE COUNT IS OF DECISION POINTS, NOT OF FILES, AND THE WORDING IS PICKED TO
// SAY SO. An excluded directory is ONE path: Build returns filepath.SkipDir, so
// what is under it is never enumerated and any file count would be invented.
// "Skipped 4 path(s)" is true of that; "skipped 4 files" would not be.
//
// The count stays accurate when the LIST is truncated — the prefix counts every
// decision and the tail says how many are not shown, so the two never disagree:
//
//	Skipped 4 path(s): public/environment.env (*.env), .git/, dist/, node_modules/
//	Skipped 15 path(s): a.env (*.env), … , src/z/ … and 3 more
//
// A directory carries a trailing "/" here and NOT in pkgzip.Skip.Path: the slash
// is a rendering decision (it is what tells an author a whole subtree went),
// and keeping it out of the data means a consumer comparing paths has nothing
// to strip.
func renderSkippedLine(skips []pkgzip.Skip) string {
	if len(skips) == 0 {
		return ""
	}
	shown := skips
	if len(shown) > skippedListCap {
		shown = shown[:skippedListCap]
	}
	names := make([]string, 0, len(shown))
	for _, s := range shown {
		name := s.Path
		if s.Dir {
			name += "/"
		}
		if s.Rule != "" {
			name += " (" + s.Rule + ")"
		}
		names = append(names, name)
	}
	line := fmt.Sprintf("Skipped %d path(s): %s", len(skips), strings.Join(names, ", "))
	if rest := len(skips) - len(shown); rest > 0 {
		line += fmt.Sprintf(" … and %d more", rest)
	}
	return line
}

// credWarnListCap is how many credential-looking lines the warning names before
// it truncates. Deliberately generous for the same reason skippedListCap is: on
// a real project the measured count is 0 (243 of 244 corpus projects) or 2, so
// this is a pathological-input guard and not the normal path.
const credWarnListCap = 12

// renderCredentialWarning renders credscan findings as the warning printed under
// `Packaged …`, or "" when nothing looked like a credential.
//
// 🔴 THIS IS THE ONE PLACE THE FINDINGS ARE RENDERED, AND IT IS NEVER HANDED A
// VALUE TO PRINT. credscan.Finding has no field carrying the matched text (see
// its doc comment), so the leak this warning exists to prevent cannot be
// committed here by a careless format string. What is printed is `path:line`
// plus the KEY name or the format name — enough to locate, nothing to leak,
// because this output lands in CI logs and terminal scrollback.
//
// 🔴 THE HEADING COUNTS FILES, THE LIST COUNTS LINES. They are different numbers
// (one file can contribute several lines), and the wording says which is which
// so a truncated list can never make the count read as wrong.
//
// It warns and returns; nothing here may drop a file or change an exit code.
// See internal/credscan's package comment for why that asymmetry is the design.
func renderCredentialWarning(w io.Writer, rep credscan.Report) string {
	findings := rep.Findings
	if len(findings) == 0 && !rep.Truncated {
		return ""
	}
	files := map[string]bool{}
	for _, f := range findings {
		files[f.Path] = true
	}

	shown := findings
	if len(shown) > credWarnListCap {
		shown = shown[:credWarnListCap]
	}
	locs := make([]string, 0, len(shown))
	width := 0
	for _, f := range shown {
		loc := fmt.Sprintf("%s:%d", f.Path, f.Line)
		if len(loc) > width {
			width = len(loc)
		}
		locs = append(locs, loc)
	}

	// The column pad is `%-*s`, i.e. BYTES rather than display cells — a path
	// with non-ASCII in it aligns badly. That is the repo-wide rune-vs-cell
	// residual tracked in #397, it is cosmetic here (the `path:line` text is
	// still exact), and it is written down rather than left to be rediscovered.
	var b strings.Builder
	if len(findings) > 0 {
		b.WriteString(ui.For(w).Warn(fmt.Sprintf("%d packaged file(s) look like they hold credentials:", len(files))))
		for i, f := range shown {
			fmt.Fprintf(&b, "\n    %-*s  %s", width, locs[i], f.Label)
		}
		if rest := len(findings) - len(shown); rest > 0 {
			fmt.Fprintf(&b, "\n    … and %d more line(s)", rest)
		}
	}

	// 🔴 A TRUNCATED SCAN IS ANNOUNCED, NEVER SWALLOWED. If the byte budget ran
	// out, the silence about the remaining files is not evidence of anything —
	// which is the one thing an author must not conclude from this feature. When
	// nothing was found it is the ONLY line printed, and it is a warning in its
	// own right for exactly that reason.
	if rep.Truncated {
		stopped := fmt.Sprintf("credential scan stopped after %d of %d packaged file(s) at its %d MiB budget — the rest was NOT checked",
			rep.FilesScanned, rep.FilesTotal, credscan.MaxScanBytes>>20)
		if len(findings) == 0 {
			return ui.For(w).Warn(stopped)
		}
		b.WriteString("\n  " + stopped + ".")
	}

	// 🔴 THE SECOND SENTENCE IS THE HONEST ONE, AND IT WAS ADDED BECAUSE THE
	// FIRST ALONE READS AS ADVICE YOU CAN STILL ACT ON. On a real `app submit`
	// this prints between the confirmation and the upload, so it REPORTS a leak
	// and cannot prevent one; --package-only is the path where an author can
	// still do something. Restructuring the command to gate on it is a much
	// larger change than this warning should carry — confirmSubmit deliberately
	// runs before packaging — so the wording carries the limitation instead.
	b.WriteString("\n  These are uploaded to the platform and read by a reviewer, and cannot be" +
		"\n  recalled. On a real submit this prints as the bundle goes up: it reports," +
		"\n  it does not stop the upload — `civitai app submit --package-only` is the" +
		"\n  path that lets you look first. The matched values are not printed here.")
	return b.String()
}

// wrapCommaList renders names as a comma-separated list broken every perLine
// entries, indented to sit under a help-text heading. The 18 excluded directory
// names ran to ~130 characters on one line, which wraps badly in an 80-column
// terminal — and this list is the part of the help an author actually scans.
//
// Whitespace-only formatting: TestSubmitHelpIsTheReviewedCopy compares the help
// NORMALISED, so re-wrapping is free and rewording is not.
func wrapCommaList(names []string, perLine int) string {
	if perLine < 1 {
		// A zero would panic on i%perLine, and the caller wanting "no wrapping"
		// is the only sane reading of a non-positive value.
		perLine = len(names) + 1
	}
	var b strings.Builder
	for i, n := range names {
		if i > 0 {
			if i%perLine == 0 {
				b.WriteString(",\n  ")
			} else {
				b.WriteString(", ")
			}
		}
		b.WriteString(n)
	}
	return b.String()
}

func newAppSubmitCmd() *cobra.Command {
	var outFlag string
	var packageOnly bool
	var skipValidate bool
	var assumeYes bool
	var allowDowngrade bool
	var allowDirty bool
	var allowOversize bool
	var allowIncompleteListing bool
	var allowOutdatedSDK bool
	var allowUnmergedPlatformUpdate bool
	var changelogText, changelogFile string
	var bc submitBuildCheckOpts

	cmd := &cobra.Command{
		Use:   "submit [dir]",
		Short: "Package and submit an App for review",
		Long: `Package the canonical App source tree and submit it for moderator
review.

The package is the SOURCE tree (manifest + src + build config) — NOT a
prebuilt dist. The platform rebuilds from source.

Excluded DIRECTORIES, by name, at any depth:
  ` + wrapCommaList(pkgzip.ExcludedNames(), 6) + `
...and by pattern: ` + pkgzip.DirectoryPatternSummary() + `

Excluded DIRECTORIES, by name, at the PROJECT ROOT only:
  ` + wrapCommaList(pkgzip.RootExcludedNames(), 6) + `
...a directory of that name deeper in the tree (src/x/scratch/) IS packaged.

Excluded FILES, by base name:
  ` + wrapCommaList(pkgzip.ExcludedFilePatterns(), 6) + `
...but these three are KEPT and uploaded, AT THE PROJECT ROOT ONLY:
  ` + strings.Join(pkgzip.KeptEnvFileNames(), ", ") + `
Nothing reads their contents, so put no token in any of them. The allow-list
does not travel: app/.env.production and .env-backup/.env.production are
dropped, and the Skipped line names each one with the rule that matched.
A kept name does not rescue its directory either: under node_modules/ or
.env.d/ the whole directory goes, and the Skipped line names the DIRECTORY,
not the file inside it.

The two lists are separate rules, so the shape matters: a regular file named
build or dist IS packaged, and .git / .hg / .svn go either way (in a linked
worktree or a submodule, .git is a file).

Submission path:
  By default this uploads the bundle directly using your stored token to the
  token-authenticated submit route (POST /api/v1/blocks/submit-version). OAuth
  device-login tokens (` + "`civitai login`" + `) and personal API keys both work;
  OAuth tokens refresh automatically. Set CIVITAI_SUBMIT_PATH to override the
  route. With no token configured (and no --package-only), it writes the
  canonical .zip and prints the manual next steps.

  --package-only always just writes the .zip and stops.

Submitting creates a real "pending moderator review" request (undone only with
` + "`civitai app withdraw`" + `), so it is NOT fired blindly: before uploading you are
shown the app@version and asked to confirm. Pass --yes/-y to skip the prompt
(for scripts/CI). In a non-interactive shell (no TTY) submit REFUSES unless
--yes is given, rather than hang or submit silently. --package-only is the safe
preview — it never submits.

Version guard:
  A submit that would really upload first checks the app's own submissions and
  REFUSES when the manifest version is not strictly above the highest APPROVED
  version — submitting an older (or the same) version replaces the newer live
  deployment on approval, which is what a repo that is behind what was last
  released produces naturally. Pass --allow-downgrade for a deliberate rollback.

Version-in-review guard:
  When your own version of the app is still waiting for review, a submit that
  would really upload REPLACES it (the store listing and media are kept). The
  submit names the version it replaces and, on a terminal without --yes, asks
  first; a manifest declaring the SAME version as the one in review is refused
  with the exact version to set.

Dirty-tree guard:
  When the packaged directory is inside a git work tree, a submit that would
  really upload REFUSES while files that go into the bundle are uncommitted —
  the bundle is built from what is on disk, so approving one deploys code that
  exists in no commit. Pass --allow-dirty to submit the tree as it is. This
  degrades: a directory with no git repo (every scaffolded app starts that way)
  submits exactly as before, and a clean tree whose HEAD is on no remote warns
  rather than refusing.

Build provenance:
  A submit that really uploads also STAMPS the commit it was built from — the
  40-character sha of HEAD, plus whether the work tree was dirty — so
  ` + "`civitai app status`" + ` can later say which source a live version came from.
  It is a CLAIM, not a proof: the server records what this CLI reports and
  cannot verify the bundle was built from that commit. It degrades the same way
  the guard does — no repo, no git, or a repo with no commits sends nothing at
  all rather than a guess — and --allow-dirty still stamps, marking the
  submission dirty, because that is the case worth being able to look up.

Outdated-SDK guard:
  A submit that would really upload also reads the platform's published SDK
  minimum and REFUSES while the lockfile installs @civitai/sdk or
  @civitai/blocks-react below it, naming the upgrade command. The version
  judged is the INSTALLED one from the lockfile, not package.json's range; an
  app that depends on neither is not checked. Pass --allow-outdated-sdk to
  submit anyway: the override and the versions are recorded with the
  submission and shown to the moderator who reviews it. A server that
  publishes no minimum gets a one-line note and no refusal.
  An app whose manifest declares storage is refused while its lockfile
  installs @civitai/sdk below 0.33.0, and --allow-outdated-sdk does NOT apply:
  the server refuses it at submit and at approve whatever the flag says. An
  installed version that cannot be read is not refused.

Listing-completeness gate:
  A submit that would really upload also checks the app's STORE LISTING and
  REFUSES while it is missing something you can fix now: a missing icon or
  cover, and — on an off-site listing, whose copy you own — an empty tagline or
  description. Each refusal names the command that fixes it. --yes does NOT
  waive this; --allow-incomplete-listing does, for submitting on purpose before
  the listing is finished.

  It is deliberately narrower than ` + "`civitai app doctor`" + `. No screenshots, an
  empty category, a still-scanning asset and a BLOCKED asset are reported and
  NOT refused — a blocked screenshot's remedy ends at a moderator approval, and
  a category on an on-site app is a moderator's to set, so refusing either would
  block your submit on somebody else's queue. An on-site app's tagline and
  description come from block.manifest.json and are re-read when a version is
  approved, so a tagline already in your manifest is reported as fixed rather
  than refused.

  Your FIRST submit is what creates the store listing, so there is nothing to
  check yet and nothing is refused; the gate applies from the second one on.

Source repository:
  When block.manifest.json has no "repository" key, submit prints an advisory:
  a public source link helps reviewers check the code. When the git remote
  origin is an https or ssh remote on github.com, gitlab.com or codeberg.org,
  the advisory names it as https://<host>/<owner>/<repo>. This CLI does not
  check that the repository is public. An interactive submit that would upload
  also asks "Add repository <url> to block.manifest.json? [y/N]" (default No);
  it never asks under --yes, in CI or GitHub Actions, or without a TTY. On yes
  it adds the key and STOPS without uploading: the manifest is then
  uncommitted, so commit it and re-run submit.

GitHub Actions:
  When CIVITAI_GITHUB_OIDC_TOKEN is set (the civitai/app-submit-action Action
  sets it on a tag push), the token is sent with the submit. The server checks
  it with GitHub and records the workflow run's repository, tag and commit
  with the submission; a token that fails that check refuses the submit, and
  the error says why. It is read from the environment only (there is no flag,
  so it never appears on the command line) and is never printed.

Platform updates from Civitai staff:
  Civitai staff can push an update to your app (a platform update: an SDK
  bump, say) as one commit in the app's source repository. A submit that would
  really upload first asks the server for open ones (pending, or not yet
  merged after a conflict) and merges each into
  this checkout with ` + "`git merge --no-ff <commit>`" + ` — the commit Civitai
  recorded, never whatever its branch now points at. Each is printed with who
  made it and why (the server names a verified staff update "CivitaiOfficial
  (App Assistant)"); one the server does not confirm says it could not be
  verified, and an update that changes the manifest or a storage
  hook says it changes what the app is allowed to do. The bundle then includes
  it, and the merge is yours to push.
  Submit REFUSES while one is unmerged — it conflicts (the merge is aborted
  and the hand-merge command is printed), the app directory has uncommitted
  changes, the directory is not a git checkout, or the checkout shares no
  history with the source repository (a build-repository checkout: the
  cherry-pick that applies it is printed) — because a bundle built without it
  would drop it. From a detached HEAD the update is merged into the bundle,
  but the merge commit is on no branch, so push or branch it afterwards.
  The SERVER checks the bundle too, and refuses one missing a staff update
  that no approved version has shipped (the CLI lists what it names).
  Pass --allow-unmerged-platform-update to submit without it: the override is
  sent with the submission and recorded for the moderator who reviews it.
  A server without platform updates prints nothing.

Build check:
  Before anything is uploaded, submit runs the same BUILD CHECK as
  ` + "`civitai app validate`" + `: the platform build's own install for the package
  manager buildCommand selects, in a temp copy of the bundle (npm: npm ci
  --dry-run --ignore-scripts; pnpm: pnpm install --frozen-lockfile
  --lockfile-only --ignore-scripts; yarn: the build's frozen/immutable
  install). When it fails, submit REFUSES and quotes the tool's error — for an
  out-of-sync lockfile, run the install and commit the lockfile it writes.
  --build also runs the full install and buildCommand first. With node or the
  package manager missing, the registry unreachable, or a timeout, it warns and
  continues. --skip-build-check submits without it; the server still builds
  the app and reports a failure. It runs again after a platform update is
  merged. Not run under --package-only.

What's new:
  --changelog "<text>" sends optional notes on what changed in this version
  with the submit; --changelog-file <path> reads them from a file instead,
  for multi-line notes. Pass at most one. Surrounding whitespace is trimmed,
  and notes that end up empty are not sent. The limit is ` + strconv.Itoa(appapi.MaxChangelogLength) + ` characters
  (counted as the server counts them: a character outside the Basic
  Multilingual Plane, such as most emoji, counts as two); longer notes are
  refused before anything is packaged. The notes are stored with the
  submission; --package-only and a run with no token send nothing.

Storage migration notes:
  An app that declares App Storage collections is checked by the SERVER
  against the previous approved version. An accepted submit prints the
  server's migration notes under the success line — for example a
  storage.collections.<name>.migrations op that covers nothing and so will
  never run. They never block the submit. (A breaking change no migration
  covers refuses the submit, and the server's error lists each one.)

Defaults to the current directory.`,
		Example: `  civitai app submit                    # validate + package + confirm + submit
  civitai app submit --yes              # skip the confirmation prompt (scripts/CI)
  civitai app submit --package-only     # just write the .zip (safe preview, never submits)
  civitai app submit --allow-downgrade  # deliberate rollback below the approved version
  civitai app submit --allow-dirty      # submit uncommitted working-tree changes on purpose
  civitai app submit --allow-oversize   # submit past the vendored body-size ceiling
  civitai app submit --allow-incomplete-listing  # submit before the store listing is finished
  civitai app submit --allow-outdated-sdk        # submit on an SDK below the platform minimum
  civitai app submit --allow-unmerged-platform-update  # submit without a pending staff update
  civitai app submit --changelog "Adds dark mode"   # say what's new in this version
  civitai app submit --changelog-file NOTES.md      # multi-line notes from a file
  civitai app submit --build            # run the platform's full install + build locally first
  civitai app submit --skip-build-check # submit without the local build check (the server still builds it)
  civitai app submit -o my-block.zip ./my-block`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			out := cmd.OutOrStdout()

			// 0'. The "what's new" notes: read and bounded before anything
			// else, so a bad flag value refuses before any work is done.
			changelog, err := resolveSubmitChangelog(changelogText, changelogFile)
			if err != nil {
				return err
			}

			// 0. Classify the path the USER named. Same gate `app validate`
			// uses — one rule, one place (resolveProjectDir, project_dir.go):
			// a nonexistent path or a file exits 2, a real directory with no
			// manifest keeps its validation verdict and exit 1.
			//
			// It runs UNCONDITIONALLY, ahead of --skip-validate, because it is
			// not a validation check: `--skip-validate` waives our opinion of
			// the manifest, not the question of whether the directory the user
			// typed exists at all.
			if err := resolveProjectDir(dir); err != nil {
				return err
			}

			// 1. Validate first — never submit a known-bad manifest.
			if !skipValidate {
				res, err := validate.Dir(dir)
				if err != nil {
					return err
				}
				if !res.OK() {
					errw := cmd.ErrOrStderr()
					fmt.Fprintln(errw, ui.For(errw).ErrorMsg(fmt.Sprintf("validation failed (%d error(s)) — fix before submitting, or pass --skip-validate:", len(res.Errors))))
					for _, e := range res.Errors {
						// printFinding, not a raw Fprintf: `printWarnings` below
						// wraps, so a bare one here printed a 400-char unwrapped
						// error and a wrapped warning in the SAME run — two
						// layouts on the highest-traffic path. It was the fourth
						// print site and the one that made "one place fixes
						// every long message" false.
						printFinding(errw, e.Message)
					}
					// Warnings are useful context on a failure too, and this is
					// the last moment before the app would have gone to review.
					printWarnings(errw, res)
					return fmt.Errorf("validation failed")
				}
				// Non-fatal advisories still have to be SEEN. `submit` is the
				// highest-traffic path and the last point before an app reaches
				// review, so printing them only in `app validate` means the
				// ready-ack advisory — which predicts a blank failure card in the
				// real host — reaches nobody who does not run validate by hand.
				// They do NOT block the submit; that stays the --strict contract.
				printWarnings(cmd.ErrOrStderr(), res)
			}

			m, err := manifest.Load(dir)
			if err != nil {
				return err
			}

			// 1b. BUILD CHECK (internal/buildcheck): the platform build's own
			// install, run against a temp copy of the bundle, so a lockfile that
			// does not match package.json is refused HERE rather than failing
			// the server build after a submit. Local only (it never calls the
			// Civitai API), so it sits before the confirmation prompt with the
			// other local gates. Not on --package-only, which never submits and
			// is how an author inspects a bundle.
			if !packageOnly {
				if err := submitBuildCheck(cmd, dir, m, bc); err != nil {
					return err
				}
			}

			// No `repository` in the manifest: say so on every path that got
			// past validation, stderr, never blocking (app_submit_repository.go). The interactive offer
			// to add it comes later, on the upload path only.
			repoNudge := checkManifestRepository(gitOutput, dir)
			printRepositoryAdvisory(cmd.ErrOrStderr(), repoNudge, "it does not block this submit")

			cfg, err := config.Load()
			if err != nil {
				return err
			}

			// The submit route defaults to the v1 token route; env overrides it.
			submitPath := os.Getenv("CIVITAI_SUBMIT_PATH")

			// 2. Confirmation gate BEFORE packaging. A programmatic submit fires a
			// REAL moderator-review request immediately, so gate it first: a
			// non-TTY shell without --yes must REFUSE before doing any packaging
			// work (no wasted "Packaged …" line that momentarily reads as if it's
			// proceeding). --yes proceeds silently; an interactive TTY prompts
			// here, then packages + submits below. The --package-only / no-token
			// fallback path never submits, so it skips the gate and just packages.
			canUpload := !packageOnly && cfg.Token() != ""
			// The provenance this run will claim. It stays ZERO on every path
			// that does not upload (--package-only, the no-token fallback):
			// those paths run no git at all, and the size line below then
			// reports the body they would send, which carries none.
			var prov appapi.Provenance
			var client *appapi.Client
			if canUpload {
				client = newAppAPIClient(cfg, submitPath)
				// The body ceiling is a vendored framework default, not a probe of the
				// server; this is the way out when it goes stale. See the field's doc
				// comment and claudedocs/decisions/31.
				client.AllowOversizeBody = allowOversize

				// 2a. DIRTY-WORK-TREE GUARD (issue #411), BEFORE the
				// confirmation prompt.
				//
				// 🔴 EARLIER THAN THE VERSION GUARD, AND THE DIFFERENCE IS THE
				// NETWORK. checkVersionNotRegression sits after confirmSubmit
				// because moving it earlier would give a bare non-TTY `civitai
				// app submit` — the accidental-footgun invocation, which refuses
				// for lack of --yes — an API read it does not have today, and
				// TestAppSubmit_NonTTYRefusesWithoutYes_NoNetworkCall pins that.
				// This guard reads the local filesystem through `git`, and
				// makes NO call to the Civitai API, so running it first adds no
				// API read: that test's invocation (a directory that is not a git
				// repo) still touches no network, and it keeps the CLI from
				// asking "Submit for review? [y/N]" about a submit it has already
				// decided to refuse. Pinned by TestDirtyGuardRefusesBeforePrompting.
				//
				// 🔴 ONE EXCEPTION, AND IT IS TO THE USER'S GIT REMOTES, NOT TO
				// CIVITAI. A clean tree whose HEAD is in no remote-tracking ref
				// (outside GitHub Actions, or there with GITHUB_SHA != HEAD) runs
				// `git ls-remote` against each configured remote before deciding
				// whether to warn — see headIsARemoteTip. It is bounded (under
				// 2×gitNetworkTimeout in total) and non-interactive, and every
				// failure just keeps the warning. So a bare non-TTY submit on an
				// unpushed commit can now contact the user's git remotes before
				// it refuses for lack of --yes.
				//
				// It runs only on the canUpload path, for the same reason the
				// version guard does: --package-only and the no-token fallback
				// never reach the server, so nothing there can publish an
				// untraceable bundle.
				// It also returns the PROVENANCE this submit will claim
				// (#411's stamp half): the commit the bundle was built from
				// and whether the tree was dirty. Every branch that cannot
				// establish those returns them absent — see the matrix on
				// checkWorkTreeClean — and absent is what reaches the wire as
				// "no key at all", never as a default.
				prov, err = checkWorkTreeClean(gitOutput, cmd.ErrOrStderr(), dir, m.BlockID, m.Version, allowDirty)
				if err != nil {
					return err
				}
				prov.Changelog = changelog
				// 2a'. GITHUB ACTIONS OIDC TOKEN, when the environment carries one
				// (the civitai/app-submit-action Action sets it on a tag push). The
				// server verifies it and records the run's repository, tag and
				// commit; see githubOIDCTokenFromEnv. Only on the upload path: the
				// paths that send nothing carry nothing.
				if tok := githubOIDCTokenFromEnv(); tok != "" {
					prov.GitHubOIDCToken = tok
					fmt.Fprintf(cmd.ErrOrStderr(), "Sending the GitHub Actions OIDC token from %s with this submit.\n", GitHubOIDCTokenEnv)
				}

				// 2a''. REPOSITORY OFFER, attended submits only, after the
				// dirty-tree guard (a tree it refuses is never asked) and before
				// the confirmation. "Yes" edits the manifest and STOPS this run:
				// the edit is uncommitted, and the bundle must match the commit
				// the provenance above claims. See app_submit_repository.go.
				if repoNudge.missing && repoNudge.suggested != "" && !assumeYes && !submitIsUnattended() {
					if err := offerRepository(cmd, dir, repoNudge.suggested); err != nil {
						return err
					}
				}

				if err := confirmSubmit(cmd, m, cfg.BaseURL(), assumeYes); err != nil {
					return err
				}

				// 2b. MONOTONIC-VERSION GUARD (issue #412), between the
				// confirmation and the packaging.
				//
				// 🔴 THE ORDER IS DELIBERATE: the free LOCAL gate runs before
				// the one that costs a network read. Putting the guard first
				// would avoid prompting for a submit we are about to refuse —
				// but it would also make a bare `civitai app submit` in a
				// non-TTY shell (the accidental-footgun case, which refuses for
				// lack of --yes) reach the API first, and
				// TestAppSubmit_NonTTYRefusesWithoutYes_NoNetworkCall pins that
				// invocation as touching nothing. The cost of this order is
				// one confusing sequence on an interactive TTY — prompt, "y",
				// then the refusal — which is strictly better than a
				// confirmation gate that quietly acquired a network dependency.
				//
				// It runs only on the canUpload path: --package-only and the
				// no-token fallback never reach the server, so nothing there can
				// regress a live deployment. See app_submit_version_guard.go for
				// every branch of the guard itself.
				ctx := cmd.Context()
				if ctx == nil {
					ctx = context.Background()
				}
				// One read of the caller's submissions serves both guards below.
				listSubmissions := onceLister(client.ListSubmissions)
				if err := checkVersionNotRegression(ctx, listSubmissions, cmd.ErrOrStderr(), m.BlockID, m.Version, allowDowngrade); err != nil {
					return err
				}

				// 2b'. VERSION-IN-REVIEW GUARD, after the version guard and on the
				// same network read's terms (after confirmSubmit). The server
				// replaces the author's own version in review with this submit;
				// a same version is refused here with the bump to make, and a
				// different one is announced (and confirmed on a TTY without
				// --yes). See app_submit_pending_guard.go.
				if err := checkPendingReplace(ctx, listSubmissions, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr(),
					m.BlockID, m.Version, assumeYes); err != nil {
					return err
				}

				// 2c. LISTING-COMPLETENESS GATE (civitai/cli#762), after the version
				// guard and before any packaging.
				//
				// 🔴 AFTER confirmSubmit, FOR THE SAME REASON THE VERSION GUARD
				// IS: it reads the API, and
				// TestAppSubmit_NonTTYRefusesWithoutYes_NoNetworkCall pins a bare
				// non-TTY `civitai app submit` as touching no network. Moving it
				// above the prompt would acquire a network dependency for the
				// accidental-footgun invocation.
				//
				// 🔴 AFTER THE VERSION GUARD, NOT BEFORE. Both are one network
				// read, so the order is about which answer is worth having first:
				// a version regression means this bundle must not be submitted AT
				// ALL under this version, which is true whatever the listing
				// looks like. Reporting incomplete listing work first would send
				// the author off to spend an afternoon on artwork for a submit
				// that is going to be refused anyway.
				//
				// It runs only on the canUpload path, like both guards above:
				// --package-only and the no-token fallback never reach the
				// server, so neither can carry an incomplete listing forward.
				//
				// 🔴 THE WARNINGS GO TO STDERR, THE REFUSAL IS THE RETURN. Same
				// split as the version guard — stdout stays the submit's own
				// report.
				if err := checkListingComplete(ctx, client.ListMyListings, cmd.ErrOrStderr(),
					m.BlockID, m.Tagline, cfg.BaseURL(), allowIncompleteListing); err != nil {
					return err
				}

				// 2d. OUTDATED-SDK GUARD, after the listing gate and before any
				// packaging. It reads the server's published minimum, so it sits
				// after confirmSubmit for the reason the two guards above do
				// (TestAppSubmit_NonTTYRefusesWithoutYes_NoNetworkCall), and it
				// only runs on the upload path, like them. Under
				// --allow-outdated-sdk it returns what it overrode, and that rides
				// the submit (Provenance.OutdatedSDK) to the moderator. See
				// app_submit_sdk_floor_guard.go.
				outdated, err := checkSDKFloor(ctx, client.GetSDKFloor, cmd.ErrOrStderr(), dir, m.BuildCommand, allowOutdatedSDK)
				if err != nil {
					return err
				}
				prov.OutdatedSDK = outdated

				// 2e. STAFF PLATFORM UPDATES, last of the network gates and
				// before any packaging (app_platform_updates.go). A pending
				// update is merged into the checkout so the bundle carries it;
				// one that cannot be merged refuses the submit, because a bundle
				// built without it would silently drop it. After the network
				// gates for their reason (no network before confirmSubmit), and
				// after them in order because a refusal there means no submit
				// at all, so merging first would only leave a merge to explain.
				merged, err := submitPlatformUpdates(ctx, client, client.GetForgejoCloneInfo, cmd.ErrOrStderr(),
					dir, m.BlockID, allowUnmergedPlatformUpdate)
				if err != nil {
					return err
				}
				// The override rides the submit: the server checks the bundle for
				// every staff update not yet shipped and refuses without it, and
				// records it for the moderator when it is sent. Sent only when the
				// flag is passed.
				prov.AllowUnmergedPlatformUpdate = allowUnmergedPlatformUpdate
				if merged > 0 {
					// 🔴 THE TREE MOVED, SO EVERYTHING READ FROM IT IS STALE: the
					// manifest (an update may change it), the validation verdict,
					// the lockfile and the commit the provenance names. Re-read
					// each, and re-run the guards whose input could have changed.
					if m, prov, err = afterPlatformUpdateMerge(ctx, cmd, client, dir, m, prov, skipValidate, allowDirty, allowDowngrade, allowOutdatedSDK, bc); err != nil {
						return err
					}
				}

				// 2f. STORAGE SDK FLOOR, hard: a storage app on @civitai/sdk below
				// 0.33 is refused whatever --allow-outdated-sdk says, because the
				// server refuses it at submit and at approve with no override.
				//
				// 🔴 ONCE, AFTER 2e, ON THE TREE THAT IS PACKAGED — merged or not.
				// Judged before 2e it refused the app whose pending staff update
				// IS the upgrade (0.32 → 0.33), so the fix was never merged; judged
				// only inside afterPlatformUpdateMerge it missed the no-merge case.
				// See app_submit_sdk_floor_guard.go.
				if err := checkStorageSDKFloor(dir, m.BuildCommand); err != nil {
					return err
				}
			}

			// 3. Package the canonical source tree.
			pkg, err := pkgzip.Build(dir)
			if err != nil {
				return err
			}
			// 🔴 THE THIRD NUMBER IS THE ONE A SIZE LIMIT APPLIES TO (#423).
			// The zip is base64-encoded into a JSON document before it is sent,
			// so the server never sees the compressed size — it sees ~4/3 of
			// it. The author who hit #423 read `8201270 bytes compressed` off
			// this line and had no way to reach the ~10.9 MB that was really
			// refused; no local measurement corresponded to the rejected
			// quantity at all. It is printed on every path including
			// --package-only, because --package-only is how you inspect a
			// bundle you cannot submit.
			fmt.Fprintf(out, "Packaged %d file(s) (%d bytes compressed, %d decompressed; %d bytes as the base64 JSON submit body)\n",
				len(pkg.Files), len(pkg.Zip), pkg.DecompressedBy, appapi.SubmitBodySize(len(pkg.Zip), prov))
			// 🔴 WHAT WAS LEFT OUT, ON EVERY PATH INCLUDING --package-only (#435).
			// Printed here, above the canUpload branch, for the same reason the
			// size line is: --package-only is how an author inspects a bundle,
			// and a drop they cannot see is a drop they meet at runtime in the
			// deployed app. Empty prints nothing — see renderSkippedLine.
			if line := renderSkippedLine(pkg.Skipped); line != "" {
				fmt.Fprintln(out, line)
			}
			// 🔴 WHAT DID SHIP AND PROBABLY SHOULD NOT HAVE (#464) — the opposite
			// residual to the line above, and invisible to it: nothing was
			// skipped, so #435's drop-messaging is silent in exactly the
			// credential case. Scoped to pkg.Files, so it can never name a file
			// the packager dropped, and printed on every path including
			// --package-only, because --package-only is how an author inspects a
			// bundle before it goes anywhere.
			//
			// 🔴 IT WARNS AND DOES NOTHING ELSE. No drop, no refusal, no exit-code
			// change: a false positive that removed app source would cost far more
			// than this line is worth, and `--yes`/CI paths must not begin failing.
			// The detector's measured false-positive rate is 1 project in 244; its
			// TRUE-positive rate is unmeasured and unmeasurable from that corpus,
			// which holds no real credential. See internal/credscan.
			if warn := renderCredentialWarning(out, credscan.Scan(dir, pkg.Files)); warn != "" {
				fmt.Fprintln(out, warn)
			}

			// 3a. Programmatic submit if we have a token (OAuth or personal key).
			// The gate above already confirmed (or --yes bypassed) it.
			if canUpload {
				// 2f. THE SERVER'S OWN PLATFORM-UPDATE CHECK. When it refuses the
				// bundle for an update the listing above did not offer (one
				// already reported merged elsewhere, or submitted on the owner's
				// behalf, but shipped in no approved version) and names its
				// commits, apply them the same way and submit ONCE more. Not under
				// the override, which asks for the bundle as it is.
				retry := func(missing *appapi.PlatformUpdateMissingError) (bool, error) {
					ups := platformUpdatesFromRefusal(missing)
					if allowUnmergedPlatformUpdate || len(ups) == 0 {
						return false, nil
					}
					ctx := cmd.Context()
					if ctx == nil {
						ctx = context.Background()
					}
					source := func(ctx context.Context) (string, error) {
						info, err := client.GetForgejoCloneInfo(ctx, m.BlockID)
						if err != nil {
							return "", err
						}
						return info.SourceHTTPURL, nil
					}
					merged, err := mergePlatformUpdatesWith(ctx, client, cmd.ErrOrStderr(), dir, m.BlockID, source, ups, puOpts{noReport: true})
					if err != nil {
						return true, fmt.Errorf("%w\nsubmit refused by the server: the bundle is missing a staff platform update, and it could not be applied (above); "+
							"fix it and submit again, or pass %s to submit without it", err, allowUnmergedPlatformUpdateFlag)
					}
					if merged == 0 {
						// The tree already holds them by this CLI's reading but not
						// by the server's: explain the refusal as it is.
						return false, nil
					}
					m2, prov2, err := afterPlatformUpdateMerge(ctx, cmd, client, dir, m, prov, skipValidate, allowDirty, allowDowngrade, allowOutdatedSDK, bc)
					if err != nil {
						return true, err
					}
					pkg2, err := pkgzip.Build(dir)
					if err != nil {
						return true, err
					}
					fmt.Fprintf(out, "Packaged %d file(s) (%d bytes compressed, %d decompressed; %d bytes as the base64 JSON submit body)\n",
						len(pkg2.Files), len(pkg2.Zip), pkg2.DecompressedBy, appapi.SubmitBodySize(len(pkg2.Zip), prov2))
					return true, doUploadWith(cmd, client, pkg2.Zip, m2, cfg.BaseURL(), prov2, nil)
				}
				return doUploadWith(cmd, client, pkg.Zip, m, cfg.BaseURL(), prov, retry)
			}

			// 3b. Fallback: write the canonical .zip + print next steps.
			zipPath := outFlag
			if zipPath == "" {
				zipPath = fmt.Sprintf("%s-%s.zip", m.BlockID, m.Version)
			}
			if err := os.WriteFile(zipPath, pkg.Zip, 0o644); err != nil {
				return err
			}
			abs, _ := filepath.Abs(zipPath)
			fmt.Fprintln(out, ui.Success(fmt.Sprintf("Wrote canonical bundle: %s", abs)))

			if packageOnly {
				return nil
			}

			printManualNextSteps(cmd, cfg, m, abs)
			return nil
		},
	}
	cmd.Flags().StringVarP(&outFlag, "out", "o", "", "output .zip path (default: <blockId>-<version>.zip)")
	cmd.Flags().BoolVar(&packageOnly, "package-only", false, "only write the .zip; do not attempt submission")
	cmd.Flags().BoolVar(&skipValidate, "skip-validate", false, "skip manifest validation before packaging")
	cmd.Flags().BoolVarP(&assumeYes, "yes", "y", false, "skip the confirmation prompt and submit (for scripts/CI)")
	cmd.Flags().BoolVar(&allowDowngrade, "allow-downgrade", false, "submit even when the version is not above the highest approved one (deliberate rollback)")
	cmd.Flags().BoolVar(&allowDirty, "allow-dirty", false, "submit even when the packaged directory has uncommitted git changes")
	cmd.Flags().BoolVar(&allowOversize, "allow-oversize", false, "submit even when the body exceeds the size the server is expected to accept")
	// 🔴 NOT COVERED BY --yes, AND THE USAGE STRING SAYS SO. --yes is the flag a
	// script or an agent already passes, so an author reading only the flag list
	// has to be told here that it is not the waiver — otherwise the first attempt
	// to get past this gate is a retry that cannot work.
	cmd.Flags().BoolVar(&allowIncompleteListing, "allow-incomplete-listing", false,
		"submit even when the app's store listing is missing media or copy (--yes does NOT waive that gate)")
	cmd.Flags().BoolVar(&allowOutdatedSDK, "allow-outdated-sdk", false,
		"submit even when the lockfile installs @civitai/sdk or @civitai/blocks-react below the platform minimum (the override is shown to the moderator); does not apply to apps that declare storage, which need @civitai/sdk "+StorageSDKMinimum+" or later")
	cmd.Flags().BoolVar(&allowUnmergedPlatformUpdate, "allow-unmerged-platform-update", false,
		"submit without merging pending platform updates from Civitai staff (the bundle will not contain them; the override is recorded for the moderator)")
	cmd.Flags().StringVar(&changelogText, "changelog", "", "what's new in this version, sent with the submit (at most "+strconv.Itoa(appapi.MaxChangelogLength)+" characters)")
	cmd.Flags().StringVar(&changelogFile, "changelog-file", "", "read the what's-new notes from a file (for multi-line notes)")
	cmd.MarkFlagsMutuallyExclusive("changelog", "changelog-file")
	cmd.Flags().BoolVar(&bc.full, "build", false, "run the platform's full install and buildCommand locally (in a temp copy of the bundle) before submitting")
	cmd.Flags().BoolVar(&bc.skip, "skip-build-check", false, "submit without the local build check (the server still verifies the build)")
	cmd.MarkFlagsMutuallyExclusive("build", "skip-build-check")
	return cmd
}

// afterPlatformUpdateMerge re-reads what a platform-update merge can have
// changed, for `app submit`: validation, the manifest, the version guard when
// the version moved, the SDK floor, and the provenance (HEAD is now the merge).
// The slug may not change: everything above was asked about the old one.
func afterPlatformUpdateMerge(ctx context.Context, cmd *cobra.Command, client *appapi.Client, dir string, m *manifest.Manifest, prov appapi.Provenance,
	skipValidate, allowDirty, allowDowngrade, allowOutdatedSDK bool, bc submitBuildCheckOpts) (*manifest.Manifest, appapi.Provenance, error) {
	errw := cmd.ErrOrStderr()
	if !skipValidate {
		res, err := validate.Dir(dir)
		if err != nil {
			return nil, prov, err
		}
		if !res.OK() {
			fmt.Fprintln(errw, ui.For(errw).ErrorMsg(fmt.Sprintf("validation failed after merging the platform update(s) (%d error(s)):", len(res.Errors))))
			for _, e := range res.Errors {
				printFinding(errw, e.Message)
			}
			return nil, prov, fmt.Errorf("validation failed after merging the platform update(s) — fix it, commit, and submit again")
		}
	}
	m2, err := manifest.Load(dir)
	if err != nil {
		return nil, prov, err
	}
	if !appapi.SameSlug(m2.BlockID, m.BlockID) {
		return nil, prov, fmt.Errorf("the platform update changed blockId from %q to %q; refusing to submit — check the merge", m.BlockID, m2.BlockID)
	}
	// A platform update is typically an SDK bump: it rewrites package.json AND
	// the lockfile, so the build check's earlier verdict is about a tree that
	// is gone. Run it again on the merged one.
	// --skip-build-check already said so once, before the merge.
	if !bc.skip {
		if err := submitBuildCheck(cmd, dir, m2, bc); err != nil {
			return nil, prov, err
		}
	}
	if m2.Version != m.Version {
		if err := checkVersionNotRegression(ctx, client.ListSubmissions, errw, m2.BlockID, m2.Version, allowDowngrade); err != nil {
			return nil, prov, err
		}
		// The new version was announced or confirmed above; only a merge that
		// moved it onto the version in review is refused here.
		if err := checkPendingReplace(ctx, client.ListSubmissions, nil, io.Discard, errw, m2.BlockID, m2.Version, true); err != nil {
			return nil, prov, err
		}
	}
	outdated, err := checkSDKFloor(ctx, client.GetSDKFloor, errw, dir, m2.BuildCommand, allowOutdatedSDK)
	if err != nil {
		return nil, prov, err
	}
	fresh, err := checkWorkTreeClean(gitOutput, io.Discard, dir, m2.BlockID, m2.Version, allowDirty)
	if err != nil {
		return nil, prov, err
	}
	fresh.GitHubOIDCToken = prov.GitHubOIDCToken
	fresh.OutdatedSDK = outdated
	fresh.AllowUnmergedPlatformUpdate = prov.AllowUnmergedPlatformUpdate
	fresh.Changelog = prov.Changelog
	return m2, fresh, nil
}

// firstReviewChecklistURL is the docs-site checklist of review feedback that
// recurred on agent-built apps (civitai-app-starters#573). It is the ONE spelling:
// the managed AGENTS.md block reaches it through the `firstReviewURL` template
// func, and the confirmation step below prints it.
const firstReviewChecklistURL = "https://developer.civitai.com/apps/guide/first-review.md"

// firstReviewPointer is the one advisory line confirmSubmit prints. It is a
// pointer, never a gate: it changes no exit code and asks nothing.
const firstReviewPointer = "Before you submit: run the first-review checklist — " + firstReviewChecklistURL

// confirmSubmit gates the actual moderator-review submission behind an explicit
// confirmation, so a bare `civitai app submit` never fires an outward-facing,
// hard-to-reverse publish request by accident.
//
//   - --yes/-y  → proceed without prompting (the first-review pointer goes to
//     stderr, so stdout is unchanged).
//   - non-TTY stdin (pipe/CI) without --yes → REFUSE (clear error, non-zero
//     exit) rather than hang waiting on input or submit silently.
//   - interactive TTY → print what will happen, prompt "Submit for review?
//     [y/N]", and proceed only on an explicit yes.
func confirmSubmit(cmd *cobra.Command, m *manifest.Manifest, baseURL string, assumeYes bool) error {
	if assumeYes {
		// --yes is how scripts and agents submit, so the checklist pointer is
		// printed here too — on STDERR, beside this command's other advisories,
		// so stdout stays what a script captured before. It never gates.
		fmt.Fprintln(cmd.ErrOrStderr(), firstReviewPointer)
		return nil
	}
	if !stdinIsTTY() {
		return fmt.Errorf("refusing to submit without --yes in a non-interactive shell (submitting creates a real moderator-review request; pass --yes to confirm, or --package-only to just write the .zip)")
	}

	out := cmd.OutOrStdout()
	base := strings.TrimRight(baseURL, "/")
	fmt.Fprintf(out, "About to submit %s@%s for moderator review at %s.\n", m.BlockID, m.Version, base)
	fmt.Fprintln(out, "This creates a real pending moderator-review request — reversible only via `civitai app withdraw`.")
	fmt.Fprintln(out, "(Use --package-only to just write the .zip without submitting.)")
	fmt.Fprintln(out, firstReviewPointer)
	fmt.Fprint(out, "Submit for review? [y/N]: ")

	r := bufio.NewReader(cmd.InOrStdin())
	line, _ := r.ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	default:
		return fmt.Errorf("submission cancelled")
	}
}

func doUpload(cmd *cobra.Command, client appapi.Submitter, zipBytes []byte, m *manifest.Manifest, baseURL string, prov appapi.Provenance) error {
	return doUploadWith(cmd, client, zipBytes, m, baseURL, prov, nil)
}

// platformUpdateRetry is offered the server's platform_update_missing refusal
// first. handled reports that it dealt with it (err is then the whole result).
type platformUpdateRetry func(missing *appapi.PlatformUpdateMissingError) (handled bool, err error)

func doUploadWith(cmd *cobra.Command, client appapi.Submitter, zipBytes []byte, m *manifest.Manifest, baseURL string, prov appapi.Provenance, retry platformUpdateRetry) error {
	out := cmd.OutOrStdout()
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}

	// Spin (on a TTY) while the bundle uploads — a real network wait. On a non-TTY
	// (pipe/CI/tests) WithSpinner prints one plain "Submitting …" line and runs the
	// upload inline, so scripted/captured output stays deterministic.
	var r *appapi.SubmitResult
	err := ui.WithSpinner(ctx, out, fmt.Sprintf("Submitting %s@%s", m.BlockID, m.Version),
		func(ctx context.Context) error {
			var e error
			r, e = client.SubmitVersion(ctx, zipBytes, m.BlockID, m.Version, prov)
			return e
		})
	if err != nil {
		// A refusal for a missing staff platform update the caller can apply
		// goes to retry before anything is printed about the bundle: nothing is
		// wrong with its size, and the retry submits a new one.
		if retry != nil {
			var missing *appapi.PlatformUpdateMissingError
			if errors.As(err, &missing) {
				if handled, rerr := retry(missing); handled {
					return rerr
				}
			}
		}
		// 🔴 THE SERVER'S MESSAGE IS ALREADY VERBATIM, AND FOR #423 IT NAMES
		// NOTHING. appapi.serverError prints the response body as it arrived, so
		// there is no better message to extract from it: a bundle over the
		// request-body limit produced `400: Invalid JSON` — an error about the
		// PARSE, downstream of the real cause — and re-plumbing that decode
		// cannot recover information the response does not carry.
		//
		// What the CLI does hold, and the response does not, is what it SENT. So
		// add exactly that, labelled as the CLI's own account rather than
		// dressed up as a diagnosis: the size that went on the wire, and the
		// entries it was made of. Reaching those took `--package-only` plus
		// `unzip -l` when #423 was filed.
		//
		// Deliberately not printed for a credential refusal (401/403 — the
		// invite-only Apps beta is the most common submit failure and has
		// nothing to do with the bundle) or a 429, where an entry list is noise
		// on top of an error that already says what to do.
		//
		// 🔴 AND NOT FOR OUR OWN PREFLIGHT REFUSAL, which is the case this block
		// is most tempting for and the one it lies about. The diagnosis opens
		// "What this CLI sent … N bytes on the wire"; on ErrBundleTooLarge the
		// server was never contacted. Measured before this branch existed: the
		// server received 0 bytes while the CLI reported 12,587,785 on the wire,
		// and its next sentence — "it cannot tell whether that is why the submit
		// failed" — was false too, because it had just decided. The entry list
		// is still worth printing (the refusal tells you to look at it), so the
		// refusal gets its own block with honest tense rather than none.
		//
		// 🔴 AND NOT FOR ANY OTHER FAILURE THAT SENT NOTHING — issue #637, the
		// SAME defect down a path this switch could not see. It branched on how
		// the error CLASSIFIED and on nothing else, and two reachable failures
		// classify as ordinary while the server receives zero bytes: an
		// unwritable config after an OAuth refresh (internal/auth returns
		// `persist refreshed tokens` UNTAGGED, and authedDoWith returns on
		// Tokens.Token() before a request exists), and a dial that never
		// connects. Both printed the past tense over nothing.
		// appapi.SubmitVersion now answers the wire question directly —
		// ErrNothingSent is set from httptrace's WroteRequest — so this arm asks
		// it instead of inferring it from a kind.
		//
		// That is also what makes the 401/403/429 arm below honest: it is now
		// reached only when the server really answered, where those numbers mean
		// what the README says. A credential refused LOCALLY (internal/auth tags
		// ErrUnauthorized onto "no refresh token stored") lands on the arm above
		// it now — same silence, but attributed to the fact rather than to
		// vocabulary borrowed from a status code that never existed.
		switch {
		case errors.Is(err, appapi.ErrBundleTooLarge):
			printSubmitSizeRefusal(cmd.ErrOrStderr(), zipBytes, prov)
		case errors.Is(err, appapi.ErrNothingSent):
			// Nothing left the machine, so there is no account to give: the
			// error already names the cause, and a byte count here would be the
			// false claim this case exists to stop.
		case !errors.Is(err, civitai.ErrUnauthorized) && !errors.Is(err, civitai.ErrRateLimited):
			printSubmitSizeDiagnosis(cmd.ErrOrStderr(), zipBytes, prov)
		}
		// The platform refused a bundle the caller could not have known to fix
		// (feedback_hint.go): one line on stderr, after the diagnosis, with
		// the error returned unchanged.
		if submitRefusalIsPlatformFriction(err) {
			printFeedbackHint(cmd.ErrOrStderr(), feedbackHintSubmitRefused)
		}
		// The server's own platform-update check refused the bundle
		// (platform_update_missing): list what it named and the way out.
		var missing *appapi.PlatformUpdateMissingError
		if errors.As(err, &missing) {
			return platformUpdateMissingRefusal(cmd.ErrOrStderr(), missing, err)
		}
		return err
	}
	base := strings.TrimRight(baseURL, "/")
	fmt.Fprintln(out, ui.Success(fmt.Sprintf("Submitted — %s is pending moderator review.", r.PublishRequestID)))
	if r.Replaced != nil {
		fmt.Fprintf(out, "It replaces %s (%s), which was waiting for review; its store listing and media are kept.\n", r.Replaced.PublishRequestID, r.Replaced.Version)
	}
	printActionsRunSourceRecorded(out, r.ActionsRunSourceRecorded)
	printSubmitListingReadiness(out, r.Listing)
	printStorageMigrationWarnings(out, r.StorageMigrationWarnings)
	printSubmitAdvisories(out, r.Advisories)
	fmt.Fprintf(out, "\nWhat's next: a moderator reviews it; on approval it builds + deploys to %s (usually a few minutes).\n", ui.URL(fmt.Sprintf("https://%s.civit.ai", r.Slug)))
	fmt.Fprintln(out, "\nTrack it:")
	fmt.Fprintf(out, "  %s                          # review + deploy status\n", ui.Code("civitai app status"))
	fmt.Fprintf(out, "  %s/apps/my-submissions               # your submissions\n", base)
	// The server's readiness block above already says what the listing lacks;
	// the fixed reminder is only for a server that sends no `listing`.
	if r.Listing == nil {
		printListingFloorHeadsUp(out)
	}
	printMoneyPathNote(out, m)
	return nil
}

// GitHubOIDCTokenEnv names the environment variable `app submit` reads a GitHub
// Actions OIDC token from.
const GitHubOIDCTokenEnv = "CIVITAI_GITHUB_OIDC_TOKEN"

// githubOIDCTokenFromEnv returns the GitHub Actions OIDC token to send with a
// submit, or "" when there is none.
//
// 🔴 ENVIRONMENT ONLY, NO FLAG. A flag value sits on argv, where any process on
// the runner can read it and where shells and CI logs echo it. The token is a
// short-lived credential, so it is read here and goes into the request body and
// nowhere else; nothing prints it.
//
// The CLI does not request, parse or check the token: the server verifies it
// (signature, audience, expiry, one use, a tag push whose tag is the manifest
// version) and refuses the submit when it fails. A server whose
// `app-blocks-oidc-verified-submit` flag is off ignores it.
func githubOIDCTokenFromEnv() string {
	return strings.TrimSpace(os.Getenv(GitHubOIDCTokenEnv))
}

// printActionsRunSourceRecorded reports what the server did with a GitHub
// Actions OIDC token. nil (no token sent, the server's flag off, or an older
// server) prints nothing.
func printActionsRunSourceRecorded(out io.Writer, recorded *bool) {
	if recorded == nil {
		return
	}
	if *recorded {
		fmt.Fprintln(out, "GitHub Actions run verified and recorded with this submission.")
		return
	}
	fmt.Fprintln(out, "GitHub Actions run verified, but the server could not record it with this submission.")
}

// printListingFloorHeadsUp is a non-fatal reminder (issue #186 point 4) that a
// store listing won't publish without an icon + cover, with the exact commands
// to add them. Kept static (no server call) so it works even pre-first-listing.
// Printed only when the submit response has no `listing` (an older server);
// otherwise printSubmitListingReadiness reports the same thing from the server.
// This submit MINTED the store listing as a draft, so the media is settable NOW —
// no need to wait for approval.
//
// 🔴 THE "CARRIES FORWARD" LINE CARRIES ITS CAVEAT (#350). This is one of the
// three surfaces that say what happens to the media, and the one printed at the
// exact moment the author decides to spend an afternoon on artwork. It once
// promised the media survives, unqualified, while a withdraw deleted it; the
// platform now keeps it across withdraw and reject (civitai/civitai#12500).
// See withdrawListingCaveat.
func printListingFloorHeadsUp(out io.Writer) {
	fmt.Fprintln(out, "\nStore listing: your listing needs an icon AND a cover before it can publish.")
	// Wrapped at 78 so the caveat does not arrive as one 130-column line that a
	// standard terminal breaks mid-clause; the rest of this block is already
	// under 80.
	for _, line := range wrapRunes("You can add them NOW, while the app is in review — they "+withdrawListingCaveat+":", 78) {
		fmt.Fprintln(out, line)
	}
	fmt.Fprintf(out, "  %s\n", ui.Code("civitai app listing set-icon <file>"))
	fmt.Fprintf(out, "  %s\n", ui.Code("civitai app listing set-cover <file>"))
	fmt.Fprintf(out, "  %s   # what's attached vs. required\n", ui.Code("civitai app listing status"))
}

// printSubmitListingReadiness prints the store listing's readiness the server
// returned with the submit (civitai/civitai#7311), directly under the success
// line so it is not lost below the generic follow-up text.
//
//   - approvalBlocked with a next step: a WARNING line — a moderator cannot
//     approve this submission until the author acts, and the submit having
//     succeeded is exactly when that is easy to miss.
//   - a next step without approvalBlocked (e.g. no listing row yet): a plain note.
//   - problems: one `code  label [severity]` line each, in the server's order.
//
// nil (an older server, or `listing: null` when the server could not read it)
// prints nothing, so the output is what it was before the field existed. Every
// string here is SERVER text, so each goes through safeTermSingle: escape bytes
// stripped and newlines flattened, so none can forge a line of its own.
func printSubmitListingReadiness(out io.Writer, l *appapi.SubmitListingReadiness) {
	if l == nil {
		return
	}
	st := ui.For(out)
	next := strings.TrimSpace(safeTermSingle(l.NextStep))
	switch {
	case l.ApprovalBlocked && next != "":
		fmt.Fprintln(out, st.Warn("Approval blocked: "+next))
	case l.ApprovalBlocked:
		// The server sets nextStep whenever it blocks; this arm only keeps a
		// blocked verdict from printing nothing if that ever changes.
		fmt.Fprintln(out, st.Warn("Approval blocked: a moderator cannot approve this until the store listing has an icon and a cover."))
	case next != "":
		fmt.Fprintln(out, "Listing: "+next)
	}
	if len(l.Problems) == 0 {
		return
	}
	fmt.Fprintln(out, "Listing problems reported by the server:")
	for _, p := range l.Problems {
		line := "  " + safeTermSingle(p.Code) + "  " + safeTermSingle(p.Label)
		if sev := safeTermSingle(p.Severity); sev != "" {
			line += " [" + sev + "]"
		}
		fmt.Fprintln(out, line)
	}
}

// manifestNeedsSpend reports whether the manifest declares a Buzz-spend scope
// (an `ai:write*` scope) — i.e. the money path where the OAuth spend dead end
// is relevant. Keeps the note scoped to money apps only.
func manifestNeedsSpend(m *manifest.Manifest) bool {
	for _, s := range m.Scopes {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(s)), "ai:write") {
			return true
		}
	}
	return false
}

// printMoneyPathNote prints a concise reminder — only for money-path apps — that
// real `dev:live` Buzz spend needs the AI Services scopes, which a DEFAULT OAuth
// `civitai login` deliberately omits (issue #34). Since `login --scopes
// generate` shipped there are TWO routes, and naming only the personal key sent
// people to the web UI unnecessarily.
func printMoneyPathNote(out io.Writer, m *manifest.Manifest) {
	if !manifestNeedsSpend(m) {
		return
	}
	fmt.Fprintln(out, "\nNote: real `dev:live` Buzz spend needs the AI Services scopes. Two routes:")
	fmt.Fprintln(out, "  civitai login --scopes generate  # a browser login that opts into generation")
	fmt.Fprintln(out, "  civitai login --token <key>      # or a full-scope personal API key: https://civitai.com/user/account")
	fmt.Fprintln(out, "A DEFAULT `civitai login` can submit/withdraw but cannot spend Buzz — check with `civitai whoami`.")
}

func printManualNextSteps(cmd *cobra.Command, cfg *config.Config, m *manifest.Manifest, zipPath string) {
	out := cmd.OutOrStdout()
	base := strings.TrimRight(cfg.BaseURL(), "/")
	// Lead with an unmistakable NOT-submitted banner: no token means the bundle
	// was written locally but never reached the server, so no review started.
	fmt.Fprintln(out)
	fmt.Fprintln(out, ui.Warn("NOT SUBMITTED — no token configured, so the bundle was written locally but never uploaded to Civitai."))
	fmt.Fprintln(out, "No moderator review has started. To actually submit it, do ONE of:")
	fmt.Fprintln(out, "\n  1) Authenticate, then re-run to upload directly:")
	fmt.Fprintln(out, "     civitai login          # browser device login")
	fmt.Fprintln(out, "     civitai app submit")
	fmt.Fprintf(out, "     %s/apps/my-submissions   # your submissions appear here once uploaded\n", base)
	fmt.Fprintf(out, "\n  2) Or upload %s via the web UI:\n", filepath.Base(zipPath))
	fmt.Fprintf(out, "     %s/apps/submit\n", base)
	fmt.Fprintln(out, "     (requires an invite while Apps is in invite-only beta).")
	printMoneyPathNote(out, m)
}
