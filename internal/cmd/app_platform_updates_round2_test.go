package cmd

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/civitai/cli/internal/appapi"
)

// The second round of the platform-update auto-apply: reports, path and
// line-ending hazards, hand merges in a source checkout, dependency files, the
// --json surface and the refusal's unreadable updates.

func crlf(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }

func headOf(t *testing.T, dir string) string {
	t.Helper()
	return strings.TrimSpace(mustGitOut(t, dir, "rev-parse", "HEAD"))
}

// --- Q1: an applied update is reported merged with the commit holding it ---

// 🔴 A conflicted update fixed by hand is reported `merged` (clearing the
// `conflicted`) once a COMMIT holds it — and not while the fix is uncommitted,
// nor from a detached HEAD.
func TestPlatformUpdateConflictFixedByHandIsReportedMerged(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	const devImport = "import { Civitai } from 'https://cdn.jsdelivr.net/npm/@civitai/sdk@0.35.0/+esm';\n"
	files := puStaticSeed(t)
	files["main.js"] = devImport + puMainBody
	dev := newForeignRepo(t, files)

	if _, _, err := run(t, "app", "platform-updates", dev); !errors.Is(err, ErrUnmergedPlatformUpdate) {
		t.Fatalf("CONTROL: want a conflict first, got %v", err)
	}
	if got := e.fake.resolved(); len(got) != 1 || got[0].Outcome != "conflicted" {
		t.Fatalf("CONTROL: resolve calls = %+v, want one conflicted", got)
	}
	// The hand fix: the update's line in place of the developer's, uncommitted.
	if err := os.WriteFile(filepath.Join(dev, "main.js"), []byte(puImportNew+puMainBody+"// mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := run(t, "app", "platform-updates", dev); err != nil {
		t.Fatalf("held, uncommitted: %v\n%s", err, errOut)
	}
	if got := e.fake.resolved(); len(got) != 1 {
		t.Fatalf("reported merged while the fix is in no commit: %+v", got)
	}
	mustGit(t, dev, "commit", "-q", "-am", "hand merge")
	mustGit(t, dev, "checkout", "-q", "--detach")
	if _, _, err := run(t, "app", "platform-updates", dev); err != nil {
		t.Fatal(err)
	}
	if got := e.fake.resolved(); len(got) != 1 {
		t.Fatalf("reported merged from a detached HEAD: %+v", got)
	}
	mustGit(t, dev, "checkout", "-q", "main")
	if _, _, err := run(t, "app", "platform-updates", dev); err != nil {
		t.Fatal(err)
	}
	if got := e.fake.resolved(); len(got) != 2 || got[1] != (puResolve{puID, "merged", headOf(t, dev)}) {
		t.Fatalf("resolve calls = %+v, want conflicted then merged with HEAD", got)
	}
}

// --- Y1: paths are literal, and an untracked target blocks the commit ---

// 🔴 `pages/[id].tsx` is a glob to git: committing it by pathspec would sweep
// in the developer's untracked pages/i.tsx and pages/d.tsx.
func TestPlatformUpdateGlobLikePathIsCommittedLiterally(t *testing.T) {
	seed := puStaticSeed(t)
	seed["pages/[id].tsx"] = "export const id = 1;\n"
	e := newPUEnv(t, seed)
	sha := e.staffCommit(t, "main", puBranch, "Platform update", map[string]string{"pages/[id].tsx": "export const id = 2;\n"})
	e.fake.pending = []map[string]any{puUpdate(sha, false, map[string]any{"path": "pages/[id].tsx", "operation": "update"})}
	// pages/d.tsx is TRACKED and modified, pages/i.tsx untracked: both match the
	// glob, and neither may land in the update's commit.
	devFiles := map[string]string{"pages/d.tsx": "// mine\n"}
	for k, v := range seed {
		devFiles[k] = v
	}
	dev := newForeignRepo(t, devFiles)
	if err := os.WriteFile(filepath.Join(dev, "pages", "d.tsx"), []byte("// mine, edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dev, "pages", "i.tsx"), []byte("// mine, untracked\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, errOut, err := run(t, "app", "platform-updates", dev); err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	if changed := strings.TrimSpace(mustGitOut(t, dev, "show", "--name-only", "--format=", "HEAD")); changed != "pages/[id].tsx" {
		t.Fatalf("the update commit holds %q, want only pages/[id].tsx", changed)
	}
	if st := mustGitOut(t, dev, "status", "--porcelain"); st != " M pages/d.tsx\n?? pages/i.tsx\n" {
		t.Fatalf("status = %q, want the developer's own files left as they were", st)
	}
}

// 🔴 A file the update writes that the developer has UNTRACKED (here empty, so
// the 3-way merge is clean) is applied but not committed: committing it would
// commit a file the developer never added.
func TestPlatformUpdateUntrackedTargetIsNotCommitted(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	sha := e.staffCommit(t, "main", puBranch, "Platform update", map[string]string{"UPDATE.md": "x\n"})
	e.fake.pending = []map[string]any{puUpdate(sha, false)}
	dev := newForeignRepo(t, puStaticSeed(t))
	before := headOf(t, dev)
	if err := os.WriteFile(filepath.Join(dev, "UPDATE.md"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	_, errOut, err := run(t, "app", "platform-updates", dev)
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	if headOf(t, dev) != before {
		t.Fatal("committed the developer's untracked file")
	}
	if got := puReadFile(t, filepath.Join(dev, "UPDATE.md")); got != "x\n" {
		t.Fatalf("UPDATE.md = %q", got)
	}
	if len(e.fake.resolved()) != 0 {
		t.Fatalf("reported an uncommitted apply: %+v", e.fake.resolved())
	}
}

// --- Y2: no path a filesystem resolves to .git ---

func TestPlatformUpdateSafePathRejectsGitAliases(t *testing.T) {
	root := t.TempDir()
	for _, bad := range []string{
		".git/config", ".GIT/config", // case
		".git./config", ".git /config", ".git. ./hooks/x", // Windows trailing dots/spaces
		"GIT~1/config", "git~2/hooks/x", "GI7EBA~1/config", // 8.3 short names
		".git::$INDEX_ALLOCATION/config", "a/.git:stream", // NTFS streams
		".g\u200cit/config", ".git\ufeff/config", "x/\u206a.git/y", // HFS-ignorable code points
		"../x", "a/../../x", "/abs", `a\b`, "./a",
	} {
		if got := puSafePath(root, bad); got != "" {
			t.Errorf("puSafePath(%q) = %q, want refused", bad, got)
		}
	}
	// Positive control: ordinary names, including ones that merely look close.
	for _, ok := range []string{"main.js", "pages/[id].tsx", "git/x", ".github/workflows/a.yml", "gitx~1/a", "a.git/b"} {
		if got := puSafePath(root, ok); got == "" {
			t.Errorf("puSafePath(%q) refused an ordinary path", ok)
		}
	}
}

// --- Y3: a CRLF working copy ---

// 🔴 Git for Windows' autocrlf checkout: every line ends CRLF. The update (LF)
// merges cleanly beside the developer's edit and is written back in CRLF.
func TestPlatformUpdateAppliesToACRLFWorkingCopy(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	files := puStaticSeed(t)
	files["main.js"] = crlf(puImportOld + puMainBody + puDevLine)
	dev := newForeignRepo(t, files)

	if _, errOut, err := run(t, "app", "platform-updates", dev); err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	if got, want := puReadFile(t, filepath.Join(dev, "main.js")), crlf(puImportNew+puMainBody+puDevLine); got != want {
		t.Fatalf("main.js =\n%q\nwant\n%q", got, want)
	}
}

// --- Y4: the shared-history `git merge` path ---

// 🔴 A hand merge committed as an ordinary commit (not a merge of the recorded
// sha) holds the update; `git merge` would conflict on it every run. Nothing is
// merged; it is reported merged with HEAD (not from a detached HEAD).
func TestPlatformUpdateHandMergedInASourceCheckoutIsHeld(t *testing.T) {
	e := newPUEnv(t, map[string]string{"shared.txt": "base\n"})
	sha := e.staffCommit(t, "main", puBranch, "Platform update", map[string]string{"shared.txt": "staff\n"})
	e.ownerCommit(t, "shared.txt", "owner\nstaff\n")
	e.fake.pending = []map[string]any{puUpdate(sha, false, map[string]any{"path": "shared.txt", "operation": "update"})}
	e.fake.verified[sha] = true
	before := e.head(t)

	mustGit(t, e.dir, "checkout", "-q", "--detach")
	if out, errOut, err := e.pull(t); err != nil {
		t.Fatalf("detached pull: %v\n%s\n%s", err, out, errOut)
	}
	if got := e.fake.resolved(); len(got) != 0 {
		t.Fatalf("reported from a detached HEAD: %+v", got)
	}
	mustGit(t, e.dir, "checkout", "-q", "main")
	out, errOut, err := e.pull(t)
	if err != nil {
		t.Fatalf("pull: %v\n%s\n%s", err, out, errOut)
	}
	if e.head(t) != before || hasMergeHead(t, e.dir) {
		t.Fatal("merged an update the tree already holds")
	}
	if got := e.fake.resolved(); len(got) != 1 || got[0] != (puResolve{puID, "merged", before}) {
		t.Fatalf("resolve calls = %+v, want merged with HEAD %s", got, before)
	}
}

// The owner made the update's change themselves (plus their own): git would
// merge the recorded sha CLEANLY, adding a merge commit for nothing. Held by
// content, so HEAD does not move.
func TestPlatformUpdateSameChangeMadeByHandIsNotMergedAgain(t *testing.T) {
	e := newPUEnv(t, map[string]string{"shared.txt": "a\nb\nc\nd\ne\n"})
	sha := e.staffCommit(t, "main", puBranch, "Platform update", map[string]string{"shared.txt": "A\nb\nc\nd\ne\n"})
	e.ownerCommit(t, "shared.txt", "A\nb\nc\nd\nE\n")
	e.fake.pending = []map[string]any{puUpdate(sha, false, map[string]any{"path": "shared.txt", "operation": "update"})}
	before := e.head(t)

	if out, errOut, err := e.pull(t); err != nil {
		t.Fatalf("pull: %v\n%s\n%s", err, out, errOut)
	}
	if after := e.head(t); after != before {
		t.Fatalf("HEAD moved %s → %s for an update the tree holds", before, after)
	}
	if got := e.fake.resolved(); len(got) != 1 || got[0] != (puResolve{puID, "merged", before}) {
		t.Fatalf("resolve calls = %+v, want merged with HEAD", got)
	}
}

// 🔴 `git merge` conflicts where the 3-way apply does not (the owner's commit
// turned every line CRLF): the update is applied instead of reported conflicted.
func TestPlatformUpdateGitMergeConflictFallsBackToTheCleanApply(t *testing.T) {
	e := newPUEnv(t, map[string]string{"shared.txt": "a\nb\nc\nd\ne\n"})
	sha := e.staffCommit(t, "main", puBranch, "Platform update", map[string]string{"shared.txt": "a\nb\nc\nd\nE\n"})
	e.ownerCommit(t, "shared.txt", crlf("a\nb\nc\nd\ne\n"))
	e.fake.pending = []map[string]any{puUpdate(sha, false, map[string]any{"path": "shared.txt", "operation": "update"})}
	e.fake.verified[sha] = true

	out, errOut, err := e.pull(t)
	if err != nil {
		t.Fatalf("pull: %v\n%s\n%s", err, out, errOut)
	}
	if got := puReadFile(t, filepath.Join(e.dir, "shared.txt")); got != crlf("a\nb\nc\nd\nE\n") {
		t.Fatalf("shared.txt = %q", got)
	}
	if hasMergeHead(t, e.dir) {
		t.Fatal("a merge was left in progress")
	}
	if got := e.fake.resolved(); len(got) != 1 || got[0] != (puResolve{puID, "merged", e.head(t)}) {
		t.Fatalf("resolve calls = %+v, want merged with the apply commit (never conflicted)", got)
	}
}

// --- Y6: dependency files ---

// depFixtureDir is absolute: the e2e environments chdir into a temp dir.
var depFixtureDir = func() string {
	wd, _ := os.Getwd()
	return filepath.Join(wd, "testdata", "platform-update-deps")
}()

func depFixture(t *testing.T, name string) string {
	t.Helper()
	return puReadFile(t, filepath.Join(depFixtureDir, name))
}

// depsSeed is an app with the fixture's package.json and pnpm lockfile.
func depsSeed(t *testing.T, name string) map[string]string {
	s := puStaticSeed(t)
	s["package.json"] = depFixture(t, name+".package.json")
	s["pnpm-lock.yaml"] = depFixture(t, name+".pnpm-lock.yaml")
	return s
}

func depsUpdate(t *testing.T, e *puEnv) {
	t.Helper()
	sha := e.staffCommit(t, "main", puBranch, "Bump the platform SDKs", map[string]string{
		"package.json":   depFixture(t, "update.package.json"),
		"pnpm-lock.yaml": depFixture(t, "update.pnpm-lock.yaml"),
	})
	e.fake.pending = []map[string]any{puUpdate(sha, false,
		map[string]any{"path": "package.json", "operation": "update"},
		map[string]any{"path": "pnpm-lock.yaml", "operation": "update"})}
}

// 🔴 The SDK bump, in an app whose lockfile has since moved on (dev-only bumps):
// it already holds the update by the dependency reading — no conflict, no write.
func TestPlatformUpdateDependencyBumpAlreadyHeldDespiteLockfileChurn(t *testing.T) {
	e := newPUEnv(t, depsSeed(t, "base"))
	depsUpdate(t, e)
	dev := newForeignRepo(t, depsSeed(t, "owner"))
	before := headOf(t, dev)

	if _, errOut, err := run(t, "app", "platform-updates", dev); err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	if headOf(t, dev) != before {
		t.Fatal("wrote an update the tree holds")
	}
}

// 🔴 A lockfile that does not hold the update and cannot be merged is never
// hand-merged: the rest applies, the command says to run `pnpm install`, and once
// the lockfile resolves the update's versions it counts as applied.
func TestPlatformUpdateLockfileConflictAsksForAnInstall(t *testing.T) {
	e := newPUEnv(t, depsSeed(t, "base"))
	depsUpdate(t, e)
	// The base's platform packages, with the owner's dev-only bumps.
	var v map[string]any
	_ = json.Unmarshal([]byte(depFixture(t, "base.package.json")), &v)
	var o map[string]any
	_ = json.Unmarshal([]byte(depFixture(t, "owner.package.json")), &o)
	v["devDependencies"] = o["devDependencies"]
	pkg, _ := json.MarshalIndent(v, "", "  ")
	lock := strings.NewReplacer("0.34.0", "0.33.0", "0.88.0", "0.87.2", "0.96.0", "0.95.1").Replace(depFixture(t, "owner.pnpm-lock.yaml"))
	files := puStaticSeed(t)
	files["package.json"] = string(pkg) + "\n"
	files["pnpm-lock.yaml"] = lock
	dev := newForeignRepo(t, files)

	out, _, err := run(t, "app", "platform-updates", dev, "--json")
	if !errors.Is(err, ErrUnmergedPlatformUpdate) {
		t.Fatalf("want ErrUnmergedPlatformUpdate, got %v\n%s", err, out)
	}
	var rep PlatformUpdateReport
	if jerr := json.Unmarshal([]byte(out), &rep); jerr != nil {
		t.Fatalf("%v\n%s", jerr, out)
	}
	if rep.Status != "conflict" || len(rep.Conflicts) != 1 || len(rep.Conflicts[0].Files) != 1 ||
		rep.Conflicts[0].Files[0].Path != "pnpm-lock.yaml" || rep.Conflicts[0].Files[0].Kind != "needs-install" ||
		!strings.Contains(rep.Conflicts[0].Resolve, "pnpm install --dir "+shellQuote(dev)) {
		t.Fatalf("report = %+v", rep)
	}
	if got := puReadFile(t, filepath.Join(dev, "pnpm-lock.yaml")); got != lock {
		t.Fatal("the lockfile was written")
	}
	if got := puReadFile(t, filepath.Join(dev, "package.json")); !strings.Contains(got, `"@civitai/sdk": "0.34.0"`) ||
		!strings.Contains(got, `"vite": "^6.2.7"`) {
		t.Fatalf("package.json does not carry the update beside the owner's bumps:\n%s", got)
	}
	// What `pnpm install` would write: the update's versions plus the dev bumps.
	if err := os.WriteFile(filepath.Join(dev, "pnpm-lock.yaml"), []byte(depFixture(t, "owner.pnpm-lock.yaml")), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, errOut, err := run(t, "app", "platform-updates", dev); err != nil {
		t.Fatalf("after the install: %v\n%s", err, errOut)
	}
}

// --- 🟢s ---

// JSON lists every file applied, never the capped display list.
func TestPlatformUpdateJSONListsEveryAppliedFile(t *testing.T) {
	files := map[string]string{}
	for i := 0; i < 21; i++ {
		files["f"+strconv.Itoa(i)+".txt"] = "x\n"
	}
	e := newPUEnv(t, puStaticSeed(t))
	sha := e.staffCommit(t, "main", puBranch, "Platform update", files)
	e.fake.pending = []map[string]any{puUpdate(sha, false)}
	dir := t.TempDir()
	writeManifestVersion(t, dir, gitSlug, "0.6.1")

	out, _, err := run(t, "app", "platform-updates", dir, "--json")
	if err != nil {
		t.Fatal(err)
	}
	var rep PlatformUpdateReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Applied) != 1 || len(rep.Applied[0].Files) != 21 || strings.Contains(strings.Join(rep.Applied[0].Files, ","), "more") {
		t.Fatalf("applied = %+v", rep.Applied)
	}
}

// --json: a failure before any update is read is still one JSON document.
func TestPlatformUpdateJSONReportsAManifestFailure(t *testing.T) {
	chdir(t, t.TempDir())
	out, _, err := run(t, "app", "platform-updates", t.TempDir(), "--json")
	if err == nil {
		t.Fatal("want an error for a directory with no manifest")
	}
	var rep map[string]json.RawMessage
	if jerr := json.Unmarshal([]byte(out), &rep); jerr != nil {
		t.Fatalf("stdout is not JSON: %v\n%q", jerr, out)
	}
	if string(rep["status"]) != `"error"` || len(rep["error"]) < 3 || string(rep["applied"]) != "[]" || string(rep["conflicts"]) != "[]" {
		t.Fatalf("report = %s", out)
	}
}

// --json: an applied update with no listed paths has "files": [], never null.
func TestPlatformUpdateJSONFilesIsNeverNull(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	sha := e.staffCommit(t, "main", puBranch, "Platform update", map[string]string{"UPDATE.md": "x\n"})
	u := puUpdate(sha, false)
	u["paths"] = []any{}
	e.fake.pending = []map[string]any{u}

	out, _, err := run(t, "app", "platform-updates", e.dir, "--json")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !strings.Contains(out, `"method": "merge"`) || !strings.Contains(out, `"files": []`) {
		t.Fatalf("want a merge with \"files\": []:\n%s", out)
	}
}

// The conflict markers are git's plain style whatever the developer configured
// (diff3 would put the base inside every hunk).
func TestPlatformUpdateConflictHunksIgnoreTheConfiguredStyle(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	cfg := filepath.Join(t.TempDir(), "gitconfig")
	if err := os.WriteFile(cfg, []byte("[merge]\n\tconflictStyle = diff3\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	files := puStaticSeed(t)
	files["main.js"] = "import { Civitai } from 'https://cdn.jsdelivr.net/npm/@civitai/sdk@0.35.0/+esm';\n" + puMainBody
	dev := newForeignRepo(t, files)

	out, _, err := run(t, "app", "platform-updates", dev, "--json")
	if !errors.Is(err, ErrUnmergedPlatformUpdate) {
		t.Fatalf("want a conflict, got %v", err)
	}
	var rep PlatformUpdateReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	if len(rep.Conflicts) != 1 || len(rep.Conflicts[0].Files) != 1 || len(rep.Conflicts[0].Files[0].Hunks) != 1 {
		t.Fatalf("report = %+v", rep)
	}
	if h := rep.Conflicts[0].Files[0].Hunks[0]; strings.Contains(h, "|||||||") {
		t.Fatalf("hunk carries the diff3 base section:\n%s", h)
	}
}

// An unborn HEAD (git init, nothing committed) takes the 3-way apply.
func TestPlatformUpdateUnbornHeadIsApplied(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	dev := filepath.Join(t.TempDir(), "fresh")
	if err := os.MkdirAll(dev, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dev, "init", "-q", "-b", "main")
	for p, c := range puStaticSeed(t) {
		if err := os.WriteFile(filepath.Join(dev, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if _, errOut, err := run(t, "app", "platform-updates", dev); err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	if got := puReadFile(t, filepath.Join(dev, "main.js")); got != puImportNew+puMainBody {
		t.Fatalf("main.js = %q", got)
	}
}

// From the civitai#10969 audit: an update the server could not read is not
// applied (nobody can) and not retried; the refusal carries the server's note.
func TestSubmitDoesNotApplyAnUnreadableRefusalEntry(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	e.fake.submitStatus = http.StatusConflict
	e.fake.submitResp = `{"code":"platform_update_missing","message":"missing","details":{"updates":[{"id":"` + puID +
		`","reason":"` + puReason + `","by":"` + puStaff + `","paths":["main.js"],"commitSha":"` + strings.Repeat("f", 40) +
		`","baseCommitSha":"` + strings.Repeat("a", 40) + `","unreadable":true}]}}`
	dev := newForeignRepo(t, puStaticSeed(t))

	_, errOut, err := run(t, "app", "submit", dev, "--yes")
	if !errors.Is(err, appapi.ErrPlatformUpdateMissing) {
		t.Fatalf("want the server's refusal, got %v\n%s", err, errOut)
	}
	if e.fake.submitCalls != 1 {
		t.Fatalf("submit calls = %d, want 1", e.fake.submitCalls)
	}
	if !strings.Contains(errOut, "  "+puID+" from "+puStaff+": "+puReason+" [its files could not be read from the source repo; Civitai staff can withdraw it]\n") {
		t.Fatalf("no server note:\n%s", errOut)
	}
	if strings.Contains(errOut, "could not fetch") || strings.Contains(err.Error(), "could not fetch") {
		t.Fatalf("tried to fetch an unreadable update:\n%s", errOut)
	}
}

// --- merged without a commit, outside a git checkout (civitai/civitai#10977) ---

// puOldServerNoShaMsg is the refusal of a server before civitai/civitai#10977.
const puOldServerNoShaMsg = "mergeCommitSha (a full lowercase commit id) is required when outcome is merged"

func puNonGitApp(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for p, c := range files {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// 🔴 An older server refuses `merged` without a commit with one specific
// BAD_REQUEST: ignored quietly, and the submit goes ahead.
func TestPlatformUpdateOutsideGitOldServerRefusalIsQuiet(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	e.fake.resolveRefuseNoSha = puOldServerNoShaMsg
	dir := puNonGitApp(t, puStaticSeed(t))

	_, errOut, err := run(t, "app", "submit", dir, "--yes")
	if err != nil {
		t.Fatalf("submit failed over the report: %v\n%s", err, errOut)
	}
	if e.fake.submitBody == nil {
		t.Fatal("the submit route was not reached")
	}
	if e.fake.resolveNoShaAttempts != 1 {
		t.Fatalf("CONTROL: no-sha merged requests = %d, want 1 (the refusal path was not exercised)", e.fake.resolveNoShaAttempts)
	}
	if strings.Contains(errOut, "Could not report") {
		t.Fatalf("the old server's refusal was printed:\n%s", errOut)
	}
}

// Any OTHER refusal of the report is still said (never fails the submit): the
// quiet case is that one message only.
func TestPlatformUpdateOutsideGitOtherReportRefusalIsPrinted(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	e.fake.resolveRefuseNoSha = "mergeCommitSha must be a full lowercase commit id"
	dir := puNonGitApp(t, puStaticSeed(t))

	_, errOut, err := run(t, "app", "submit", dir, "--yes")
	if err != nil {
		t.Fatalf("submit: %v\n%s", err, errOut)
	}
	if !strings.Contains(errOut, "Could not report platform update "+puID+" as merged to Civitai:") {
		t.Fatalf("a different refusal must be printed:\n%s", errOut)
	}
}

// Already applied outside a checkout: reported merged without a commit too,
// so it stops being listed and re-fetched.
func TestPlatformUpdateHeldOutsideGitIsReportedMerged(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	files := puStaticSeed(t)
	files["main.js"] = puImportNew + puMainBody
	dir := puNonGitApp(t, files)

	if _, errOut, err := run(t, "app", "platform-updates", dir); err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	if got := e.fake.resolved(); len(got) != 1 || got[0] != (puResolve{puID, "merged", ""}) {
		t.Fatalf("resolve calls = %+v, want merged with no commit", got)
	}
}

// --- a repository git refuses is not "outside git" ---

// puRefusedRepo runs `app platform-updates` on dir and asserts the refusal:
// ErrUnmergedPlatformUpdate, one line naming git's error and wantFix, nothing
// written, nothing reported.
func puRefusedRepo(t *testing.T, e *puEnv, dir, wantFatal, wantFix string) {
	t.Helper()
	_, errOut, err := run(t, "app", "platform-updates", dir)
	if !errors.Is(err, ErrUnmergedPlatformUpdate) {
		t.Fatalf("want ErrUnmergedPlatformUpdate, got %v\n%s", err, errOut)
	}
	if msg := err.Error(); strings.Contains(msg, "\n") || !strings.Contains(msg, wantFatal) || !strings.Contains(msg, wantFix) ||
		!strings.Contains(msg, "nothing was applied or reported") {
		t.Fatalf("error =\n%s\nwant one line with %q and %q", msg, wantFatal, wantFix)
	}
	if got := puReadFile(t, filepath.Join(dir, "main.js")); got != puImportOld+puMainBody {
		t.Fatalf("main.js was written: %q", got)
	}
	if got := e.fake.resolved(); len(got) != 0 || e.fake.resolveNoShaAttempts != 0 {
		t.Fatalf("reported: %+v (no-sha requests %d)", got, e.fake.resolveNoShaAttempts)
	}
}

// 🔴 Dubious ownership (WSL /mnt/c, a bind mount, a sudo clone): git refuses
// the checkout; it must not be treated as a plain directory.
func TestPlatformUpdateDubiousOwnershipCheckoutIsNotOutsideGit(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	dev := newForeignRepo(t, puStaticSeed(t))
	t.Setenv("GIT_TEST_ASSUME_DIFFERENT_OWNER", "1")
	puRefusedRepo(t, e, dev, "fatal: detected dubious ownership in repository",
		"if you trust it, run `git config --global --add safe.directory "+dev+"`")
}

// 🔴 A `.git` FILE pointing at a missing gitdir: a broken checkout, not a plain
// directory. git's wording varies by version (2.55: "fatal: not a git
// repository", which only the .git walk catches; 2.56: "fatal: gitfile does not
// point to a valid repository"), so pin git's fatal line, not its text.
func TestPlatformUpdateBrokenGitFileIsNotOutsideGit(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	dir := puNonGitApp(t, puStaticSeed(t))
	if err := os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+filepath.Join(t.TempDir(), "gone")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	puRefusedRepo(t, e, dir, "fatal: ", "repair the repository until `git status` works there")
}

// A bare repository has no .git and git does not say "not a git repository":
// only git's own verdict lets a directory count as outside git.
func TestPlatformUpdateBareRepositoryIsNotOutsideGit(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	dir := puNonGitApp(t, puStaticSeed(t))
	mustGit(t, dir, "init", "-q", "--bare")
	puRefusedRepo(t, e, dir, "fatal: this operation must be run in a work tree", "repair the repository")
}
