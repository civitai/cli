package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/civitai/cli/internal/buildcheck"
	"github.com/civitai/cli/internal/manifest"
)

// realBuildCheck is the production implementation, kept so the tests that
// exercise it end to end can put it back.
var realBuildCheck = runBuildCheckFn

// The rest of this package's tests drive `app validate` / `app submit` over
// scaffolds whose package-lock.json is a minimal stand-in (lockfileBodyFor),
// not what npm would write for the scaffold's dependencies — real npm rightly
// rejects them. So the default here is a stub that reports nothing to check,
// which is exactly the pre-build-check behaviour those tests pin. Every test
// about the build check installs its own stub or realBuildCheck.
func init() {
	runBuildCheckFn = func(context.Context, string, *manifest.Manifest, buildcheck.Mode) buildcheck.Result {
		return buildcheck.Result{Status: buildcheck.NotApplicable}
	}
}

// stubBuildCheck installs fn for this test and counts calls.
func stubBuildCheck(t *testing.T, r buildcheck.Result) (calls *int, modes *[]buildcheck.Mode) {
	t.Helper()
	prev := runBuildCheckFn
	n := 0
	var ms []buildcheck.Mode
	runBuildCheckFn = func(_ context.Context, _ string, _ *manifest.Manifest, mode buildcheck.Mode) buildcheck.Result {
		n++
		ms = append(ms, mode)
		return r
	}
	t.Cleanup(func() { runBuildCheckFn = prev })
	return &n, &ms
}

var failedCheck = buildcheck.Result{
	Status:  buildcheck.Failed,
	Manager: "npm",
	Command: "npm ci --dry-run --ignore-scripts --no-audit --no-fund",
	Lines:   []string{"Missing: @emnapi/core@2.0.0-beta.2 from lock file", "Missing: @emnapi/runtime@2.0.0-beta.2 from lock file"},
	Message: "package-lock.json does not match package.json, so the platform build's clean install (`npm ci --ignore-scripts --no-audit --no-fund`) will refuse it. Run `npm install`, commit the package-lock.json it writes, and try again.",
}

func TestAppValidateFailsWhenTheBuildCheckFails(t *testing.T) {
	dir := scaffoldWithLockfiles(t, "package-lock.json")
	calls, modes := stubBuildCheck(t, failedCheck)

	stdout, stderr, err := run(t, "app", "validate", dir)
	if err == nil {
		t.Fatalf("a failed build check must fail validate\nstdout:%s\nstderr:%s", stdout, stderr)
	}
	if *calls != 1 || (*modes)[0] != buildcheck.Quick {
		t.Errorf("calls=%d modes=%v, want one Quick check", *calls, *modes)
	}
	for _, want := range []string{
		"build check failed:",
		"| Missing: @emnapi/core@2.0.0-beta.2 from lock file",
		"| Missing: @emnapi/runtime@2.0.0-beta.2 from lock file",
		"Run `npm install`, commit the package-lock.json it writes",
	} {
		if !strings.Contains(unwrapFinding(stderr), want) {
			t.Errorf("stderr missing %q:\n%s", want, stderr)
		}
	}
	if strings.Contains(stdout, "is valid") {
		t.Errorf("stdout claims valid: %s", stdout)
	}
}

