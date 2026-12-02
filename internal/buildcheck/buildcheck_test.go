package buildcheck

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// emnapiOutOfSync is npm's output for the case that motivated this package: a
// package-lock.json missing two peers a vite 8 / rolldown upgrade pulled in.
// The error text is npm's own (npm 10 and 11 print the same EUSAGE block for
// `npm ci` and `npm ci --dry-run`); the package names and versions are the
// ones the real lockfile was missing.
const emnapiOutOfSync = `npm error code EUSAGE
npm error
npm error ` + "`npm ci`" + ` can only install packages when your package.json and package-lock.json or npm-shrinkwrap.json are in sync. Please update your lock file with ` + "`npm install`" + ` before continuing.
npm error
npm error Missing: @emnapi/core@2.0.0-beta.2 from lock file
npm error Missing: @emnapi/runtime@2.0.0-beta.2 from lock file
npm error Missing: @emnapi/core@2.0.0-beta.2 from lock file
npm error
npm error Clean install a project
npm error
npm error Usage:
npm error npm ci
npm error
npm error Options:
npm error [--install-strategy <hoisted|nested|shallow|linked>] [--legacy-bundling]
npm error A complete log of this run can be found in: /home/u/.npm/_logs/x-debug-0.log
`

// project writes a minimal packageable project: a manifest (pkgzip needs one),
// package.json and the given extra files.
func project(t *testing.T, buildCommand string, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	man := `{"blockId":"fixture-app","name":"Fixture","version":"0.1.0"`
	if buildCommand != "" {
		man += `,"buildCommand":"` + buildCommand + `","outputDir":"dist"`
	}
	man += "}\n"
	all := map[string]string{"block.manifest.json": man, "package.json": `{"name":"fixture-app","version":"0.1.0","private":true}` + "\n"}
	for k, v := range files {
		all[k] = v
	}
	for name, body := range all {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// fakeTools resolves every name to /bin/<name> except those listed missing.
func fakeTools(missing ...string) func(string) (string, error) {
	return func(name string) (string, error) {
		for _, m := range missing {
			if m == name {
				return "", exec.ErrNotFound
			}
		}
		return "/bin/" + name, nil
	}
}

type call struct {
	dir  string
	env  []string
	argv []string
}

// recorder answers each call with the next scripted reply.
type recorder struct {
	calls   []call
	replies []reply
}

type reply struct {
	out  string
	fail bool // a non-zero exit
	err  error
}

func (r *recorder) run(_ context.Context, dir string, env, argv []string) ([]byte, error) {
	r.calls = append(r.calls, call{dir, env, append([]string{}, argv...)})
	if len(r.replies) == 0 {
		return nil, nil
	}
	rep := r.replies[0]
	r.replies = r.replies[1:]
	if rep.err != nil {
		return []byte(rep.out), rep.err
	}
	if rep.fail {
		return []byte(rep.out), exitError(nil)
	}
	return []byte(rep.out), nil
}

// exitError produces a real *exec.ExitError (exit status 1).
func exitError(_ *testing.T) error {
	err := exec.Command("sh", "-c", "exit 1").Run()
	if err == nil {
		panic("sh -c 'exit 1' succeeded")
	}
	return err
}

func TestQuickNpmOutOfSyncFailsQuotingNpmAndNamingTheFix(t *testing.T) {
	dir := project(t, "npm run build", map[string]string{"package-lock.json": `{"lockfileVersion":3}`})
	rec := &recorder{replies: []reply{{out: emnapiOutOfSync, fail: true}}}

	r := Check(context.Background(), dir, "npm run build", "dist", Options{Run: rec.run, LookPath: fakeTools()})

	if r.Status != Failed {
		t.Fatalf("status = %v, want failed: %+v", r.Status, r)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("calls = %d, want exactly the one install check", len(rec.calls))
	}
	wantArgv := []string{"/bin/npm", "ci", "--dry-run", "--ignore-scripts", "--no-audit", "--no-fund"}
	if !reflect.DeepEqual(rec.calls[0].argv, wantArgv) {
		t.Errorf("argv = %q, want %q", rec.calls[0].argv, wantArgv)
	}
	if rec.calls[0].dir == dir {
		t.Error("the check must run in a temp copy of the bundle, never in the author's tree")
	}
	wantLines := []string{
		"code EUSAGE",
		"`npm ci` can only install packages when your package.json and package-lock.json or npm-shrinkwrap.json are in sync. Please update your lock file with `npm install` before continuing.",
		"Missing: @emnapi/core@2.0.0-beta.2 from lock file",
		"Missing: @emnapi/runtime@2.0.0-beta.2 from lock file",
	}
	if !reflect.DeepEqual(r.Lines, wantLines) {
		t.Errorf("quoted lines =\n%q\nwant\n%q", r.Lines, wantLines)
	}
	const wantMsg = "package-lock.json does not match package.json, so the platform build's clean install (`npm ci --ignore-scripts --no-audit --no-fund`) will refuse it. Run `npm install`, commit the package-lock.json it writes, and try again."
	if r.Message != wantMsg {
		t.Errorf("message =\n%s\nwant\n%s", r.Message, wantMsg)
	}
	if r.Command != "npm ci --dry-run --ignore-scripts --no-audit --no-fund" {
		t.Errorf("command = %q", r.Command)
	}
}

func TestQuickNpmInSyncPasses(t *testing.T) {
	dir := project(t, "", map[string]string{"package-lock.json": `{"lockfileVersion":3}`})
	rec := &recorder{replies: []reply{{out: "up to date in 120ms\n"}}}
	r := Check(context.Background(), dir, "", "", Options{Run: rec.run, LookPath: fakeTools()})
	if r.Status != Passed {
		t.Fatalf("status = %v: %+v", r.Status, r)
	}
	// An omitted buildCommand is the recipe's `npm run build`: npm.
	if r.Manager != "npm" || rec.calls[0].argv[1] != "ci" {
		t.Errorf("manager %q argv %q", r.Manager, rec.calls[0].argv)
	}
}

func TestStaticAppIsNotApplicableAndRunsNothing(t *testing.T) {
	dir := project(t, "", nil)
	if err := os.Remove(filepath.Join(dir, "package.json")); err != nil {
		t.Fatal(err)
	}
	rec := &recorder{}
	r := Check(context.Background(), dir, "", "", Options{Run: rec.run, LookPath: fakeTools()})
	if r.Status != NotApplicable || len(rec.calls) != 0 {
		t.Fatalf("status %v, calls %d", r.Status, len(rec.calls))
	}
}

func TestMissingToolsSkipWithoutRunning(t *testing.T) {
	for _, tc := range []struct {
		name, build string
		missing     []string
		want        string
	}{
		{"no node", "npm run build", []string{"node"}, "node is not installed"},
		{"no npm", "npm run build", []string{"npm"}, "npm is not installed"},
		{"no pnpm and no corepack", "pnpm run build", []string{"pnpm", "corepack"}, "pnpm is not installed (or not on PATH), and neither is corepack"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := project(t, tc.build, nil)
			rec := &recorder{}
			r := Check(context.Background(), dir, tc.build, "dist", Options{Run: rec.run, LookPath: fakeTools(tc.missing...)})
			if r.Status != Skipped {
				t.Fatalf("status = %v, want skipped", r.Status)
			}
			if !strings.Contains(r.Message, tc.want) || !strings.Contains(r.Message, "server still verifies") {
				t.Errorf("message = %q", r.Message)
			}
			if len(rec.calls) != 0 {
				t.Errorf("ran %d command(s) with the tool missing", len(rec.calls))
			}
		})
	}
}

func TestRegistryUnreachableIsSkippedNotFailed(t *testing.T) {
	dir := project(t, "npm run build", nil)
	out := "npm error code ECONNREFUSED\nnpm error FetchError: request to http://127.0.0.1:9/postcss failed, reason: connect ECONNREFUSED 127.0.0.1:9\n"
	rec := &recorder{replies: []reply{{out: out, fail: true}}}
	r := Check(context.Background(), dir, "npm run build", "dist", Options{Run: rec.run, LookPath: fakeTools()})
	if r.Status != Skipped || !strings.Contains(r.Message, "could not reach the package registry") {
		t.Fatalf("%+v", r)
	}
}

func TestUnrecognisedInstallFailureStillFails(t *testing.T) {
	dir := project(t, "npm run build", nil)
	out := "npm error code E404\nnpm error 404 Not Found - GET https://registry.npmjs.org/not-a-real-pkg-xyz\n"
	rec := &recorder{replies: []reply{{out: out, fail: true}}}
	r := Check(context.Background(), dir, "npm run build", "dist", Options{Run: rec.run, LookPath: fakeTools()})
	if r.Status != Failed {
		t.Fatalf("an E404 is the app's dependency, not this machine: %+v", r)
	}
	if !strings.Contains(r.Message, "run `npm install` and commit the package-lock.json") {
		t.Errorf("message = %q", r.Message)
	}
}

func TestToolThatNeverRanIsSkipped(t *testing.T) {
	dir := project(t, "npm run build", nil)
	rec := &recorder{replies: []reply{{err: errors.New("fork/exec /bin/npm: permission denied")}}}
	r := Check(context.Background(), dir, "npm run build", "dist", Options{Run: rec.run, LookPath: fakeTools()})
	if r.Status != Skipped {
		t.Fatalf("%+v", r)
	}
}

func TestTimeoutIsSkipped(t *testing.T) {
	dir := project(t, "npm run build", nil)
	slow := func(ctx context.Context, _ string, _, _ []string) ([]byte, error) {
		<-ctx.Done()
		return nil, exitError(t)
	}
	r := Check(context.Background(), dir, "npm run build", "dist", Options{Run: slow, LookPath: fakeTools(), Timeout: 20 * time.Millisecond})
	if r.Status != Skipped || !strings.Contains(r.Message, "did not finish within") {
		t.Fatalf("%+v", r)
	}
}

func TestPnpmCommands(t *testing.T) {
	dir := project(t, "pnpm run build", map[string]string{"pnpm-lock.yaml": "lockfileVersion: '9.0'\n"})

	// corepack first, as the builder provisions pnpm (`corepack enable`),
	// even with a pnpm on PATH.
	rec := &recorder{}
	Check(context.Background(), dir, "pnpm run build", "dist", Options{Run: rec.run, LookPath: fakeTools()})
	want := []string{"/bin/corepack", "pnpm", "install", "--frozen-lockfile", "--ignore-scripts", "--lockfile-only"}
	if !reflect.DeepEqual(rec.calls[0].argv, want) {
		t.Errorf("quick pnpm argv = %q, want %q", rec.calls[0].argv, want)
	}

	// No corepack: the pnpm on PATH.
	rec = &recorder{}
	Check(context.Background(), dir, "pnpm run build", "dist", Options{Run: rec.run, LookPath: fakeTools("corepack")})
	want = []string{"/bin/pnpm", "install", "--frozen-lockfile", "--ignore-scripts", "--lockfile-only"}
	if !reflect.DeepEqual(rec.calls[0].argv, want) {
		t.Errorf("plain pnpm argv = %q, want %q", rec.calls[0].argv, want)
	}

	out := "Error: ERR_PNPM_OUTDATED_LOCKFILE\n  × installing dependencies\n  ╰─▶ Cannot install with \"frozen-lockfile\" because pnpm-lock.yaml is not up\n      to date with package.json.\n"
	rec = &recorder{replies: []reply{{out: out, fail: true}}}
	r := Check(context.Background(), dir, "pnpm run build", "dist", Options{Run: rec.run, LookPath: fakeTools()})
	if r.Status != Failed || !strings.Contains(r.Message, "Run `pnpm install`, commit the pnpm-lock.yaml") {
		t.Fatalf("%+v", r)
	}
	// The recipe's command, not the check's: no --lockfile-only.
	if !strings.Contains(r.Message, "(`pnpm install --frozen-lockfile --ignore-scripts`)") {
		t.Errorf("message names the wrong command: %s", r.Message)
	}
	if len(r.Lines) == 0 || r.Lines[0] != "Error: ERR_PNPM_OUTDATED_LOCKFILE" {
		t.Errorf("lines = %q", r.Lines)
	}
}

func TestYarnFollowsTheRecipesVersionDispatch(t *testing.T) {
	dir := project(t, "yarn run build", map[string]string{"yarn.lock": "# yarn lockfile v1\n"})
	for _, tc := range []struct {
		version string
		argv    []string
		env     []string
	}{
		{"1.22.22\n", []string{"/bin/corepack", "yarn", "install", "--frozen-lockfile", "--ignore-scripts", "--non-interactive"}, nil},
		{"4.5.0\n", []string{"/bin/corepack", "yarn", "install", "--immutable"}, []string{"YARN_ENABLE_SCRIPTS=false"}},
	} {
		rec := &recorder{replies: []reply{{out: tc.version}, {out: ""}}}
		r := Check(context.Background(), dir, "yarn run build", "dist", Options{Run: rec.run, LookPath: fakeTools()})
		if r.Status != Passed || len(rec.calls) != 2 {
			t.Fatalf("yarn %s: %+v, %d calls", tc.version, r, len(rec.calls))
		}
		if got := rec.calls[0].argv; !reflect.DeepEqual(got, []string{"/bin/corepack", "yarn", "--version"}) {
			t.Errorf("version probe = %q", got)
		}
		if !reflect.DeepEqual(rec.calls[1].argv, tc.argv) {
			t.Errorf("yarn %s argv = %q, want %q", tc.version, rec.calls[1].argv, tc.argv)
		}
		for _, e := range tc.env {
			if !contains(rec.calls[1].env, e) {
				t.Errorf("yarn %s env missing %q: %q", tc.version, e, rec.calls[1].env)
			}
		}
	}
}

func contains(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// Full mode: the recipe's real install, then the build, in the temp copy.
func TestFullModeRunsInstallThenBuildAndChecksIndexHTML(t *testing.T) {
	dir := project(t, "vite build", nil)
	var calls [][]string
	run := func(_ context.Context, work string, _, argv []string) ([]byte, error) {
		calls = append(calls, argv)
		if len(calls) == 2 { // the build: produce what vite would
			if err := os.MkdirAll(filepath.Join(work, "dist"), 0o755); err != nil {
				return nil, err
			}
			return nil, os.WriteFile(filepath.Join(work, "dist", "index.html"), []byte("<!doctype html>"), 0o644)
		}
		return nil, nil
	}
	r := Check(context.Background(), dir, "vite build", "dist", Options{Mode: Full, Run: run, LookPath: fakeTools()})
	if r.Status != Passed {
		t.Fatalf("%+v", r)
	}
	if want := []string{"/bin/npm", "ci", "--ignore-scripts", "--no-audit", "--no-fund"}; !reflect.DeepEqual(calls[0], want) {
		t.Errorf("install argv = %q, want %q", calls[0], want)
	}
	// The recipe runs the bare `vite build` form as `npx vite build`.
	if want := []string{"/bin/npx", "vite", "build"}; !reflect.DeepEqual(calls[1], want) {
		t.Errorf("build argv = %q, want %q", calls[1], want)
	}
	if _, err := os.Stat(filepath.Join(dir, "dist")); err == nil {
		t.Error("the build wrote into the author's tree")
	}
}

func TestFullModeFailsWithoutIndexHTML(t *testing.T) {
	dir := project(t, "npm run build", nil)
	run := func(_ context.Context, work string, _, argv []string) ([]byte, error) {
		return nil, os.MkdirAll(filepath.Join(work, "dist"), 0o755)
	}
	r := Check(context.Background(), dir, "npm run build", "dist", Options{Mode: Full, Run: run, LookPath: fakeTools()})
	if r.Status != Failed || !strings.Contains(r.Message, "dist/index.html does not exist") {
		t.Fatalf("%+v", r)
	}
}

func TestFullModeBuildFailureQuotesTheBuild(t *testing.T) {
	dir := project(t, "npm run build", nil)
	rec := &recorder{replies: []reply{{out: ""}, {out: "error during build:\n[vite]: Rollup failed to resolve import \"x\" from \"src/main.ts\".\n", fail: true}}}
	r := Check(context.Background(), dir, "npm run build", "dist", Options{Mode: Full, Run: rec.run, LookPath: fakeTools()})
	if r.Status != Failed || r.Command != "npm run build" {
		t.Fatalf("%+v", r)
	}
	if len(r.Lines) != 2 || !strings.Contains(r.Lines[1], "Rollup failed to resolve import") {
		t.Errorf("lines = %q", r.Lines)
	}
}

func TestFullModeStripsServerStampedIframeSrcBeforeBuilding(t *testing.T) {
	dir := project(t, "", nil)
	man := `{"blockId":"fixture-app","name":"Fixture","version":"0.1.0","iframe":{"src":"https://fixture-app.civit.ai/","minHeight":400}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "block.manifest.json"), []byte(man), 0o644); err != nil {
		t.Fatal(err)
	}
	var seen string
	run := func(_ context.Context, work string, _, argv []string) ([]byte, error) {
		if argv[len(argv)-1] == "build" {
			b, _ := os.ReadFile(filepath.Join(work, "block.manifest.json"))
			seen = string(b)
		}
		return nil, nil
	}
	Check(context.Background(), dir, "", "", Options{Mode: Full, Run: run, LookPath: fakeTools()})
	if strings.Contains(seen, `"src"`) || !strings.Contains(seen, `"minHeight"`) {
		t.Errorf("manifest the build saw:\n%s", seen)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "block.manifest.json")); string(b) != man {
		t.Error("the author's manifest was modified")
	}
}

func TestQuoteLinesStripsEscapesAndCaps(t *testing.T) {
	var b strings.Builder
	for i := 0; i < 40; i++ {
		b.WriteString("\x1b[31mline\x1b[0m \x07")
		b.WriteString(strings.Repeat("x", i))
		b.WriteString("\n")
	}
	got := quoteLines([]byte(b.String()))
	if len(got) != maxQuoted {
		t.Fatalf("len = %d", len(got))
	}
	if got[len(got)-1] != "line "+strings.Repeat("x", 39) {
		t.Errorf("last = %q (want the LAST lines, escapes and BEL removed)", got[len(got)-1])
	}
}

// ---- the real package manager -------------------------------------------

// requireNpm returns when node and npm are on PATH. CI runners have both, so
// there a missing npm is a broken environment, not a reason to pass.
func requireNpm(t *testing.T) {
	t.Helper()
	for _, tool := range []string{"node", "npm"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is not on PATH in CI; this test must run there", tool)
			}
			t.Skipf("%s not on PATH", tool)
		}
	}
}

// localDepProject is an npm project whose only dependency is a local
// `file:` package, so npm needs no registry to decide whether the lockfile is
// in sync.
func localDepProject(t *testing.T, inSync bool) string {
	lock := `{
  "name": "fixture-app",
  "version": "0.1.0",
  "lockfileVersion": 3,
  "requires": true,
  "packages": {
    "": {
      "name": "fixture-app",
      "version": "0.1.0"` + map[bool]string{true: `,
      "dependencies": { "local-dep": "file:./local-dep" }
    },
    "local-dep": { "version": "1.0.0" },
    "node_modules/local-dep": { "resolved": "local-dep", "link": true }
  }
}
`, false: `
    }
  }
}
`}[inSync]
	pkg := `{"name":"fixture-app","version":"0.1.0","private":true,
  "scripts":{"build":"node -e \"require('fs').mkdirSync('dist',{recursive:true});require('fs').writeFileSync('dist/index.html','<!doctype html>')\""},
  "dependencies":{"local-dep":"file:./local-dep"}}
