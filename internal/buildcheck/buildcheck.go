// Package buildcheck runs the platform build recipe's INSTALL step — and, in
// Full mode, its build — locally, against a throwaway copy of the exact bundle
// `civitai app submit` uploads, so an app whose build will fail is stopped
// before it is submitted.
//
// WHY. internal/validate's lockfile check proves a lockfile is PRESENT and is
// a lockfile; it cannot prove the lockfile matches package.json without
// running the package manager. The platform build installs strictly from the
// lockfile (`npm ci`, `pnpm install --frozen-lockfile`, a frozen yarn install),
// so an out-of-sync lockfile — e.g. one missing peers a newer bundler pulls in —
// passes every static check and then fails the server build.
//
// WHAT RUNS. The package manager is the recipe's (validate.PackageManagerFor on
// buildCommand: its first word; npm otherwise). Quick mode runs the cheapest
// command that applies the install's lockfile check without installing:
//
//	npm   npm ci --dry-run --ignore-scripts --no-audit --no-fund
//	pnpm  pnpm install --frozen-lockfile --lockfile-only --ignore-scripts
//	yarn  the recipe's own install (yarn has no resolve-only mode that keeps
//	      the frozen/immutable check): yarn 1 `yarn install --frozen-lockfile
//	      --ignore-scripts`, yarn 2+ `YARN_ENABLE_SCRIPTS=false yarn install
//	      --immutable`
//
// Full mode runs the recipe's real install (`npm ci --ignore-scripts`, the pnpm
// and yarn commands above without --lockfile-only), then the resolved
// buildCommand (`npx vite build` for the bare `vite build` form), then checks
// the output directory holds an index.html — the recipe's last gate.
//
// It runs in a temp directory holding the extracted pkgzip bundle, never in the
// author's tree: the server builds the bundle, not the working tree, and an
// install must not touch the author's node_modules.
//
// WHAT IT DOES NOT CLAIM. It is a pre-check. The server builds again and is the
// authority; a local node/npm can differ from the builder's. So every state in
// which the check could not run — no package manager on PATH, a network error,
// a timeout — is Skipped (a warning), never Failed: blocking a submit on a gap
// in THIS machine is the expensive direction, and the server gate still holds.
package buildcheck

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/civitai/cli/internal/pkgzip"
	"github.com/civitai/cli/internal/validate"
)

// Mode selects how much of the recipe runs.
type Mode int

const (
	// Quick checks the lockfile against package.json without installing
	// (except for yarn; see the package comment).
	Quick Mode = iota
	// Full runs the recipe's install and build in the temp copy.
	Full
)

// Status is the verdict.
type Status int

const (
	// Passed: the step(s) ran and succeeded.
	Passed Status = iota
	// Failed: the recipe's own command failed on this project. Refuse.
	Failed
	// Skipped: the check could not run here. Warn; never refuse.
	Skipped
	// NotApplicable: nothing to check — a static app (no package.json) or a
	// buildCommand validate already rejects. Print nothing.
	NotApplicable
)

func (s Status) String() string {
	switch s {
	case Passed:
		return "passed"
	case Failed:
		return "failed"
	case NotApplicable:
		return "not-applicable"
	default:
		return "skipped"
	}
}

// Result is what Check found.
type Result struct {
	Status Status
	// Manager is "npm", "pnpm" or "yarn"; "" when skipped before choosing one.
	Manager string
	// Command is the command line that ran last (on Failed: the one that
	// failed), in display form.
	Command string
	// Lines are the tool's own error lines, quoted on Failed and on a Skipped
	// that ran something.
	Lines []string
	// Message is the one-paragraph verdict; on Failed it carries the fix.
	Message string
}

// Runner runs argv in dir with extra env appended to the process
// environment, returning combined output and the error (an *exec.ExitError on
// a non-zero exit). Tests replace it.
type Runner func(ctx context.Context, dir string, env []string, argv []string) ([]byte, error)

// Options configures Check. The zero value is Quick mode against the real
// PATH.
type Options struct {
	Mode     Mode
	Run      Runner
	LookPath func(string) (string, error)
	// Timeout bounds the whole check; 0 means QuickTimeout / FullTimeout.
	Timeout time.Duration
}

