package cmd

import (
	"context"
	"fmt"
	"io"

	"github.com/civitai/cli/internal/buildcheck"
	"github.com/civitai/cli/internal/manifest"
	"github.com/civitai/cli/internal/ui"
	"github.com/civitai/cli/internal/validate"
	"github.com/spf13/cobra"
)

func newAppValidateCmd() *cobra.Command {
	var strict bool
	var jsonOut bool
	var fullBuild bool
	var skipBuildCheck bool
	cmd := &cobra.Command{
		Use:   "validate [dir]",
		Short: "Validate block.manifest.json against the App schema",
		Long: `Validate an App project.

This is a best-effort LOCAL pre-check that mirrors the platform's approve-time
validator (BlockManifestValidator). It catches most rejections before you
submit, but the SERVER remains the source of truth.

Checks block.manifest.json against the vendored JSON Schema (syntactic shape),
plus the ported semantic rules and structural checks:
  - the manifest is present at the project root
  - buildCommand and outputDir are coherent (outputDir set when buildCommand is);
    outputDir must be a safe relative path (no leading "/", no ".." traversal)
  - server-owned fields (iframe.src, trustTier) are REJECTED if set, except
    an iframe.src of exactly https://<blockId>.civit.ai/ (what a pulled
    checkout carries), which is accepted with a warning
  - sandbox tokens are limited to the unverified-tier allowlist
    (allow-scripts, allow-forms); allow-same-origin+allow-scripts is rejected
  - a "page" manifest must declare an iframe block; renderMode=iframe needs one too
  - iframe.minHeight and iframe.resizable are required when an iframe is present
  - renderMode inline/hybrid is rejected (requires a verified tier the platform
    only assigns post-submit)
  - targets[].slotId must be a known registered slot
  - the storage declaration, as the server checks it beyond the schema: a
    counter and a mark sharing a name, collections declared without
    apps:storage, a viewer-written shared collection without
    apps:storage:publish, and either scope requested with nothing in storage
    for it to reach
  - a storage collection's document schema (storage.collections.<name>.schema)
    within the server's bounds: at most 16384 bytes of JSON, 16 nested
    schemas and 16 patterns (32 across the manifest), no
    minLength/minItems/minimum above its max, and none on a write "none"
    collection
  - the committed LOCKFILE matches the package manager the platform build
    derives from buildCommand (its first word): pnpm -> pnpm-lock.yaml,
    yarn -> yarn.lock, and npm/vite/npx/unset -> package-lock.json. The
    platform installs strictly from the lockfile, so a mismatch or a missing
    lockfile is a guaranteed build failure. Only applies when package.json
    exists — a static app never installs.
    The lockfile must also BE one, not merely exist: a package-lock.json has to
    parse as JSON and declare a numeric "lockfileVersion" of 1 or more, and a
    pnpm-lock.yaml / yarn.lock has to be non-empty. An empty lockfile fails the
    platform build exactly like a missing one, so creating an empty one by hand
    is not a fix — run the package manager and commit what it writes. A lockfile
    that cannot be read (or is implausibly large) is left alone rather than
    reported.

When those checks pass it runs the BUILD CHECK: the platform build's own
install for that package manager, in a temp copy of the bundle app submit
uploads (your tree and node_modules are not touched). By default it checks
that the lockfile matches package.json without installing:
  npm   npm ci --dry-run --ignore-scripts
  pnpm  pnpm install --frozen-lockfile --lockfile-only --ignore-scripts
  yarn  the build's own install: yarn 1 --frozen-lockfile, yarn 2+ --immutable
A failure fails validation and quotes the tool's error lines; for a lockfile
that is out of sync, run the install (npm install, pnpm install, yarn install)
and commit the lockfile it writes. --build also runs the full install and the
buildCommand, and checks the output directory has an index.html. When node or
the package manager is not installed, the registry cannot be reached, or the
check times out, it is skipped with a warning: the server builds the app
either way. --skip-build-check skips it.

It also emits non-fatal WARNINGS the schema can't catch as hard errors:
  - money-path footguns (e.g. a budgeted page with no page.buzzBudgetPerGen)
  - a "page" app whose source never posts BLOCK_READY. The host will not reveal
    a page app until it acks BLOCK_INIT, so such an app renders fine locally and
    is replaced by a failure card in the real host — the shape of anything
    scaffolded before that was fixed. Advisory ONLY: it infers runtime behaviour
    from static text. A dependency that ACKS replaces the emitter check, and
    that is an EXACT SET, not the @civitai/ scope: @civitai/blocks-react acks
    internally (its iframe transport does it for you), while @civitai/app-sdk
    is the server-side SDK and @civitai/theme and @civitai/components are CSS —
    none of those three silences it. When your lockfile resolves
    @civitai/blocks-react to a release from before every hook connected at
    mount, it also warns when nothing your index.html loads calls a hook that
    connects at mount (in those releases useBuzzWorkflow alone never acks):
    call useBlockContext() in your root component. It reads source only —
    never outputDir, node_modules, markdown, or comments.
  - storage features the schema describes but the platform does not accept
    yet (kind "log", write "anyone"/"owner", ttlSeconds, dailyWritesPerAuthor,
    registry, hook).
    civitai.com refuses them at submit today; they are warnings, not errors,
    because the platform enables each with a server-side switch and an
    installed CLI must not refuse a manifest the server has started to accept.
  - a collection schema pattern with a syntax error in JavaScript regular
    expressions with the "u" flag, which is how the server compiles it (an
    escape like \- or \z, a lone { } or ], an inline flag like (?i)). The
    check is conservative: a pattern it says nothing about is not proven
    valid, and the server decides at submit.
  - source that calls the document store, app.storage.collection(<name>), with
    a string-literal name the manifest does not declare under
    storage.collections (every call on it is refused collection_not_declared),
    or while the manifest has neither the apps:storage scope nor a storage
    declaration (every call is refused insufficient_scope). A computed name is
    not checked; a .collection( call on anything but a storage client (a name
    ending in storage, or an awaited call such as (await docs())) is not the
    document store.
  - source that calls useAppStorage() or useSharedStorage(), whatever scopes
    the manifest declares. Both legacy stores are removed: civitai.com refuses
    every call with legacy_store_removed, and @civitai/blocks-react 0.81.0 no
    longer exports the hooks, so adding apps:storage:read / :write or
    apps:storage:shared:read / :write does not help. Move the data to the
    document store.
    Advisory ONLY: these read source statically. Same corpus rules as the
    ready-ack check — source only, comments stripped, node_modules and build
    output skipped — and test code is not read: *.test.*, *.spec.*, a file
    named fake-*, test-* or mock-*, or anything under __tests__/, __mocks__/
    or testing/.
Warnings do NOT fail validation (exit 0) unless --strict is passed.

Defaults to the current directory.`,
		Example: `  civitai app validate            # the current directory
  civitai app validate ./my-block
  civitai app validate --strict   # treat warnings as failures
  civitai app validate --json     # raw JSON result (scriptable)
  civitai app validate --build    # also run the platform's install + build locally`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			dir := "."
			if len(args) == 1 {
				dir = args[0]
			}
			out := cmd.OutOrStdout()
			errw := cmd.ErrOrStderr()

			// Classify the path the USER named before validating anything.
			// A path that is not there, or that is not a directory, is a
			// mistake about the invocation (exit 2) — not a validation
			// verdict. See resolveProjectDir (project_dir.go) for why the
			// branch is here and not in internal/validate.
			//
			// 🔴 It runs BEFORE the --json block on purpose, and that is a
			// deliberate wire break: `app validate /nope --json` used to print
			// {"ok":false,"errors":[…]} and exit 1. It now prints NOTHING on
			// stdout and exits 2, because a path that does not exist produced
			// no validation result to report. That matches the CLI-wide
			// convention that a usage error emits no JSON object.
			if err := resolveProjectDir(dir); err != nil {
				return err
			}

			res, err := validate.Dir(dir)
			if err != nil {
				return err
			}

			// The BUILD CHECK runs only on a project the static checks passed:
			// a missing or non-lockfile lockfile is already reported above, and
			// running the package manager over it would only stack its error on
			// top. It runs the recipe's install (internal/buildcheck), so it is
			// skipped — with a warning — when that cannot run here.
			runCheck := res.OK() && !skipBuildCheck

			// JSON mode: emit the full structured result to stdout (so an agent
			// can parse failures), then preserve the same non-zero exit the text
			// path uses (hard errors always fail; warnings fail only --strict).
			if jsonOut {
				errs := issues(res.Errors)
				var bc map[string]any
				buildFailed := false
				if runCheck {
					m, err := manifest.Load(dir)
					if err != nil {
						return err
					}
					mode := buildcheck.Quick
					if fullBuild {
						mode = buildcheck.Full
					}
					ctx := cmd.Context()
					if ctx == nil {
						ctx = context.Background()
					}
					r := runBuildCheckFn(ctx, dir, m, mode)
					if r.Status != buildcheck.NotApplicable {
						bc = buildCheckJSON(r)
					}
					if r.Status == buildcheck.Failed {
						buildFailed = true
						errs = append(errs, buildCheckIssue(r))
					}
				}
				ok := res.OK() && !buildFailed && !(strict && res.HasWarnings())
				payload := map[string]any{
					"ok":       ok,
					"dir":      dir,
					"errors":   errs,
					"warnings": issues(res.Warnings),
				}
				if bc != nil {
					payload["buildCheck"] = bc
				}
				if err := writeJSON(out, payload); err != nil {
					return err
				}
				if !res.OK() || buildFailed {
					return fmt.Errorf("validation failed")
				}
				if strict && res.HasWarnings() {
					return fmt.Errorf("validation failed: %d warning(s) with --strict", len(res.Warnings))
				}
				return nil
			}

			// Hard errors always fail. Style the header against stderr (per-stream
			// color) so a colored stderr while stdout is piped still works.
			if !res.OK() {
				fmt.Fprintln(errw, ui.For(errw).ErrorMsg(fmt.Sprintf("%d validation error(s) in %s:", len(res.Errors), dir)))
				for _, e := range res.Errors {
					printFinding(errw, e.Message)
				}
				// Surface warnings too — they're useful context even on a failure.
				printWarnings(errw, res)
				return fmt.Errorf("validation failed")
			}

			if runCheck {
				m, err := manifest.Load(dir)
				if err != nil {
					return err
				}
				if r := buildCheck(cmd, dir, m, fullBuild); r.Status == buildcheck.Failed {
					printWarnings(errw, res)
					return fmt.Errorf("validation failed")
				}
			}

			// Warnings: print to stderr, fail only under --strict.
			if res.HasWarnings() {
				printWarnings(errw, res)
				if strict {
					return fmt.Errorf("validation failed: %d warning(s) with --strict", len(res.Warnings))
				}
				fmt.Fprintln(out, ui.Success(fmt.Sprintf("%s is valid (with %d warning(s))", dir, len(res.Warnings))))
				return nil
			}

			fmt.Fprintln(out, ui.Success(fmt.Sprintf("%s is valid", dir)))
			return nil
		},
	}
	cmd.Flags().BoolVar(&strict, "strict", false, "treat warnings as failures (non-zero exit)")
	cmd.Flags().BoolVar(&jsonOut, "json", false, "emit the validation result as JSON (scriptable)")
	cmd.Flags().BoolVar(&fullBuild, "build", false, "also run the platform's full install and buildCommand, in a temp copy of the bundle")
	cmd.Flags().BoolVar(&skipBuildCheck, "skip-build-check", false, "skip the build check (the lockfile/install check; the server still verifies the build)")
	cmd.MarkFlagsMutuallyExclusive("build", "skip-build-check")
	return cmd
}