`
	return project(t, "npm run build", map[string]string{
		"package.json":           pkg,
		"package-lock.json":      lock,
		"local-dep/package.json": `{"name":"local-dep","version":"1.0.0"}` + "\n",
	})
}

// The regression case end to end against real npm: a lockfile that is a
// valid lockfile (validate's static check passes it) but is missing a
// dependency package.json declares.
func TestRealNpmOutOfSyncLockfileFails(t *testing.T) {
	requireNpm(t)
	t.Setenv("npm_config_registry", "http://127.0.0.1:9/") // prove no registry is needed
	dir := localDepProject(t, false)
	r := Check(context.Background(), dir, "npm run build", "dist", Options{})
	if r.Status != Failed {
		t.Fatalf("status = %v, want failed: %+v", r.Status, r)
	}
	if !contains(r.Lines, "Missing: local-dep@1.0.0 from lock file") {
		t.Errorf("lines = %q", r.Lines)
	}
	if !strings.Contains(r.Message, "Run `npm install`, commit the package-lock.json it writes") {
		t.Errorf("message = %q", r.Message)
	}
}

func TestRealNpmInSyncPassesAndLeavesTheTreeAlone(t *testing.T) {
	requireNpm(t)
	t.Setenv("npm_config_registry", "http://127.0.0.1:9/")
	dir := localDepProject(t, true)
	r := Check(context.Background(), dir, "npm run build", "dist", Options{})
	if r.Status != Passed {
		t.Fatalf("status = %v: %+v", r.Status, r)
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules")); err == nil {
		t.Error("the quick check created node_modules in the author's tree")
	}
}

func TestRealNpmFullBuildPasses(t *testing.T) {
	requireNpm(t)
	t.Setenv("npm_config_registry", "http://127.0.0.1:9/")
	dir := localDepProject(t, true)
	r := Check(context.Background(), dir, "npm run build", "dist", Options{Mode: Full})
	if r.Status != Passed {
		t.Fatalf("status = %v: %+v", r.Status, r)
	}
	for _, p := range []string{"node_modules", "dist"} {
		if _, err := os.Stat(filepath.Join(dir, p)); err == nil {
			t.Errorf("--build wrote %s into the author's tree", p)
		}
	}
}

// A timeout kills the build's whole process group, grandchildren included,
// and the temp copy is gone when Check returns.
func TestTimeoutKillsTheProcessGroupAndRemovesTheCopy(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := project(t, "npm run build", nil)
	pidFile := filepath.Join(t.TempDir(), "pid")
	var work string
	run := func(ctx context.Context, d string, env, _ []string) ([]byte, error) {
		work = d
		// A grandchild that outlives its parent shell unless the group dies.
		return execRunner(ctx, d, env, []string{"sh", "-c", "sh -c 'echo $$ > " + pidFile + "; exec sleep 30' & wait"})
	}
	start := time.Now()
	r := Check(context.Background(), dir, "npm run build", "dist", Options{Run: run, LookPath: fakeTools(), Timeout: 500 * time.Millisecond})
	if r.Status != Skipped {
		t.Fatalf("%+v", r)
	}
	if time.Since(start) > 10*time.Second {
		t.Errorf("Check took %s: the grandchild held it", time.Since(start))
	}
	if _, err := os.Stat(work); err == nil {
		t.Errorf("temp copy %s survived", work)
	}
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatalf("grandchild never started: %v", err)
	}
	pid := strings.TrimSpace(string(b))
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat("/proc/" + pid); err == nil {
		if st, _ := os.ReadFile("/proc/" + pid + "/stat"); !strings.Contains(string(st), ") Z ") {
			t.Errorf("grandchild %s is still running after the timeout", pid)
		}
	}
}
