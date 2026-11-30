package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/civitai/cli/internal/appapi"
	"github.com/civitai/cli/internal/auth"
	"github.com/civitai/cli/internal/config"
	"github.com/civitai/cli/internal/ui"
	"github.com/civitai/cli/pkg/civitai"
	"github.com/spf13/cobra"
)

// cloneInfoFetcher is the seam the pull command calls to get the tokened clone
// info. Defaulted to the real API client; tests swap it to avoid the network.
type cloneInfoFetcher func(ctx context.Context, app string) (*appapi.ForgejoCloneInfo, error)

// submissionLister reads the caller's own submissions for a slug — the same
// route `civitai app status` reads. It is the shared seam for every command that
// needs those rows without the network in a test.
//
//   - `app pull` uses it to DISAMBIGUATE a not-found clone-info answer, so a 404
//     that means "your app is still in review" stops claiming the app does not
//     exist.
//   - `app submit` uses it for the monotonic-version guard (issue #412), to find
//     the highest APPROVED version this submit would replace.
//
// One type rather than two identical ones: the read is the same read, and the
// two commands differ only in which rows they care about.
type submissionLister func(ctx context.Context, blockID string) ([]appapi.Submission, error)

// gitRunner runs a git subcommand in `dir` (empty = current dir). It's a package
// var so tests can stub the exec without a real git/repo. Output is forwarded to
// the user's terminal so clone/pull progress is visible.
//
// 🔴 IT SCRUBS gitEnvOverrides, AND ON THIS RUNNER THAT IS NOT DEFENCE IN DEPTH.
// Every variable in that list BEATS both `-C` and `c.Dir`. The dirty-tree guard
// already scrubs for this reason (app_submit_dirty_guard.go), but there the
// misdirection only produces a wrong ANSWER: every call through it is a read.
//
// 🔴 WHICH INVOCATIONS ACTUALLY CARRY ONE — MEASURED, because the obvious answer
// is wrong and both this comment and its sibling asserted it for a while. git
// hooks are NOT the vector. On git 2.55.0, dumping the seven from real hooks:
//
//	pre-push, post-merge, post-checkout   → NONE of the seven
//	pre-commit, post-commit               → GIT_INDEX_FILE=.git/index only,
//	                                        RELATIVE, and no GIT_DIR
//	git rebase -x                         → none of the seven
//
// and the relative form is harmless here: with cwd at the host repo, a clone and
// a `-C <app> fetch`/`merge --ff-only` left the host's index untouched. So the
// once-stated "a `civitai app pull` from a pre-push hook inherits a GIT_DIR" is
// FALSE, and a maintainer who checks it in two minutes finds it false.
//
// The invocations that DO export a relocating variable, also measured:
//
//	a child of `git --git-dir=X --work-tree=Y <alias>`  → GIT_DIR + GIT_WORK_TREE,
//	                                                      both ABSOLUTE
//	server-side receive hooks                           → GIT_DIR
//	anything that sets an ABSOLUTE GIT_INDEX_FILE       → writes stage into that
//	                                                      foreign index
//
// That last one is the sharpest: with an absolute GIT_INDEX_FILE, a `-C <app>
// merge --ff-only` stages into a THIRD repository's index. So the hazard is real
// and the scrub is worth its one line — the reachability story just is not the
// one everybody reaches for first. Treat this as prophylactic hardening: no
// incident is on record, and nothing in this repo documents running `app pull`
// under such a wrapper.
//
// Here every call is a WRITE — `clone`, `fetch`, `merge --ff-only` — so the same
// misdirection merges the app's canonical repository into whatever repository
// the environment happens to name. That is a different severity, and it is why
// this is worth its own change rather than a tidy-up.
//
// The scrub lives in gitScrubbedEnv and is SHARED with that guard on purpose: a
// second copy of this rule is how the two runners start to disagree about which
// repository they are talking to. It deliberately leaves the user's git CONFIG
// alone — only the variables that RELOCATE the repository are dropped, never
// `status.renames`, `core.excludesFile` and friends, which are the user's own
// answer to what their tree looks like.
//
// 🔴 THE CLONE CALL SITE IS SAFE, BUT NOT FOR THE REASON FIRST WRITTEN HERE.
// That reason was "a GIT_DIR set there would previously have MISdirected the
// clone", and it is FALSE: measured on git 2.55.0, `GIT_DIR=<decoy>/.git git
// clone -- <src> <target>` clones correctly into <target> and leaves the decoy
// byte-identical — `git clone` ignores GIT_DIR. The conclusion survives on
// stronger evidence the first version did not give:
//
//	GIT_DIR + GIT_WORK_TREE   → `fatal: working tree '<decoy>' already exists`,
//	                            rc 128 — the clone is REFUSED outright
//	absolute GIT_INDEX_FILE   → the clone succeeds AND stages the cloned files
//	                            into the DECOY's index
//	GIT_OBJECT_DIRECTORY      → rc 128, broken checkout
//
// So scrubbing strictly improves the clone path too; the middle row is the
// actual write-into-a-foreign-repo, and it is the argument worth keeping.
var gitRunner = func(dir string, args ...string) error {
	if _, err := exec.LookPath("git"); err != nil {
		return fmt.Errorf("git is required for `civitai app pull` but was not found on PATH")
	}
	c := exec.Command("git", args...)
	if dir != "" {
		c.Dir = dir
	}
	c.Env = gitScrubbedEnv(os.Environ())
	c.Stdout = os.Stdout
	c.Stderr = os.Stderr
	return c.Run()
}