// issues renders findings as the `--json` objects README promises: `field` plus
// `message`, on EVERY finding.
//
// 🔴 The field is READ OFF the finding, never re-derived from the message. It
// used to be recovered by string-parsing a schema-style "<path>: <reason>"
// prefix, which worked for schema errors and produced `field: null` for every
// ported semantic check — the prose ones, i.e. the findings a local pre-check
// exists for (issue #225). Do not reintroduce a parser here: a new check that
// emits prose would silently go back to null, with nothing failing.
//
// The empty-field fallback is defence in depth for the README's "every finding
// carries a field" promise, not a working path — `TestFindingsAreConstructedWithAField`
// rejects an empty field at the construction site, and
// `TestEveryCheckEmitsAField` drives the checks and asserts it end to end. If it
// ever fires, the finding is at least grouped somewhere honest instead of null.
func issues(fs []validate.Finding) []map[string]string {
	out := make([]map[string]string, 0, len(fs))
	for _, f := range fs {
		field := f.Field
		if field == "" {
			field = validate.FieldDocument
		}
		out = append(out, map[string]string{"field": field, "message": f.Message})
	}
	return out
}

func printWarnings(w io.Writer, res validate.Result) {
	if !res.HasWarnings() {
		return
	}
	fmt.Fprintln(w, ui.For(w).Warn(fmt.Sprintf("%d warning(s):", len(res.Warnings))))
	for _, warn := range res.Warnings {
		printFinding(w, warn.Message)
	}
}
