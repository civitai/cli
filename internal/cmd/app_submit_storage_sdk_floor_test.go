package cmd

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/civitai/cli/internal/appapi"
)

// THE STORAGE SDK FLOOR (checkStorageSDKFloor in app_submit_sdk_floor_guard.go):
// the server's assertStorageSdkFloor (civitai src/server/services/blocks/
// storage-sdk-floor.ts) run locally. Installed versions are chosen so that no
// fixture equals the minimum except the one pinning the boundary.

// storageManifest writes block.manifest.json for guardSlug at 0.6.1, with
// `"storage": <storageJSON>` when storageJSON is not "".
func storageManifest(t *testing.T, dir, storageJSON string) {
	t.Helper()
	extra := ""
	if storageJSON != "" {
		extra = fmt.Sprintf(",\n  \"storage\": %s", storageJSON)
	}
	m := fmt.Sprintf(`{
  "$schema": "https://civitai.com/schemas/app-block/v1.json",
  "blockId": %q,
  "version": "0.6.1",
  "name": "Custom Generators",
  "type": "block",
  "scopes": [],
  "page": { "path": "/", "title": "Custom Generators", "icon": "bolt" },
  "iframe": { "minHeight": 400, "maxHeight": 4000, "resizable": true, "sandbox": "allow-scripts allow-forms" },
  "contentRating": "g",
  "minApiVersion": "1.0"%s
}`, guardSlug, extra)
	if err := os.WriteFile(filepath.Join(dir, "block.manifest.json"), []byte(m), 0o600); err != nil {
		t.Fatal(err)
	}
}

const notesStorage = `{"collections":{"notes":{"visibility":"private"}}}`

// storageApp is an npm project installing @civitai/sdk `installed` ("" leaves it
// out of the lockfile) whose manifest declares storageJSON ("" for none).
func storageApp(t *testing.T, storageJSON, installed string) string {
	t.Helper()
	dir := sdkProject(t, map[string]string{"@civitai/sdk": "^0.33.0"}, map[string]string{"@civitai/sdk": installed})
	storageManifest(t, dir, storageJSON)
	return dir
}