// isGitRepo reports whether dir contains a git working tree (a `.git` entry).
// Used to decide clone (fresh dir) vs pull (existing checkout). A `.git` entry
// is either a directory (normal checkout) or a gitfile (linked worktree), so any
// stat hit counts.
func isGitRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

func newAppPullCmd() *cobra.Command {
	var appFlag string

	cmd := &cobra.Command{
		Use:   "pull [dir]",
		Short: "Clone or sync your app's repository from Civitai",
		Long: `Clone (or, if [dir] is already a checkout, pull) the repository backing one
of YOUR Apps. This is the read side of git authoring: it fetches the current
block.manifest.json + source so you can edit locally and then submit
(` + "`civitai app submit`" + `) or push.

WHICH REPOSITORY: a forked app, or one App Assistant built, has a SOURCE
repository (civitai-apps-src/<slug>) from its first day, before any approval:
its git history, with App Assistant's saves as commits. When the app has one,
this command clones it, and ` + "`git push`" + ` there keeps your history on the
platform. Pushing to the source repository never builds or submits anything;
submit a version with ` + "`civitai app submit`" + `. An app without one gets its
build repository (civitai-apps/<slug>), which holds the approved versions.

Authentication uses your stored credential (` + "`civitai login`" + ` or a personal
API key). The command calls an owner-only endpoint that lazily provisions your
platform git identity, then clones the TOKEN-LESS repository URL. That
identity's token is a WRITE token (scope write:repository): it can push to every
app repository you have write access to, not only this one, which is why it is
kept out of the checkout. (A push never deploys: it is queued for review.)

NO TOKEN ON DISK: the clone's .git/config gets a repo-local git credential
helper, scoped to the platform git host, instead of a token in the remote URL:

  [credential "https://<git host>"]
      helper =
      helper = !civitai git-credential --app <slug>
      useHttpPath = true

git runs ` + "`civitai git-credential`" + ` on each fetch/push; it asks the platform
for your git credential with your stored Civitai login and hands it to git
only for this app's repository. The empty ` + "`helper =`" + ` line stops any helper from
your global git config (e.g. ` + "`store`" + `) from saving that credential to disk. So
the checkout is safe to copy, and a ` + "`git push`" + ` keeps working for as long as
your ` + "`civitai login`" + ` does.

OLDER CLONES: a checkout made by an earlier CLI stored the token in its remote
URL. Running ` + "`civitai app pull`" + ` in it removes the token from every remote that
points at this app's repository, installs the helper, and says so; a remote
that carries a credential but points elsewhere is left alone and the command
prints the ` + "`git remote set-url`" + ` that would clean it. The token itself is not
rotated by this.

An app with no source repository has a build repository only once its FIRST
version has been submitted as a ZIP and approved; before then the command tells
you so instead of failing obscurely.

PLATFORM UPDATES: Civitai staff can push an update to your app (an SDK bump,
say) as one commit in its source repository. After syncing, this command asks
for open ones (pending, or not yet merged after a conflict) and merges each
into the checkout, oldest first, with
` + "`git merge --no-ff <commit>`" + ` — the exact commit Civitai recorded, fetched
from the source repository by URL (no remote is added), never the branch tip.
Each merge prints who made it and why: "CivitaiOfficial (App Assistant)
updated your app: <reason>" — the name the server gives a verified staff
update — and, when the server does not confirm the commit, a note that it
could not be verified. It also lists
the files it changes, and says so when it changes the manifest or a storage
hook, which decide what your app is allowed to do. A branch with extra commits
on top has them left out, and you are told. An update that conflicts is not
merged: the merge is aborted, the command prints how to merge that commit by
hand, and it exits non-zero; every later pull retries it, and reports it merged
once it applies or once you have merged that commit by hand and committed. A
merge git stops without a conflict (a failing commit signer or hook) is aborted
and reported as that. An app directory with uncommitted changes, and a checkout
of the build repository or of any history the source repository does not
share, is never git-merged into: the update is applied to the working tree
with a 3-way merge per file instead (your edits to the same files are kept),
committed on its own unless you have uncommitted changes to one of its files,
and announced in one line; a conflict there prints each file's conflicting
hunk and the update's own change to it, and exits non-zero. On a detached HEAD the update is merged but not reported
merged: the merge commit is on no branch until you push or branch it. A server
without platform updates prints nothing.`,
		Example: `  civitai app pull --app my-block               # clone into ./my-block
  civitai app pull ./my-block --app my-block    # clone/sync into ./my-block
  civitai app pull . --app my-block             # sync the current directory`,
		// The slug is a FLAG here and the positional is the DIRECTORY — the
		// inverse of every other `app` subcommand, so the natural first attempt
		// (`app pull <slug>`) is a mistake worth naming. Cobra's own count
		// validator says "accepts at most 1 arg(s)" and its required-flag check
		// says `required flag(s) "app" not set`; neither tells a user who typed
		// the slug positionally what the two slots ARE. enforceUsageExitCodes
		// runs this before cobra's required-flag validator (root.go), so these
		// messages win, and it tags them ErrUsage → exit 2, unchanged.
		//
		// The NO-ARGUMENT case is in here too: a bare `civitai app pull` is the
		// most likely first-contact invocation, and leaving it to cobra's
		// required-flag check answered it with `required flag(s) "app" not set`
		// — the one message that never says the positional is the directory.
		// The two-positional message is conditional for the same reason: with
		// --app already set, "the app goes in --app" is a non sequitur, and the
		// only thing wrong is the extra positional.
		Args: func(cmd *cobra.Command, args []string) error {
			hasApp := cmd.Flags().Changed("app")
			if len(args) > 1 {
				if hasApp {
					return fmt.Errorf("accepts at most 1 arg (the target DIRECTORY), received %d: `civitai app pull [dir] --app <slug>`", len(args))
				}
				return fmt.Errorf("accepts at most 1 arg (the target DIRECTORY), received %d — the app goes in --app: `civitai app pull [dir] --app <slug>`", len(args))
			}
			if !hasApp {
				return fmt.Errorf("--app is required, and the positional argument is the DIRECTORY, not the app: `civitai app pull [dir] --app <slug>` (find the slug with `civitai app status`)")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			app := strings.TrimSpace(appFlag)
			if app == "" {
				// A missing required flag is a usage error (exit 2).
				return asUsageError(fmt.Errorf("an app is required — pass --app <slug|appBlockId> (find the slug with `civitai app status`)"))
			}

			cfg, err := config.Load()
			if err != nil {
				return err
			}
			if cfg.Token() == "" {
				return civitai.Tag(civitai.ErrUnauthorized, fmt.Errorf("no token configured — run `civitai login` (or set CIVITAI_TOKEN)"))
			}

			client := appapi.NewWithSource(cfg.BaseURL(), auth.New(cfg), "")
			return runAppPull(cmd, client.GetForgejoCloneInfo, client.ListSubmissions, client, app, args)
		},
	}
	cmd.Flags().StringVar(&appFlag, "app", "", "the app slug (repo name) or appBlockId to pull (required)")
	_ = cmd.MarkFlagRequired("app")
	return cmd
}

// explainMissingApp replaces the clone-info 404's "no such app for your account"
// when the CLI can prove the app DOES exist and simply has no approved version.
//
// 🔴 The server's 404 is UNCONDITIONAL for both causes. `getMyForgejoCloneInfo`
// answers 404 for "no such app" AND for "your app exists but nothing is approved
// yet", so `cloneInfoError` (internal/appapi/appblocks.go) cannot tell them
// apart, and runAppPull's own NotYetAvailable branch — which needs a 200 — is
// therefore UNREACHABLE for a never-approved app. That is why the command told
// users to run `civitai app status`, which then listed the app the error had
// just denied.
//
// The disambiguation is client-side and uses only the caller's own submissions:
// rows exist for the slug, but none carries an appBlockId (the server nulls it
// until a version is APPROVED — see resolveAppBlockID in app_metrics.go, which
// answers the identical precondition and whose wording this mirrors).
//
// Every uncertainty falls back to `orig`: a disambiguation that cannot be made
// must never REPLACE the server's answer. The not-found classification is
// re-applied verbatim, so the exit code (4) is unchanged — AGENTS.md item 7.
//
// 🔴 SO "no such app for your account" DOES NOT MEAN "no submission matches".
// It is the answer whenever the CLI cannot prove otherwise, which is FOUR
// states, three of them with a matching submission: the lookup itself failed, a
// version IS approved, or `--app` carried an appBlockId rather than the slug.
// The README section for this command must describe it that way — it once
// promised the narrow reading, which is false in every one of those states.
//
// The appBlockId case is inherent, not an oversight: ListSubmissions filters on
// `blockId`, which IS the slug (appapi.Submission.BlockID), so an appBlockId
// selector returns no rows and falls back. It cannot cost anyone the good
// message, because the server nulls `appBlockId` until a version is APPROVED —
// a never-approved app has no appBlockId for the user to type. `--app` still
// accepts one for the clone-info call itself, which resolves either spelling.
//
// The lookup is one extra request on an ALREADY-FAILING path, bounded by the
// appapi client's 30s timeout (appapi.defaultTimeout); appapi.ListSubmissionsCap
// documents why the row cap cannot hide the answer here — the listing is
// filtered to this one slug, far below the cap.
func explainMissingApp(ctx context.Context, list submissionLister, app string, orig error) error {
	if list == nil || !errors.Is(orig, civitai.ErrNotFound) {
		return orig
	}
	subs, err := list(ctx, app)
	if err != nil || len(subs) == 0 {
		// Lookup failed, or the slug really matches nothing of yours — the
		// server's own message is the correct one.
		return orig
	}
	for i := range subs {
		if subs[i].AppBlockID != nil && *subs[i].AppBlockID != "" {
			// Something IS approved, so "not approved yet" would be a new false
			// explanation replacing the old one.
			return orig
		}
	}
	// Newest first (ListSubmissions), so subs[0] is the state to report.
	//
	// 🔴 BOTH READS BELOW MUST NAME THE SAME ROW, AND NOTHING NOTICED WHEN THEY
	// DID NOT (#378). The parenthetical and the advice are two reads of one list;
	// pointing the advice at subs[len(subs)-1] here (and at the twin in
	// resolveAppBlockID) left the entire suite green while this sentence
	// contradicted itself out loud — "(latest submission: 0.1.1 pending); that
	// submission was WITHDRAWN, so nothing is in review". Every fixture had one
	// row, where the two ends coincide. Pinned by
	// TestAppPullAdviceNamesTheNewestSubmission, which derives the expected
	// advice FROM the parenthetical, and by the call-site ledger in
	// app_newest_submission_test.go.
	latest := ""
	if state := strings.TrimSpace(strings.TrimSpace(subs[0].Version) + " " + strings.TrimSpace(subs[0].Status)); state != "" {
		latest = " (latest submission: " + state + ")"
	}
	return civitai.Tag(civitai.ErrNotFound, fmt.Errorf(
		"app %q has no approved version yet — `civitai app pull` clones the repo that only exists once a submitted version is approved%s; %s",
		app, latest, pullReviewAdvice(app, subs[0].Status)))
}

// pullReviewAdvice is the next step for an app with nothing approved. The state
// is in hand (`Submission.Status`), so a TERMINAL one must not be described as
// in progress: "check where it is in review" was printed for `rejected` and
// `withdrawn` rows, where there is nothing in review to check — the next step is
// a new submission.
//
// 🔴 TWO CALLERS, ONE RULE. `app metrics` (resolveAppBlockID, app_metrics.go)
// reaches the SAME precondition by a different route — submissions exist, none
// carries an appBlockId — and it open-coded the same sentence, so a rejected app
// was told to check a review by one command and told nothing is in review by the
// other, out of one binary. Anything state-dependent about "nothing is approved
// yet" belongs here, not at a call site.
//
// It returns a STRING and no error classification on purpose: the two callers
// publish different exit codes for this state (pull 4, metrics 1 — AGENTS.md
// item 7), so the shared piece must be incapable of moving either.
func pullReviewAdvice(app, status string) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "rejected":
		return fmt.Sprintf("that submission was REJECTED, so nothing is in review — read why with `civitai app status %s`, then submit a new version with `civitai app submit`", app)
	case "withdrawn":
		return fmt.Sprintf("that submission was WITHDRAWN, so nothing is in review — submit a new version with `civitai app submit` (the history is in `civitai app status %s`)", app)
	default:
		return fmt.Sprintf("check where it is in review with `civitai app status %s`", app)
	}
}