const (
	// QuickTimeout bounds Quick mode. npm's dry run on an in-sync lockfile is
	// sub-second and needs no network; an out-of-sync one resolves the missing
	// packages from the registry, and a yarn install is a real install.
	QuickTimeout = 3 * time.Minute
	// FullTimeout bounds Full mode (install + build).
	FullTimeout = 15 * time.Minute
	// maxQuoted caps how many tool lines a verdict quotes.
	maxQuoted = 25
	// maxLineRunes caps each quoted line.
	maxLineRunes = 300
)

// Check runs the check for the project in dir. buildCommand and outputDir are
// the manifest's (either may be empty).
func Check(ctx context.Context, dir, buildCommand, outputDir string, opts Options) Result {
	if opts.Run == nil {
		opts.Run = execRunner
	}
	if opts.LookPath == nil {
		opts.LookPath = exec.LookPath
	}
	if opts.Timeout == 0 {
		opts.Timeout = QuickTimeout
		if opts.Mode == Full {
			opts.Timeout = FullTimeout
		}
	}

	// A static app never installs: the recipe's `if [ -f package.json ]` is
	// false and the bundle is served as-is. Lstat, like validate's
	// regularFileExists and pkgzip: a symlinked package.json is not bundled.
	if info, err := os.Lstat(filepath.Join(dir, "package.json")); err != nil || !info.Mode().IsRegular() {
		return Result{Status: NotApplicable, Message: "no package.json, so the platform build installs and builds nothing (a static app)"}
	}
	build := strings.TrimSpace(buildCommand)
	if !validate.BuildCommandAllowed(build) {
		// validate already reports this as an error; the server rejects it
		// before any build runs.
		return Result{Status: NotApplicable, Message: fmt.Sprintf("buildCommand %q is not one the platform accepts, so no build would run", build)}
	}
	if build == "" {
		build = validate.DefaultBuildCommand
	}
	pm, lockfile, refresh := validate.PackageManagerFor(build)

	// The tool. npm needs node too. pnpm and yarn are provisioned by corepack
	// in the builder (`corepack enable`), which honours package.json's
	// `packageManager`, so corepack is preferred over whatever pnpm/yarn is
	// on PATH: a global yarn 1 refuses a yarn 4 project the builder installs.
	prefix, missing := resolveTool(pm, opts.LookPath)
	if missing != "" {
		return Result{Status: Skipped, Manager: pm, Message: missing +
			" — skipping the local build check. The server still verifies the build after you submit; install " + pm + " to check it here first."}
	}

	ctx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()

	work, cleanup, err := stage(dir)
	if err != nil {
		return Result{Status: Skipped, Manager: pm, Message: "could not copy the bundle to a temp directory (" + err.Error() + ") — skipping the local build check; the server still verifies the build"}
	}
	defer cleanup()

	env := []string{
		"COREPACK_ENABLE_DOWNLOAD_PROMPT=0",
		"npm_config_update_notifier=false",
		"NO_COLOR=1",
		"FORCE_COLOR=0",
	}

	installArgv, installEnv, desc, r := installCommand(ctx, pm, prefix, opts, work, env)
	if r != nil {
		return *r
	}
	if opts.Mode == Quick && pm != "yarn" {
		installArgv = quickVariant(pm, installArgv)
	}
	display := strings.Join(append(append([]string{}, installEnv...), stripPrefix(installArgv, prefix, pm)...), " ")
	out, err := opts.Run(ctx, work, append(env, installEnv...), installArgv)
	if err != nil {
		res := classify(ctx, err, out, pm, display, opts.Timeout)
		if res.Status == Failed {
			res.Message = installFailure(pm, lockfile, refresh, display, out, desc)
		}
		return res
	}
	if opts.Mode == Quick {
		return Result{Status: Passed, Manager: pm, Command: display,
			Message: fmt.Sprintf("%s matches package.json (`%s` passed)", lockfile, display)}
	}

	// Full: the recipe strips the server-stamped iframe.src before the
	// tenant build (a defineBlock plugin rejects it), then builds.
	if err := stripIframeSrc(filepath.Join(work, "block.manifest.json")); err != nil {
		return Result{Status: Skipped, Manager: pm, Message: "could not prepare block.manifest.json for the build (" + err.Error() + ") — skipping; the server still verifies the build"}
	}
	buildArgv := strings.Fields(build)
	if buildArgv[0] == "vite" {
		buildArgv = append([]string{"npx"}, buildArgv...)
	}
	buildDisplay := strings.Join(buildArgv, " ")
	if (buildArgv[0] == "pnpm" || buildArgv[0] == "yarn") && len(prefix) > 0 {
		buildArgv = append(append([]string{}, prefix...), buildArgv[1:]...)
	} else if p, err := opts.LookPath(buildArgv[0]); err == nil {
		buildArgv[0] = p
	}
	out, err = opts.Run(ctx, work, env, buildArgv)
	if err != nil {
		res := classify(ctx, err, out, pm, buildDisplay, opts.Timeout)
		if res.Status == Failed {
			res.Message = fmt.Sprintf("the platform build runs `%s` after `%s`, and it failed on this project. Fix the error above; `%s && %s` in a clean checkout reproduces it.",
				buildDisplay, display, display, buildDisplay)
		}
		return res
	}

	// The recipe's output gate: outputDir if set, else dist/, else build/,
	// and the result must hold an index.html.
	outDir := strings.TrimSpace(outputDir)
	if outDir == "" {
		for _, d := range []string{"dist", "build"} {
			if isDir(filepath.Join(work, d)) {
				outDir = d
				break
			}
		}
		if outDir == "" {
			return Result{Status: Failed, Manager: pm, Command: buildDisplay,
				Message: fmt.Sprintf("`%s` succeeded but produced no dist/ or build/ directory, and the manifest sets no outputDir — the platform build fails here. Set \"outputDir\" to where your build writes.", buildDisplay)}
		}
	} else if !isDir(filepath.Join(work, outDir)) {
		return Result{Status: Failed, Manager: pm, Command: buildDisplay,
			Message: fmt.Sprintf("`%s` succeeded but did not produce the manifest's outputDir %q — the platform build fails here", buildDisplay, outDir)}
	}
	if info, err := os.Stat(filepath.Join(work, outDir, "index.html")); err != nil || !info.Mode().IsRegular() {
		return Result{Status: Failed, Manager: pm, Command: buildDisplay,
			Message: fmt.Sprintf("`%s` succeeded but %s/index.html does not exist — the platform build fails with \"no index.html in build output\"", buildDisplay, outDir)}
	}
	return Result{Status: Passed, Manager: pm, Command: display + " && " + buildDisplay,
		Message: fmt.Sprintf("`%s` and `%s` succeeded and %s/index.html was produced", display, buildDisplay, outDir)}
}

