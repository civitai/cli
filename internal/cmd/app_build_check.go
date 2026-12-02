package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/civitai/cli/internal/buildcheck"
	"github.com/civitai/cli/internal/manifest"
	"github.com/civitai/cli/internal/ui"
	"github.com/civitai/cli/internal/validate"
	"github.com/spf13/cobra"
)

// runBuildCheckFn is the seam `app validate` and `app submit` call. Tests
// replace it (see app_build_check_test.go); production runs the real package
// manager through internal/buildcheck.
var runBuildCheckFn = func(ctx context.Context, dir string, m *manifest.Manifest, mode buildcheck.Mode) buildcheck.Result {
	return buildcheck.Check(ctx, dir, m.BuildCommand, m.OutputDir, buildcheck.Options{Mode: mode})
}

const skipBuildCheckFlag = "--skip-build-check"

// buildCheck runs the pre-submit build check for dir and prints its verdict:
// a pass to out, a skip as a warning to errw, a failure (with the tool's own
// error lines) to errw, and nothing when there is nothing to check (a static
// app). It returns the result so the caller decides what a
// failure means for its exit code.
func buildCheck(cmd *cobra.Command, dir string, m *manifest.Manifest, full bool) buildcheck.Result {
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	mode := buildcheck.Quick
	if full {
		mode = buildcheck.Full
	}
	errw := cmd.ErrOrStderr()
	if full {
		fmt.Fprintln(errw, "Running the platform's install and build in a temp copy of the bundle (this can take a few minutes)…")
	}
	// An interrupt or a supervisor's SIGTERM cancels the check, so its child
	// process group is killed and its temp copy removed, and then this
	// process exits as interrupted rather than reporting a verdict.
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	r := runBuildCheckFn(sigCtx, dir, m, mode)
	interrupted := sigCtx.Err() != nil && ctx.Err() == nil
	stop()
	if interrupted {
		fmt.Fprintln(errw, "build check interrupted")
		os.Exit(130)
	}
	switch r.Status {
	case buildcheck.Passed:
		fmt.Fprintln(cmd.OutOrStdout(), ui.Success("build check: "+r.Message))
	case buildcheck.Skipped:
		fmt.Fprintln(errw, ui.For(errw).Warn("build check skipped: "+r.Message))
		printToolLines(errw, r.Lines)
	case buildcheck.Failed:
		fmt.Fprintln(errw, ui.For(errw).ErrorMsg("build check failed:"))
		printToolLines(errw, r.Lines)
		printFinding(errw, r.Message)
	}
	return r
}

// printToolLines quotes a tool's own output lines, indented, under a verdict.
// They come from a local process, are already stripped of escapes and
// control characters by buildcheck, and are printed verbatim.
func printToolLines(w io.Writer, lines []string) {
	for _, l := range lines {
		fmt.Fprintln(w, "    | "+l)
	}
}

// buildCheckJSON is the `buildCheck` object `app validate --json` emits.
func buildCheckJSON(r buildcheck.Result) map[string]any {
	lines := r.Lines
	if lines == nil {
		lines = []string{}
	}
	return map[string]any{
		"status":  r.Status.String(),
		"manager": r.Manager,
		"command": r.Command,
		"message": r.Message,
		"lines":   lines,
	}
}

// buildCheckIssue renders a failed check as a `--json` error object, grouped
// on the same field the lockfile findings use: it is about the project's
// files, not a manifest key.
func buildCheckIssue(r buildcheck.Result) map[string]string {
	return map[string]string{"field": validate.FieldProject, "message": "build check failed: " + r.Message}
}

// submitBuildCheckOpts carries `app submit`'s two build-check flags.
type submitBuildCheckOpts struct {
	skip bool // --skip-build-check
	full bool // --build
}

// submitBuildCheck is `app submit`'s gate: a Failed check refuses the submit,
// a Skipped one has already printed its warning, and --skip-build-check says
// out loud that the check did not run.
func submitBuildCheck(cmd *cobra.Command, dir string, m *manifest.Manifest, o submitBuildCheckOpts) error {
	if o.skip {
		errw := cmd.ErrOrStderr()
		fmt.Fprintln(errw, ui.For(errw).Warn("build check skipped ("+skipBuildCheckFlag+"): this bundle has not been install- or build-checked here — the server still builds it and reports a failure."))
		return nil
	}
	if r := buildCheck(cmd, dir, m, o.full); r.Status == buildcheck.Failed {
		return fmt.Errorf("refusing to submit: the build check failed (above), so the platform build would fail on this bundle — fix it and submit again, or pass %s to submit anyway (the server still builds it and will report the failure)", skipBuildCheckFlag)
	}
	return nil
}