// runAppPull is the testable core: resolve the clone info, then clone (fresh
// dir) or pull (existing checkout). Pure of config/flag plumbing; git runs
// through gitRunner so tests can stub it.
func runAppPull(cmd *cobra.Command, fetch cloneInfoFetcher, list submissionLister, updates platformUpdateAPI, app string, args []string) error {
	ctx := context.Background()
	info, err := fetch(ctx, app)
	if err != nil {
		return explainMissingApp(ctx, list, app, err)
	}
	if info.NotYetAvailable {
		msg := info.Message
		if msg == "" {
			msg = "git access is not available for this app yet — submit and get your first version approved first."
		}
		return fmt.Errorf("%s", msg)
	}

	// The token-less repository URL. git reaches it through the credential helper
	// installed below, so no token is ever passed on a command line or written to
	// .git/config. (The tokened cloneUrl is no longer used at all.) The SOURCE
	// repository when the app has one (pullRepoURL), else the build repository.
	buildURL := strings.TrimSpace(info.HTTPURL)
	sourceURL := strings.TrimSpace(info.SourceHTTPURL)
	repoURL := pullRepoURL(info)
	if repoURL == "" {
		return fmt.Errorf("server returned no repository URL")
	}

	// Target dir: explicit [dir] arg, else ./<slug>. The slug is server-controlled,
	// so a default dir derived from it must NOT be allowed to escape the current
	// directory: reject a slug-derived dir that contains a path separator or `..`
	// (a malicious server could otherwise target an arbitrary/absolute path). An
	// explicit user-supplied [dir] is the user's own choice, so it's left as-is.
	dir := info.Slug
	if len(args) == 1 && strings.TrimSpace(args[0]) != "" {
		dir = strings.TrimSpace(args[0])
	} else {
		if dir != filepath.Base(dir) || dir == "." || dir == ".." || strings.ContainsRune(dir, filepath.Separator) || strings.Contains(dir, "..") {
			return fmt.Errorf("server returned an unsafe slug %q — refusing to use it as the target directory (or in the git credential helper)", info.Slug)
		}
	}

	helperCfg, err := credentialHelperConfig(repoURL, info.Slug)
	if err != nil {
		return err
	}

	out := cmd.OutOrStdout()
	errOut := cmd.ErrOrStderr()

	if isGitRepo(dir) {
		// Existing checkout → sync. First take any token out of the checkout's
		// remotes (a clone made by an older CLI stored it in .git/config), then
		// (re)install the helper, then fetch the token-less URL. Done as an
		// explicit fetch+merge rather than `git pull <url>`: the `--` before the URL
		// neutralizes a dash-leading URL (argument-injection hardening — a bare
		// positional URL beginning with `-` would otherwise be parsed by git as an
		// option, e.g. `--upload-pack=<cmd>`, and execute attacker-chosen commands).
		// `merge --ff-only FETCH_HEAD` keeps the fast-forward-only semantics: it
		// blocks DIVERGED history and aborts on a CONFLICTING dirty tree, and never
		// creates a merge commit. It merges FETCH_HEAD into whatever branch is
		// currently checked out (not a server-named branch).
		fmt.Fprintf(out, "Syncing existing checkout in %s …\n", dir)
		// A checkout of the BUILD repository keeps syncing from it: the source
		// repository is a different history, which a fast-forward cannot take. The
		// user is told where the source repository is instead.
		buildCheckout := false
		if sourceURL != "" && originIsBuildRepo(dir, info.Slug) {
			if buildURL == "" || buildURL == sourceURL {
				// The server named no build repository (the app is not approved right
				// now): fetching the source into this checkout would only fail as
				// unrelated history.
				return fmt.Errorf("%s/ tracks the build repository of %q, which is not available right now (the app has no approved version); "+
					"its source repository is %s — clone it with `civitai app pull <new dir> --app %s`", dir, info.Slug, sourceURL, info.Slug)
			}
			repoURL = buildURL
			buildCheckout = true
			if helperCfg, err = credentialHelperConfig(repoURL, info.Slug); err != nil {
				return err
			}
		}
		migrated, leftover, err := migrateTokenRemotes(dir, buildURL, sourceURL)
		if err != nil {
			return err
		}
		if err := installCredentialHelper(dir, helperCfg); err != nil {
			return err
		}
		if err := gitRunner("", "-C", dir, "fetch", "--", repoURL, "HEAD"); err != nil {
			return fmt.Errorf("git fetch failed: %w", err)
		}
		if err := gitRunner("", "-C", dir, "merge", "--ff-only", "FETCH_HEAD"); err != nil {
			return fmt.Errorf("git merge --ff-only failed: %w", err)
		}
		fmt.Fprintln(out, ui.Success(fmt.Sprintf("Synced %s.", info.Slug)))
		// Staff platform updates merge in AFTER the sync, so they land on top of
		// the current history (app_platform_updates.go). An error here is returned
		// after the warnings below, which are about this checkout either way.
		updErr := pullPlatformUpdates(ctx, updates, out, errOut, dir, info.Slug, sourceURL)
		if buildCheckout {
			fmt.Fprintf(errOut, "\n%s\n", ui.For(errOut).Warn(fmt.Sprintf(
				"%s also has a SOURCE repository with its git history (%s); this checkout tracks the build repository of approved versions. "+
					"To work from the source repository, run `civitai app pull <new dir> --app %s`, or add it here with `git -C %s remote add source %s`.",
				info.Slug, sourceURL, info.Slug, dir, sourceURL)))
		}
		for _, name := range migrated {
			fmt.Fprintf(errOut, "\n%s\n", ui.For(errOut).Warn(fmt.Sprintf(
				"Removed the access token from remote %q in %s/.git/config; git now gets it from `civitai git-credential`. "+
					"The token itself is unchanged — if this checkout's .git/config was ever copied or shared, treat it as exposed.",
				name, dir)))
		}
		for _, l := range leftover {
			fmt.Fprintf(errOut, "\n%s\n", ui.For(errOut).Warn(fmt.Sprintf(
				"Remote %q in %s/.git/config still carries a credential in its URL (it does not point at this app's repository, so it was left alone). "+
					"Remove it with `git -C %s remote set-url %s %s`.",
				l.name, dir, dir, l.name, l.stripped)))
		}
		return updErr
	}

	// Fresh dir → clone. git refuses to clone into a non-empty existing dir, so a
	// pre-existing-but-not-a-repo dir surfaces git's own clear error. `-c` writes
	// each helper setting into the NEW repository's config before the fetch, so the
	// clone itself authenticates through the helper.
	fmt.Fprintf(out, "Cloning %s into %s …\n", info.Slug, dir)
	cloneArgs := []string{"clone"}
	for _, kv := range helperCfg {
		cloneArgs = append(cloneArgs, "-c", kv[0]+"="+kv[1])
	}
	cloneArgs = append(cloneArgs, "--", repoURL, dir)
	if err := gitRunner("", cloneArgs...); err != nil {
		return fmt.Errorf("git clone failed: %w", err)
	}
	fmt.Fprintln(out, ui.Success(fmt.Sprintf("Cloned %s into %s.", info.Slug, dir)))
	fmt.Fprintf(out, "git authenticates through `civitai git-credential` (configured in %s/.git/config); no token is stored there.\n", dir)
	return pullPlatformUpdates(ctx, updates, out, errOut, dir, info.Slug, sourceURL)
}