// resolveTool returns the argv prefix that runs pm, or a sentence naming
// what is missing.
func resolveTool(pm string, look func(string) (string, error)) (prefix []string, missing string) {
	if _, err := look("node"); err != nil {
		return nil, "node is not installed (or not on PATH)"
	}
	if pm != "npm" {
		if p, err := look("corepack"); err == nil {
			return []string{p, pm}, ""
		}
		if p, err := look(pm); err == nil {
			return []string{p}, ""
		}
		return nil, pm + " is not installed (or not on PATH), and neither is corepack"
	}
	if p, err := look(pm); err == nil {
		return []string{p}, ""
	}
	return nil, "npm is not installed (or not on PATH)"
}

// installCommand returns the recipe's install for pm: argv, extra env, and a
// short description for messages. For yarn it asks the tool its version, as
// the recipe does; a failure there is returned as a Result.
func installCommand(ctx context.Context, pm string, prefix []string, opts Options, work string, env []string) (argv, extraEnv []string, desc string, r *Result) {
	cmd := func(args ...string) []string { return append(append([]string{}, prefix...), args...) }
	switch pm {
	case "pnpm":
		return cmd("install", "--frozen-lockfile", "--ignore-scripts"), nil, "frozen-lockfile install", nil
	case "yarn":
		out, err := opts.Run(ctx, work, env, cmd("--version"))
		v := strings.TrimSpace(string(out))
		if err != nil || v == "" {
			return nil, nil, "", &Result{Status: Skipped, Manager: pm, Command: "yarn --version", Lines: quoteLines(out),
				Message: "could not ask yarn for its version here — skipping the local build check; the server still verifies the build"}
		}
		// Last line: corepack may print a download notice first.
		lines := strings.Split(v, "\n")
		v = strings.TrimSpace(lines[len(lines)-1])
		if strings.HasPrefix(v, "1.") {
			return cmd("install", "--frozen-lockfile", "--ignore-scripts", "--non-interactive"), nil, "frozen-lockfile install", nil
		}
		return cmd("install", "--immutable"), []string{"YARN_ENABLE_SCRIPTS=false"}, "immutable install", nil
	default:
		return cmd("ci", "--ignore-scripts", "--no-audit", "--no-fund"), nil, "clean install", nil
	}
}