func writeStorageFixture(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestStorageSDKFloorRefusesWithTheServersReason pins the whole refusal text: the
// server's storageSdkRefusalMessage, adapted to the CLI.
func TestStorageSDKFloorRefusesWithTheServersReason(t *testing.T) {
	dir := storageApp(t, notesStorage, "0.32.4")
	err := checkStorageSDKFloor(dir, "npm run build")
	if !errors.Is(err, ErrOutdatedSDK) {
		t.Fatalf("a storage app on @civitai/sdk 0.32.4 must be refused with ErrOutdatedSDK, got %#v", err)
	}
	want := "refusing to submit — this app declares storage and its package-lock.json installs @civitai/sdk 0.32.4.\n" +
		"If a platform update from Civitai staff is pending, apply it with `civitai app platform-updates`, commit, and submit again.\n" +
		"Otherwise upgrade to @civitai/sdk 0.33.0 or later, commit the updated package-lock.json, and submit again:\n" +
		"  npm install @civitai/sdk@latest\n" +
		"App Storage document replies no longer carry the legacy counters, marks and viewer fields, " +
		"and @civitai/sdk older than 0.33.0 refuses every document without them. " +
		"--allow-outdated-sdk does not apply to apps that declare storage"
	if err.Error() != want {
		t.Errorf("refusal text:\n got: %q\nwant: %q", err.Error(), want)
	}
}

// TestStorageSDKFloorDeclaredIsTheKeyNotItsShape: the server counts a `storage`
// KEY as declared whatever its value (parseManifestStorage's `declared`), so a
// null or malformed declaration is judged; no key at all is not.
func TestStorageSDKFloorDeclaredIsTheKeyNotItsShape(t *testing.T) {
	for _, tc := range []struct {
		storage string
		refuse  bool
	}{
		{notesStorage, true},
		{`{}`, true},
		{`null`, true},
		{`"not an object"`, true},
		{`[]`, true},
		{"", false},
	} {
		dir := storageApp(t, tc.storage, "0.31.7")
		err := checkStorageSDKFloor(dir, "")
		if got := err != nil; got != tc.refuse {
			t.Errorf("storage %q: refused = %v, want %v (err %v)", tc.storage, got, tc.refuse, err)
		}
	}
}

// TestStorageSDKFloorBoundaryAndPrereleases: semver.lt(installed, "0.33.0"), so
// a pre-release OF 0.33.0 is below it and 0.33.0 itself is not.
func TestStorageSDKFloorBoundaryAndPrereleases(t *testing.T) {
	for _, tc := range []struct {
		installed string
		refuse    bool
	}{
		{"0.33.0", false},
		{"0.34.1", false},
		{"1.2.0", false},
		{"0.33.0-rc.1", true},
		{"0.32.9", true},
		{"0.14.0", true},
		{"v0.32.1", true}, // node-semver's strict grammar takes a leading v
		{"0.32.1+build.7", true},
	} {
		dir := storageApp(t, notesStorage, tc.installed)
		err := checkStorageSDKFloor(dir, "")
		if got := err != nil; got != tc.refuse {
			t.Errorf("installed %q: refused = %v, want %v (err %v)", tc.installed, got, tc.refuse, err)
		}
	}
}

// TestStorageSDKFloorPassesWhatTheServerCannotJudge: every way the server ends
// with no judgeable version, it lets the bundle through, so the CLI must too.
// Each version below is one parseSemver alone would order as below 0.33.0.
func TestStorageSDKFloorPassesWhatTheServerCannotJudge(t *testing.T) {
	for _, installed := range []string{"01.32.0", "0.032.0", "0.32.0-01", "0.32.0-a_b", "=0.32.0", "0.32"} {
		dir := storageApp(t, notesStorage, installed)
		if err := checkStorageSDKFloor(dir, ""); err != nil {
			t.Errorf("node-semver does not take %q as a version, so the server does not refuse it; got %v", installed, err)
		}
	}

	noEntry := storageApp(t, notesStorage, "")
	if err := checkStorageSDKFloor(noEntry, ""); err != nil {
		t.Errorf("a lockfile that does not name @civitai/sdk is not refused, got %v", err)
	}

	noLockfile := storageApp(t, notesStorage, "0.31.7")
	if err := os.Remove(filepath.Join(noLockfile, "package-lock.json")); err != nil {
		t.Fatal(err)
	}
	if err := checkStorageSDKFloor(noLockfile, ""); err != nil {
		t.Errorf("no lockfile is not refused, got %v", err)
	}

	unparseable := storageApp(t, notesStorage, "0.31.7")
	writeStorageFixture(t, unparseable, "package-lock.json", `{"packages": {"node_modules/@civitai/sdk": {"version": "0.31.7"`)
	if err := checkStorageSDKFloor(unparseable, ""); err != nil {
		t.Errorf("an unparseable lockfile is not refused, got %v", err)
	}

	// The server's `??`: a present empty v2/v3 version does not fall back to v1.
	emptyV3 := storageApp(t, notesStorage, "")
	writeStorageFixture(t, emptyV3, "package-lock.json",
		`{"lockfileVersion":2,"packages":{"node_modules/@civitai/sdk":{"version":""}},"dependencies":{"@civitai/sdk":{"version":"0.31.7"}}}`)
	if err := checkStorageSDKFloor(emptyV3, ""); err != nil {
		t.Errorf("packages[…].version \"\" stops the server's lookup; the v1 entry must not be read, got %v", err)
	}

	// Two yarn versions: the server cannot say which the app imports.
	yarn := storageApp(t, notesStorage, "")
	writeStorageFixture(t, yarn, "yarn.lock",
		"\"@civitai/sdk@^0.31.0\":\n  version \"0.31.7\"\n\n\"@civitai/sdk@^0.32.0\":\n  version \"0.32.2\"\n")
	if err := checkStorageSDKFloor(yarn, "yarn run build"); err != nil {
		t.Errorf("a yarn.lock with two @civitai/sdk versions is not refused, got %v", err)
	}
}

// TestStorageSDKFloorOnlyNpmFallsBackWhenTheEntryIsAbsent is the positive
// control for the `??` case above: with the v2/v3 entry ABSENT the v1 entry is
// read, and refused.
func TestStorageSDKFloorOnlyNpmFallsBackWhenTheEntryIsAbsent(t *testing.T) {
	dir := storageApp(t, notesStorage, "")
	writeStorageFixture(t, dir, "package-lock.json",
		`{"lockfileVersion":1,"dependencies":{"@civitai/sdk":{"version":"0.31.7"}}}`)
	if err := checkStorageSDKFloor(dir, ""); !errors.Is(err, ErrOutdatedSDK) {
		t.Errorf("a v1 lockfile installing 0.31.7 must be refused, got %v", err)
	}
}

// TestStorageSDKFloorFollowsThePackageManager: the lockfile and the upgrade
// command are the build's.
func TestStorageSDKFloorFollowsThePackageManager(t *testing.T) {
	pnpm := storageApp(t, notesStorage, "")
	writeStorageFixture(t, pnpm, "pnpm-lock.yaml",
		"lockfileVersion: '9.0'\nimporters:\n  .:\n    dependencies:\n      '@civitai/sdk':\n        specifier: ^0.32.0\n        version: 0.32.5(react@19.0.0)\n")
	err := checkStorageSDKFloor(pnpm, "pnpm run build")
	if err == nil || !strings.Contains(err.Error(), "its pnpm-lock.yaml installs @civitai/sdk 0.32.5.\n") ||
		!strings.Contains(err.Error(), "\n  pnpm add @civitai/sdk@latest\n") {
		t.Errorf("pnpm: must name pnpm-lock.yaml, the peer-stripped version and `pnpm add`, got %v", err)
	}

	yarn := storageApp(t, notesStorage, "")
	writeStorageFixture(t, yarn, "yarn.lock", "\"@civitai/sdk@npm:^0.30.0\":\n  version: 0.30.3\n")
	err = checkStorageSDKFloor(yarn, "yarn run build")
	if err == nil || !strings.Contains(err.Error(), "its yarn.lock installs @civitai/sdk 0.30.3.\n") ||
		!strings.Contains(err.Error(), "\n  yarn add @civitai/sdk@latest\n") {
		t.Errorf("yarn: must name yarn.lock and `yarn add`, got %v", err)
	}

	// A pnpm entry with no version answers nothing, and devDependencies is not read
	// (the server returns on the first set that names the package).
	pnpmNoVersion := storageApp(t, notesStorage, "")
	writeStorageFixture(t, pnpmNoVersion, "pnpm-lock.yaml",
		"lockfileVersion: '9.0'\nimporters:\n  .:\n    dependencies:\n      '@civitai/sdk':\n        specifier: ^0.32.0\n    devDependencies:\n      '@civitai/sdk':\n        specifier: ^0.31.0\n        version: 0.31.2\n")
	if err := checkStorageSDKFloor(pnpmNoVersion, "pnpm run build"); err != nil {
		t.Errorf("the first pnpm entry has no version; the server stops there, got %v", err)
	}
}

// --- END TO END ---

// storageFloorServer answers like sdkFloorServer and counts every request.
func storageFloorServer(t *testing.T) (*httptest.Server, *[]byte, *atomic.Int32) {
	t.Helper()
	inner, body := sdkFloorServer(t, http.StatusOK)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		req, _ := http.NewRequestWithContext(r.Context(), r.Method, inner.URL+r.URL.RequestURI(), r.Body)
		req.Header = r.Header.Clone()
		resp, err := inner.Client().Do(req)
		if err != nil {
			t.Errorf("proxy: %v", err)
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		var buf [32 << 10]byte
		for {
			n, rerr := resp.Body.Read(buf[:])
			_, _ = w.Write(buf[:n])
			if rerr != nil {
				break
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv, body, &hits
}

// TestAppSubmitRefusesAStorageAppOnAnOldSDKEvenWithTheOverride: under
// --allow-outdated-sdk (which waives the platform floor) the storage floor
// still refuses, before packaging and before anything is uploaded. Without the
// flag the platform floor (0.33.0 published here) refuses first; either way
// nothing is sent.
func TestAppSubmitRefusesAStorageAppOnAnOldSDKEvenWithTheOverride(t *testing.T) {
	for _, tc := range []struct {
		args        []string
		storageText bool
	}{
		{[]string{"--yes", "--skip-validate"}, false},
		{[]string{"--yes", "--skip-validate", "--allow-outdated-sdk"}, true},
	} {
		withStdinTTY(t, false)
		dir := storageApp(t, notesStorage, "0.32.4")
		srv, body, _ := storageFloorServer(t)
		withGuardEnv(t, srv)

		stdout, _, err := run(t, append([]string{"app", "submit", dir}, tc.args...)...)
		if !errors.Is(err, ErrOutdatedSDK) {
			t.Fatalf("%v: must refuse with ErrOutdatedSDK, got %v\nstdout:\n%s", tc.args, err, stdout)
		}
		if got := strings.Contains(err.Error(), "this app declares storage"); got != tc.storageText {
			t.Errorf("%v: storage refusal = %v, want %v: %v", tc.args, got, tc.storageText, err)
		}
		if *body != nil {
			t.Errorf("%v: the submit route was hit — the refusal must come before any upload", tc.args)
		}
		if strings.Contains(stdout, "Packaged ") {
			t.Errorf("%v: the refusal must come before packaging, got stdout:\n%s", tc.args, stdout)
		}
	}
}

// TestAppSubmitStorageAppAtTheMinimumSubmits is the positive control for the
// refusal above: the same app on 0.33.0 reaches the submit route, and a storage
// app on an SDK the server cannot judge goes through too.
func TestAppSubmitStorageAppAtTheMinimumSubmits(t *testing.T) {
	for _, installed := range []string{"0.33.0", ""} {
		withStdinTTY(t, false)
		dir := storageApp(t, notesStorage, installed)
		srv, body, _ := storageFloorServer(t)
		withGuardEnv(t, srv)
		if _, stderr, err := run(t, "app", "submit", dir, "--yes", "--skip-validate"); err != nil {
			t.Fatalf("installed %q: must submit, got %v\nstderr:\n%s", installed, err, stderr)
		}
		if *body == nil {
			t.Errorf("installed %q: the submit route was never reached", installed)
		}
	}
}

// TestAppSubmitPackageOnlyDoesNotJudgeTheStorageFloor: like every submit guard,
// it runs only on the route that uploads.
func TestAppSubmitPackageOnlyDoesNotJudgeTheStorageFloor(t *testing.T) {
	dir := storageApp(t, notesStorage, "0.32.4")
	out := filepath.Join(t.TempDir(), "bundle.zip")
	if _, stderr, err := run(t, "app", "submit", dir, "--package-only", "--skip-validate", "--out", out); err != nil {
		t.Fatalf("--package-only must not be refused: %v\nstderr:\n%s", err, stderr)
	}
}

// serverStorageRefusal is civitai's storageSdkRefusalMessage("0.32.0",
// "package-lock.json") at 6419012726, character for character.
const serverStorageRefusal = "This app declares storage and its package-lock.json installs @civitai/sdk 0.32.0. " +
	"Upgrade to @civitai/sdk 0.33.0 or later (npm install @civitai/sdk@latest) and resubmit: " +
	"App Storage document replies no longer carry the legacy counters, marks and viewer fields, " +
	"and @civitai/sdk older than 0.33.0 refuses every document without them. " +
	"--allow-outdated-sdk does not apply to apps that declare storage."

// TestAppSubmitPrintsTheServersStorageRefusalVerbatim: when the local check
// lets a bundle through and the server refuses it (here: a lockfile the CLI
// cannot read a version from), the server's 400 message reaches the author
// unaltered. An INVARIANT guard: the CLI already printed a 400's `message` as
// sent before this change.
func TestAppSubmitPrintsTheServersStorageRefusalVerbatim(t *testing.T) {
	withStdinTTY(t, false)
	dir := storageApp(t, notesStorage, "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == appapi.SDKFloorPath:
			_ = json.NewEncoder(w).Encode(map[string]any{"packages": platformFloors})
		case strings.HasPrefix(r.URL.Path, appapi.SubmissionsPath):
			_ = json.NewEncoder(w).Encode(map[string]any{"submissions": []any{}})
		case strings.HasPrefix(r.URL.Path, listMineTestPath):
			_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]any{"data": map[string]any{"json": []any{}}}})
		case strings.HasPrefix(r.URL.Path, "/api/trpc/appPlatformUpdates."):
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/api/v1/blocks/submit-version":
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": serverStorageRefusal})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(srv.Close)
	withGuardEnv(t, srv)

	_, _, err := run(t, "app", "submit", dir, "--yes", "--skip-validate", "--allow-outdated-sdk")
	if err == nil {
		t.Fatal("the server's 400 must fail the submit")
	}
	if want := "server returned 400: " + serverStorageRefusal; err.Error() != want {
		t.Errorf("the server's message must reach the author verbatim:\n got: %q\nwant: %q", err.Error(), want)
	}
}

// TestAllowOutdatedSDKHelpSaysItDoesNotCoverStorage: the flag's usage and the
// command's long help both say the override stops at storage apps.
func TestAllowOutdatedSDKHelpSaysItDoesNotCoverStorage(t *testing.T) {
	c := newAppSubmitCmd()
	f := c.Flags().Lookup(strings.TrimPrefix(AllowOutdatedSDKFlag, "--"))
	if f == nil {
		t.Fatal("`app submit` must register --allow-outdated-sdk")
	}
	if want := "does not apply to apps that declare storage, which need @civitai/sdk 0.33.0 or later"; !strings.Contains(f.Usage, want) {
		t.Errorf("--allow-outdated-sdk usage must contain %q, got %q", want, f.Usage)
	}
	if want := "installs @civitai/sdk below 0.33.0, and --allow-outdated-sdk does NOT apply"; !strings.Contains(strings.Join(strings.Fields(c.Long), " "), want) {
		t.Errorf("`app submit --help` must say the override does not cover storage apps (%q)", want)
	}
}

// TestSubmitJudgesTheStorageFloorAgainAfterAPlatformUpdateMerge: the tree the
// bundle is built from is the MERGED one, so a staff update that moves the
// lockfile below 0.33 is refused after the merge, before anything is uploaded.
// The pre-merge tree (0.33.0) passes, so only the post-merge check can refuse.
func TestSubmitJudgesTheStorageFloorAgainAfterAPlatformUpdateMerge(t *testing.T) {
	lock := func(v string) string {
		return `{"lockfileVersion":3,"packages":{"":{"dependencies":{"@civitai/sdk":"^0.33.0"}},"node_modules/@civitai/sdk":{"version":"` + v + `"}}}`
	}
	manifestDir := t.TempDir()
	storageManifest(t, manifestDir, notesStorage)
	m, err := os.ReadFile(filepath.Join(manifestDir, "block.manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The manifest carries guardSlug; the source repository is gitSlug's.
	manifestJSON := strings.Replace(string(m), `"blockId": "`+guardSlug+`"`, `"blockId": "`+gitSlug+`"`, 1)
	e := newPUEnv(t, map[string]string{
		"block.manifest.json": manifestJSON,
		"package.json":        `{"name":"app","dependencies":{"@civitai/sdk":"^0.33.0"}}`,
		"package-lock.json":   lock("0.33.0"),
		"index.html":          "<html></html>",
	})
	sha := e.staffCommit(t, "main", puBranch, "Platform update", map[string]string{"package-lock.json": lock("0.32.6")})
	e.fake.pending = []map[string]any{puUpdate(sha, false, map[string]any{"path": "package-lock.json", "operation": "update"})}
	e.fake.verified[sha] = true
	before := e.head(t)

	_, errOut, err := run(t, "app", "submit", e.dir, "--yes", "--skip-validate", "--allow-outdated-sdk")
	if !errors.Is(err, ErrOutdatedSDK) || !strings.Contains(err.Error(), "installs @civitai/sdk 0.32.6.") {
		t.Fatalf("the merged lockfile installs 0.32.6 and must be refused; got %v\n%s", err, errOut)
	}
	if e.head(t) == before {
		t.Fatal("CONTROL: the update was never merged, so this did not test the post-merge check")
	}
	if e.fake.submitBody != nil {
		t.Error("the submit route was hit — the post-merge refusal must come before any upload")
	}
}

// TestSubmitMergesAStaffUpdateThatIsTheStorageUpgrade is the reverse of the
// test above: the app is on 0.32.6 and the pending staff update moves it to
// 0.33.0. The floor must be judged on the MERGED tree, so the update is merged
// and the submit goes through; judged before the merge it was refused and the
// fix never landed.
func TestSubmitMergesAStaffUpdateThatIsTheStorageUpgrade(t *testing.T) {
	lock := func(v string) string {
		return `{"lockfileVersion":3,"packages":{"":{"dependencies":{"@civitai/sdk":"^0.32.0"}},"node_modules/@civitai/sdk":{"version":"` + v + `"}}}`
	}
	manifestDir := t.TempDir()
	storageManifest(t, manifestDir, notesStorage)
	m, err := os.ReadFile(filepath.Join(manifestDir, "block.manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifestJSON := strings.Replace(string(m), `"blockId": "`+guardSlug+`"`, `"blockId": "`+gitSlug+`"`, 1)
	for _, args := range [][]string{
		{"--yes", "--skip-validate"},
		{"--yes", "--skip-validate", "--allow-outdated-sdk"},
	} {
		e := newPUEnv(t, map[string]string{
			"block.manifest.json": manifestJSON,
			"package.json":        `{"name":"app","dependencies":{"@civitai/sdk":"^0.32.0"}}`,
			"package-lock.json":   lock("0.32.6"),
			"index.html":          "<html></html>",
		})
		sha := e.staffCommit(t, "main", puBranch, "Platform update", map[string]string{"package-lock.json": lock("0.33.0")})
		e.fake.pending = []map[string]any{puUpdate(sha, false, map[string]any{"path": "package-lock.json", "operation": "update"})}
		e.fake.verified[sha] = true
		before := e.head(t)

		_, errOut, err := run(t, append([]string{"app", "submit", e.dir}, args...)...)
		merged := e.head(t) != before
		submitted := e.fake.submitBody != nil
		if err != nil || !merged || !submitted {
			t.Fatalf("%v: the update IS the upgrade; want merged=true submitted=true err=nil, got merged=%v submitted=%v err=%v\n%s",
				args, merged, submitted, err, errOut)
		}
		if got, ok := bundleFile(t, e.fake.submitBody, "package-lock.json"); !ok || !strings.Contains(got, `"version":"0.33.0"`) {
			t.Errorf("%v: the bundle must carry the merged 0.33.0 lockfile, got %q", args, got)
		}
	}
}