// pullPlatformUpdates is `app pull`'s step for staff platform updates: list the
// app's open ones (pending and conflicted) and merge them into the checkout
// (mergePlatformUpdates).
//
// No updates — including a server without the procedure and the flag off — is
// silent. The server's "App not found" is NOT silent here: pull has just
// resolved this app as the caller's, so a platform-update listing that does not
// know it is worth one line. A listing that FAILS is a warning, not an error:
// the sync itself succeeded, and nothing was merged or lost.
func pullPlatformUpdates(ctx context.Context, api platformUpdateAPI, out, errOut io.Writer, dir, slug, sourceURL string) error {
	updates, err := listPendingPlatformUpdates(ctx, api, slug)
	if errors.Is(err, appapi.ErrPlatformUpdatesAppNotFound) {
		fmt.Fprintln(errOut, ui.For(errOut).Warn(fmt.Sprintf(
			"Civitai answered \"App not found\" when asked for %s's platform updates, so none were checked; if you still own or edit this app, try again later.", puText(slug))))
		return nil
	}
	if err != nil {
		fmt.Fprintf(errOut, "\n%s\n", ui.For(errOut).Warn("The platform-update check for this app failed: "+puText(err.Error())))
		return nil
	}
	if len(updates) == 0 {
		return nil
	}
	fmt.Fprintln(out)
	_, err = mergePlatformUpdates(ctx, api, out, dir, slug, func(context.Context) (string, error) { return sourceURL, nil }, updates)
	return err
}