// quickVariant turns the recipe's install into its no-install form.
func quickVariant(pm string, argv []string) []string {
	out := append([]string{}, argv...)
	switch pm {
	case "pnpm":
		return append(out, "--lockfile-only")
	default: // npm
		// npm ci --dry-run: loads the lockfile, compares it with package.json
		// (the EUSAGE "in sync" check), installs nothing. Measured: no network
		// on an in-sync lockfile, node_modules untouched.
		for i, a := range out {
			if a == "ci" {
				return append(append(append([]string{}, out[:i+1]...), "--dry-run"), out[i+1:]...)
			}
		}
		return out
	}
}

// stripPrefix renders argv for display with the resolved tool path replaced
// by its plain name ("npm", "pnpm", "yarn").
func stripPrefix(argv, prefix []string, pm string) []string {
	if len(prefix) == 0 || len(argv) < len(prefix) {
		return argv
	}
	return append([]string{pm}, argv[len(prefix):]...)
}

// networkRe matches a failure that is about reaching a registry, not about
// the project: the server's build has its own network, so it says nothing
// about whether the app builds there.
var networkRe = regexp.MustCompile(`\b(ENOTFOUND|ECONNREFUSED|ECONNRESET|ETIMEDOUT|EAI_AGAIN|ENETUNREACH|EHOSTUNREACH|ERR_SOCKET_TIMEOUT|ERR_PNPM_META_FETCH_FAIL)\b|getaddrinfo`)

// classify turns a failed run into a Result. Failed's Message is filled by
// the caller.
func classify(ctx context.Context, err error, out []byte, pm, display string, timeout time.Duration) Result {
	lines := quoteLines(out)
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return Result{Status: Skipped, Manager: pm, Command: display, Lines: lines,
			Message: fmt.Sprintf("`%s` did not finish within %s — skipping the local build check; the server still verifies the build", display, timeout)}
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return Result{Status: Skipped, Manager: pm, Command: display, Lines: lines,
			Message: fmt.Sprintf("`%s` was interrupted — the local build check did not finish", display)}
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		// It never ran (or was killed): about this machine, not the app.
		return Result{Status: Skipped, Manager: pm, Command: display, Lines: lines,
			Message: fmt.Sprintf("could not run `%s` (%v) — skipping the local build check; the server still verifies the build", display, err)}
	}
	if networkRe.Match(out) {
		return Result{Status: Skipped, Manager: pm, Command: display, Lines: lines,
			Message: fmt.Sprintf("`%s` could not reach the package registry from here — skipping the local build check; the server still verifies the build", display)}
	}
	return Result{Status: Failed, Manager: pm, Command: display, Lines: lines}
}

// outOfSyncRe matches each tool's own "the lockfile does not match
// package.json" error.
var outOfSyncRe = regexp.MustCompile(`are in sync|ERR_PNPM_OUTDATED_LOCKFILE|lockfile needs to be updated|YN0028|lockfile would have been modified`)

func installFailure(pm, lockfile, refresh, display string, out []byte, desc string) string {
	if outOfSyncRe.Match(out) {
		return fmt.Sprintf("%s does not match package.json, so the platform build's %s (`%s`) will refuse it. Run `%s`, commit the %s it writes, and try again.",
			lockfile, desc, recipeDisplay(display), refresh, lockfile)
	}
	return fmt.Sprintf("`%s` failed on this project, and the platform build runs the same %s, so it would fail there too. Fix the error above; if it is about the lockfile, run `%s` and commit the %s it writes.",
		display, desc, refresh, lockfile)
}

// recipeDisplay is the quick check's command as the platform build runs it:
// without the flags that make it a check rather than an install.
func recipeDisplay(display string) string {
	return strings.NewReplacer(" --dry-run", "", " --lockfile-only", "").Replace(display)
}

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