func TestAppValidateJSONReportsTheBuildCheck(t *testing.T) {
	dir := scaffoldWithLockfiles(t, "package-lock.json")
	stubBuildCheck(t, failedCheck)

	stdout, _, err := run(t, "app", "validate", dir, "--json")
	if err == nil {
		t.Fatal("want a non-zero exit")
	}
	var got struct {
		OK     bool                `json:"ok"`
		Errors []map[string]string `json:"errors"`
		Build  map[string]any      `json:"buildCheck"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if got.OK {
		t.Error(`"ok" must be false`)
	}
	if len(got.Errors) != 1 || got.Errors[0]["field"] != "(project)" || !strings.HasPrefix(got.Errors[0]["message"], "build check failed: package-lock.json does not match") {
		t.Errorf("errors = %v", got.Errors)
	}
	if got.Build["status"] != "failed" || got.Build["manager"] != "npm" {
		t.Errorf("buildCheck = %v", got.Build)
	}
	if lines, _ := got.Build["lines"].([]any); len(lines) != 2 {
		t.Errorf("buildCheck.lines = %v", got.Build["lines"])
	}
}

func TestAppValidateBuildCheckSkippedWarnsAndPasses(t *testing.T) {
	dir := scaffoldWithLockfiles(t, "package-lock.json")
	stubBuildCheck(t, buildcheck.Result{Status: buildcheck.Skipped, Manager: "npm",
		Message: "npm is not installed (or not on PATH) — skipping the local build check. The server still verifies the build after you submit; install npm to check it here first."})

	stdout, stderr, err := run(t, "app", "validate", dir)
	if err != nil {
		t.Fatalf("a skipped check must not fail validate: %v\n%s", err, stderr)
	}
	if !strings.Contains(stderr, "build check skipped: npm is not installed") {
		t.Errorf("stderr:\n%s", stderr)
	}
	if !strings.Contains(stdout, "is valid") {
		t.Errorf("stdout:\n%s", stdout)
	}
}

func TestAppValidateBuildFlagsSelectModeOrSkip(t *testing.T) {
	dir := scaffoldWithLockfiles(t, "package-lock.json")
	calls, modes := stubBuildCheck(t, buildcheck.Result{Status: buildcheck.Passed, Message: "ok"})

	if _, stderr, err := run(t, "app", "validate", dir, "--build"); err != nil {
		t.Fatalf("--build: %v\n%s", err, stderr)
	}
	if *calls != 1 || (*modes)[0] != buildcheck.Full {
		t.Errorf("--build: calls=%d modes=%v, want one Full check", *calls, *modes)
	}
	if _, stderr, err := run(t, "app", "validate", dir, "--skip-build-check"); err != nil {
		t.Fatalf("--skip-build-check: %v\n%s", err, stderr)
	}
	if *calls != 1 {
		t.Errorf("--skip-build-check still ran the check (%d calls)", *calls)
	}
}

// A project the STATIC checks already reject never reaches the build check:
// its lockfile error is the real one.
func TestAppValidateStaticFailureDoesNotRunTheBuildCheck(t *testing.T) {
	dir := scaffoldWithLockfiles(t, "pnpm-lock.yaml")
	calls, _ := stubBuildCheck(t, failedCheck)
	if _, _, err := run(t, "app", "validate", dir); err == nil {
		t.Fatal("want failure")
	}
	if *calls != 0 {
		t.Errorf("build check ran %d time(s) on a project validate already rejected", *calls)
	}
}

func submitServer(t *testing.T) *int {
	t.Helper()
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("CIVITAI_TOKEN", "tok-build")
	t.Setenv("CIVITAI_BASE_URL", srv.URL)
	t.Setenv("CIVITAI_SUBMIT_PATH", "/api/blocks/submit-version")
	return &hits
}

// The refusal: a failed build check stops `app submit` before ANY request
// reaches the server and before packaging, and names the escape hatch.
func TestAppSubmitRefusesWhenTheBuildCheckFails(t *testing.T) {
	dir := scaffoldWithLockfiles(t, "package-lock.json")
	hits := submitServer(t)
	calls, _ := stubBuildCheck(t, failedCheck)

	stdout, stderr, err := run(t, "app", "submit", dir, "--yes")
	if err == nil {
		t.Fatalf("submit must refuse\nstdout:%s\nstderr:%s", stdout, stderr)
	}
	if *calls != 1 {
		t.Errorf("build check calls = %d", *calls)
	}
	if *hits != 0 {
		t.Errorf("submit sent %d request(s) after a failed build check", *hits)
	}
	if strings.Contains(stdout, "Packaged") {
		t.Errorf("submit packaged after refusing: %s", stdout)
	}
	if !strings.Contains(err.Error(), "refusing to submit: the build check failed") || !strings.Contains(err.Error(), "--skip-build-check") {
		t.Errorf("error = %v", err)
	}
	if !strings.Contains(stderr, "| Missing: @emnapi/core@2.0.0-beta.2 from lock file") {
		t.Errorf("stderr must quote npm:\n%s", stderr)
	}
}

// The control for the test above: the same submit with a PASSING check gets
// past the gate and reaches the server. Without it, a submit that refused
// everything would satisfy the refusal test.
func TestAppSubmitPassingBuildCheckReachesTheServer(t *testing.T) {
	dir := scaffoldWithLockfiles(t, "package-lock.json")
	hits := submitServer(t)
	stubBuildCheck(t, buildcheck.Result{Status: buildcheck.Passed, Manager: "npm", Message: "package-lock.json matches package.json"})

	_, stderr, _ := run(t, "app", "submit", dir, "--yes")
	if *hits == 0 {
		t.Errorf("a passing build check must not stop the submit; no request reached the server\nstderr:%s", stderr)
	}
}

func TestAppSubmitSkipBuildCheckWarnsAndDoesNotRunIt(t *testing.T) {
	dir := scaffoldWithLockfiles(t, "package-lock.json")
	hits := submitServer(t)
	calls, _ := stubBuildCheck(t, failedCheck)

	_, stderr, _ := run(t, "app", "submit", dir, "--yes", "--skip-build-check")
	if *calls != 0 {
		t.Errorf("--skip-build-check ran the check %d time(s)", *calls)
	}
	if !strings.Contains(stderr, "build check skipped (--skip-build-check)") || !strings.Contains(stderr, "the server still builds it") {
		t.Errorf("stderr must say the check did not run:\n%s", stderr)
	}
	if *hits == 0 {
		t.Error("--skip-build-check must let the submit through to the server")
	}
}

func TestAppSubmitPackageOnlyDoesNotRunTheBuildCheck(t *testing.T) {
	dir := scaffoldWithLockfiles(t, "package-lock.json")
	calls, _ := stubBuildCheck(t, failedCheck)
	out := filepath.Join(t.TempDir(), "b.zip")
	if _, stderr, err := run(t, "app", "submit", dir, "--package-only", "--out", out); err != nil {
		t.Fatalf("%v\n%s", err, stderr)
	}
	if *calls != 0 {
		t.Errorf("--package-only ran the build check")
	}
}

// End to end through the CLI with the REAL package manager: a scaffold whose
// package-lock.json is a real, valid lockfile that is missing a dependency
// package.json declares. Before the build check this validated clean (exit 0)
// and failed only in the platform build.
func TestAppValidateRealNpmRejectsAnOutOfSyncLockfile(t *testing.T) {
	for _, tool := range []string{"node", "npm"} {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("%s is not on PATH in CI; this test must run there", tool)
			}
			t.Skipf("%s not on PATH", tool)
		}
	}
	prev := runBuildCheckFn
	runBuildCheckFn = realBuildCheck
	t.Cleanup(func() { runBuildCheckFn = prev })
	t.Setenv("npm_config_registry", "http://127.0.0.1:9/") // the file: dep needs no registry

	dir := scaffoldWithLockfiles(t)
	write := func(name, body string) {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("local-dep/package.json", `{"name":"local-dep","version":"1.0.0"}`+"\n")
	write("package.json", `{"name":"lock-block","version":"0.1.0","private":true,"scripts":{"build":"vite build"},"dependencies":{"local-dep":"file:./local-dep"}}`+"\n")
	write("package-lock.json", `{"name":"lock-block","version":"0.1.0","lockfileVersion":3,"requires":true,"packages":{"":{"name":"lock-block","version":"0.1.0"}}}`+"\n")

	stdout, stderr, err := run(t, "app", "validate", dir)
	if err == nil {
		t.Fatalf("an out-of-sync lockfile must fail validate\nstdout:%s\nstderr:%s", stdout, stderr)
	}
	for _, want := range []string{"build check failed:", "| Missing: local-dep@1.0.0 from lock file", "Run `npm install`"} {
		if !strings.Contains(unwrapFinding(stderr), want) {
			t.Errorf("stderr missing %q:\n%s", want, stderr)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules")); err == nil {
		t.Error("the check touched the author's tree")
	}
}

// A platform update is typically an SDK bump that rewrites package.json and
// the lockfile, so the first verdict is about a tree the merge replaced. The
// check runs again on the merged tree, and a failure THERE refuses the submit.
func TestAppSubmitReRunsTheBuildCheckAfterAPlatformUpdateMerge(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	dir := t.TempDir()
	for p, c := range puStaticSeed(t) {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	prev := runBuildCheckFn
	var seen []string
	runBuildCheckFn = func(_ context.Context, d string, _ *manifest.Manifest, _ buildcheck.Mode) buildcheck.Result {
		b, _ := os.ReadFile(filepath.Join(d, "main.js"))
		seen = append(seen, string(b))
		if len(seen) == 1 {
			return buildcheck.Result{Status: buildcheck.Passed, Message: "ok"}
		}
		return failedCheck
	}
	t.Cleanup(func() { runBuildCheckFn = prev })

	_, errOut, err := run(t, "app", "submit", dir, "--yes")
	if err == nil || !strings.Contains(err.Error(), "refusing to submit: the build check failed") {
		t.Fatalf("want the post-merge build check to refuse; err = %v\n%s", err, errOut)
	}
	if len(seen) != 2 {
		t.Fatalf("build check ran %d time(s), want 2 (before and after the merge)", len(seen))
	}
	if seen[0] == seen[1] || seen[1] != puImportNew+puMainBody {
		t.Errorf("the second check did not see the merged tree:\nfirst  %q\nsecond %q", seen[0], seen[1])
	}
	if e.fake.submitBody != nil {
		t.Error("a bundle was submitted after the post-merge build check failed")
	}
}