// pullRepoURL is the repository `app pull` clones for info: the app's SOURCE
// repository when the server returned one, else HTTPURL (the build repository,
// or for an app with no build repository yet, the source repository again).
func pullRepoURL(info *appapi.ForgejoCloneInfo) string {
	if src := strings.TrimSpace(info.SourceHTTPURL); src != "" {
		return src
	}
	return strings.TrimSpace(info.HTTPURL)
}

// originIsBuildRepo reports whether dir's `origin` remote names app's BUILD
// repository: a path ending in civitai-apps/<app>, with or without `.git`, in any
// case, over any transport. Read from the path rather than compared with the
// server's URL, so a checkout whose origin was written by hand still counts, and
// so does one whose build repository the server does not name right now.
func originIsBuildRepo(dir, app string) bool {
	got, err := gitOutput(dir, "config", "--local", "--get", "remote.origin.url")
	if err != nil {
		return false
	}
	got = strings.TrimSpace(got)
	// scp-like ssh (`git@host:org/app.git`) has no scheme; its path follows the colon.
	path := got
	if u, perr := url.Parse(got); perr == nil && u.Scheme != "" {
		path = u.Path
	} else if _, after, ok := strings.Cut(got, ":"); ok {
		path = after
	}
	segs := strings.Split(strings.Trim(path, "/"), "/")
	if len(segs) < 2 {
		return false
	}
	name := strings.TrimSuffix(strings.ToLower(segs[len(segs)-1]), ".git")
	return strings.ToLower(segs[len(segs)-2]) == "civitai-apps" && name == strings.ToLower(app)
}