// quoteLines picks the tool's error lines out of its output: npm's
// `npm error` lines up to its usage text, otherwise the last lines printed.
// ANSI escapes and control characters are removed, lines are capped.
func quoteLines(out []byte) []string {
	text := ansiRe.ReplaceAllString(string(out), "")
	var all []string
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimRightFunc(clean(l), unicode.IsSpace)
		all = append(all, l)
	}

	var picked []string
	npmStyle := false
	for _, l := range all {
		body, ok := cutAny(l, "npm error", "npm ERR!")
		if !ok {
			continue
		}
		npmStyle = true
		body = strings.TrimSpace(body)
		if body == "Clean install a project" || strings.HasPrefix(body, "Usage:") {
			break
		}
		if body == "" || strings.HasPrefix(body, "A complete log of this run") {
			continue
		}
		picked = append(picked, body)
	}
	if !npmStyle {
		for _, l := range all {
			if strings.TrimSpace(l) != "" {
				picked = append(picked, l)
			}
		}
		if len(picked) > maxQuoted {
			picked = picked[len(picked)-maxQuoted:]
		}
	}

	// Drop exact repeats (npm prints some Missing: lines twice), keep order.
	seen := map[string]bool{}
	var res []string
	for _, l := range picked {
		if seen[l] {
			continue
		}
		seen[l] = true
		if r := []rune(l); len(r) > maxLineRunes {
			l = string(r[:maxLineRunes]) + "…"
		}
		res = append(res, l)
		if len(res) == maxQuoted {
			break
		}
	}
	return res
}

func cutAny(s string, prefixes ...string) (string, bool) {
	for _, p := range prefixes {
		if rest, ok := strings.CutPrefix(s, p); ok {
			return rest, true
		}
	}
	return "", false
}

// clean removes control characters other than tab.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\t' {
			return r
		}
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// stage extracts the pkgzip bundle of dir into a new temp directory.
func stage(dir string) (string, func(), error) {
	pkg, err := pkgzip.Build(dir)
	if err != nil {
		return "", nil, err
	}
	work, err := os.MkdirTemp("", "civitai-buildcheck-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { _ = os.RemoveAll(work) }
	if err := extract(pkg.Zip, work); err != nil {
		cleanup()
		return "", nil, err
	}
	return work, cleanup, nil
}

func extract(zipBytes []byte, dst string) error {
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		return err
	}
	for _, f := range zr.File {
		name := filepath.FromSlash(f.Name)
		if !filepath.IsLocal(name) {
			return fmt.Errorf("bundle entry %q escapes the directory", f.Name)
		}
		target := filepath.Join(dst, name)
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if f.Mode()&0o111 != 0 {
			mode = 0o755
		}
		w, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			rc.Close()
			return err
		}
		_, err = io.Copy(w, rc)
		rc.Close()
		if cerr := w.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// stripIframeSrc deletes iframe.src from the staged manifest, as the recipe
// does before the tenant build. Absent manifest or key: no-op.
func stripIframeSrc(path string) error {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil // validate owns manifest errors; build with it as-is
	}
	rawIframe, ok := m["iframe"]
	if !ok {
		return nil
	}
	var iframe map[string]json.RawMessage
	if err := json.Unmarshal(rawIframe, &iframe); err != nil {
		return nil
	}
	if _, ok := iframe["src"]; !ok {
		return nil
	}
	delete(iframe, "src")
	nb, err := json.Marshal(iframe)
	if err != nil {
		return err
	}
	m["iframe"] = nb
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o644)
}

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// maxOutput keeps the TAIL of a command's output; errors print last.
const maxOutput = 256 << 10

type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > maxOutput {
		t.b = append([]byte(nil), t.b[len(t.b)-maxOutput:]...)
	}
	return len(p), nil
}

func execRunner(ctx context.Context, dir string, env []string, argv []string) ([]byte, error) {
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.Dir = dir
	c.Env = append(os.Environ(), env...)
	c.Stdin = nil
	var buf tailBuffer
	c.Stdout = &buf
	c.Stderr = &buf
	// On timeout or interrupt, kill the WHOLE process group: `npm run build`
	// starts the bundler as a grandchild, which CommandContext's default
	// (kill the direct child) leaves running.
	setProcessGroup(c)
	// A killed npm can leave children holding the pipes; don't wait forever.
	c.WaitDelay = 5 * time.Second
	err := c.Run()
	return buf.b, err
}