// leftoverRemote is a remote whose URL carries a credential but points somewhere
// other than this app's repository: reported, never rewritten.
type leftoverRemote struct {
	name     string
	stripped string
}

// migrateTokenRemotes removes the credential from every remote URL (fetch and
// push) in dir whose credential-less form IS one of repoURLs (the app's build
// and source repositories; an empty entry is ignored), i.e. a clone made by a
// CLI that wrote the tokened URL. Returns the remotes it rewrote, and the ones
// that carry a credential but point elsewhere (left alone, reported). Never
// prints or returns the credential.
func migrateTokenRemotes(dir string, repoURLs ...string) (migrated []string, leftover []leftoverRemote, err error) {
	listing, lerr := gitOutput(dir, "config", "--local", "--get-regexp", `^remote\..*\.(url|pushurl)$`)
	if lerr != nil {
		// `--get-regexp` exits 1 when nothing matches: a checkout with no remotes
		// has nothing to migrate. Any other failure surfaces on the config writes
		// installCredentialHelper makes next.
		return nil, nil, nil
	}
	ours := map[string]string{} // normalized → as the server wrote it
	for _, u := range repoURLs {
		if u = strings.TrimSpace(u); u != "" {
			ours[normalizeRepoURL(u)] = u
		}
	}
	seen := map[string]bool{}
	for _, line := range strings.Split(listing, "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok {
			continue
		}
		stripped, serr := stripURLCredential(val)
		if serr != nil {
			continue
		}
		name := strings.TrimPrefix(key, "remote.")
		name = strings.TrimSuffix(strings.TrimSuffix(name, ".url"), ".pushurl")
		repoURL, isOurs := ours[stripped]
		if !isOurs {
			leftover = append(leftover, leftoverRemote{name: name, stripped: stripped})
			continue
		}
		want := stripped
		// Replace only a TOKENED value for this repository, so a multi-URL remote
		// keeps its other entries. The value-regex matches any userinfo rather
		// than naming this one, so the token never appears in this git child's
		// argv (and it needs no --fixed-value, which git < 2.30 lacks).
		if err := gitRunner("", "-C", dir, "config", "--local", "--replace-all", key, repoURL, tokenedURLPattern(want)); err != nil {
			return migrated, leftover, fmt.Errorf("could not remove the token from remote %q in %s/.git/config: %w — remove it with `git -C %s remote set-url %s %s`", name, dir, err, dir, name, repoURL)
		}
		if !seen[name] {
			seen[name] = true
			migrated = append(migrated, name)
		}
	}
	return migrated, leftover, nil
}

// installCredentialHelper writes helperCfg into dir's own config, replacing any
// earlier copy so a re-run converges instead of stacking helpers.
func installCredentialHelper(dir string, helperCfg [][2]string) error {
	done := map[string]bool{}
	for _, kv := range helperCfg {
		if !done[kv[0]] {
			done[kv[0]] = true
			// Exit 5 = "no such key": nothing to replace on a first install.
			_ = gitRunner("", "-C", dir, "config", "--local", "--unset-all", kv[0])
		}
		if err := gitRunner("", "-C", dir, "config", "--local", "--add", kv[0], kv[1]); err != nil {
			return fmt.Errorf("could not install the git credential helper in %s/.git/config: %w", dir, err)
		}
	}
	return nil
}

// tokenedURLPattern is a git config value-regex (POSIX ERE) matching
// `<scheme>://<anything>@<rest of repoURL>` exactly: every credential-carrying
// form of this one repository URL, and nothing else. Never contains the token.
func tokenedURLPattern(repoURL string) string {
	scheme, rest, _ := strings.Cut(repoURL, "://")
	return "^" + regexp.QuoteMeta(scheme+"://") + "[^/@]+@" + regexp.QuoteMeta(rest) + "$"
}
