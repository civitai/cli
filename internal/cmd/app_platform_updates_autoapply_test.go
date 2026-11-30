package cmd

import (
	"archive/zip"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A staff platform update must not get in the developer's way: `app submit`
// (and `app pull`) apply it to the working tree with a 3-way merge wherever the
// app lives — a repository with its own history (an app whose source is on
// GitHub), a directory that is not a git checkout, a tree with uncommitted
// work — say so in one line, and carry on. A conflict stops with everything an
// agent needs to fix it: the update, its reason and sender, each file with the
// conflicting hunk, the update's own change for that file, and what to run.

// The service-status shape: a static app with no package.json and no lockfile,
// whose update bumps one CDN import line in main.js.
const (
	puImportOld = "import { Civitai } from 'https://cdn.jsdelivr.net/npm/@civitai/sdk@0.33.0/+esm';\n"
	puImportNew = "import { Civitai } from 'https://cdn.jsdelivr.net/npm/@civitai/sdk@0.40.0/+esm';\n"
	puMainBody  = "\nconst civitai = new Civitai();\nrender(civitai);\n"
	puDevLine   = "// developer's own change, far from the import\n"
)

func puStaticSeed(t *testing.T) map[string]string {
	t.Helper()
	return map[string]string{
		"block.manifest.json": manifestText(t, gitSlug, "0.6.1"),
		"index.html":          "<html><script type=\"module\" src=\"main.js\"></script></html>\n",
		"main.js":             puImportOld + puMainBody,
	}
}

// newForeignRepo is the developer's own repository (GitHub, say): the same
// files, its OWN history, nothing shared with the platform's source repository.
func newForeignRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "service-status")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "init", "-q", "-b", "main")
	for p, c := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
		mustGit(t, dir, "--literal-pathspecs", "add", "--", p)
	}
	mustGit(t, dir, "commit", "-q", "-m", "developer's own history")
	return dir
}

// bundleFile returns one file's content from a submit body's base64 ZIP.
func bundleFile(t *testing.T, body map[string]json.RawMessage, name string) (string, bool) {
	t.Helper()
	var b64 string
	if err := json.Unmarshal(body["bundleBase64"], &b64); err != nil {
		t.Fatalf("bundleBase64: %v", err)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		if f.Name == name {
			rc, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(rc)
			rc.Close()
			return string(b), true
		}
	}
	return "", false
}

func puReadFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// puStaticUpdate pushes the CDN bump to the platform's source repository and
// lists it pending.
func puStaticUpdate(t *testing.T, e *puEnv) string {
	t.Helper()
	sha := e.staffCommit(t, "main", puBranch, "Platform update", map[string]string{"main.js": puImportNew + puMainBody})
	e.fake.pending = []map[string]any{puUpdate(sha, false, map[string]any{"path": "main.js", "operation": "update"})}
	e.fake.verified[sha] = true
	return sha
}

// 🔴 Koen's case: `app submit` from the developer's own repository (unrelated
// history, no package.json) applies the update with a 3-way merge — the
// developer's own edit to the same file is kept — commits just that file, says
// so in ONE line, and submits a bundle that carries it.
func TestSubmitAutoAppliesPlatformUpdateToAForeignRepo(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	files := puStaticSeed(t)
	files["main.js"] = puImportOld + puMainBody + puDevLine
	dev := newForeignRepo(t, files)
	before := strings.TrimSpace(mustGitOut(t, dev, "rev-parse", "HEAD"))

	out, errOut, err := run(t, "app", "submit", dev, "--yes")
	if err != nil {
		t.Fatalf("submit: %v\n%s\n%s", err, out, errOut)
	}
	wantMain := puImportNew + puMainBody + puDevLine
	if got := puReadFile(t, filepath.Join(dev, "main.js")); got != wantMain {
		t.Fatalf("main.js after the apply =\n%q\nwant\n%q", got, wantMain)
	}
	if got, ok := bundleFile(t, e.fake.submitBody, "main.js"); !ok || got != wantMain {
		t.Fatalf("the bundle's main.js =\n%q (present %v)\nwant\n%q", got, ok, wantMain)
	}
	after := strings.TrimSpace(mustGitOut(t, dev, "rev-parse", "HEAD"))
	if after == before {
		t.Fatal("the applied update was not committed")
	}
	if parent := strings.TrimSpace(mustGitOut(t, dev, "rev-parse", "HEAD^")); parent != before {
		t.Fatalf("the update commit's parent = %s, want the developer's HEAD %s", parent, before)
	}
	if changed := strings.TrimSpace(mustGitOut(t, dev, "show", "--name-only", "--format=", "HEAD")); changed != "main.js" {
		t.Fatalf("the update commit touches %q, want only main.js", changed)
	}
	if st := mustGitOut(t, dev, "status", "--porcelain"); st != "" {
		t.Fatalf("the tree is not clean after the apply:\n%s", st)
	}
	wantLine := "Applied Civitai platform update " + puID + " to main.js (" + puStaff + ": " + puReason +
		") and committed it as " + after[:12] + "; push it so your repository keeps it.\n"
	if !strings.Contains(errOut, wantLine) {
		t.Fatalf("want the one-line notice on stderr:\n%s\ngot:\n%s", wantLine, errOut)
	}
	if strings.Contains(errOut, "Civitai staff pushed") {
		t.Fatalf("a clean apply must be one line, not the merge report:\n%s", errOut)
	}
	if got := string(e.fake.submitBody["sourceCommit"]); got != `"`+after+`"` {
		t.Fatalf("sourceCommit = %s, want the update commit %s", got, after)
	}
	if got := e.fake.resolved(); len(got) != 1 || got[0] != (puResolve{puID, "merged", after}) {
		t.Fatalf("resolve calls = %+v, want merged with the update commit %s", got, after)
	}
}

// A directory that is not a git checkout (every scaffolded app starts that
// way) gets the update written into it, and the submit goes ahead.
func TestSubmitAutoAppliesPlatformUpdateToANonGitDir(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	dir := t.TempDir()
	for p, c := range puStaticSeed(t) {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	_, errOut, err := run(t, "app", "submit", dir, "--yes")
	if err != nil {
		t.Fatalf("submit: %v\n%s", err, errOut)
	}
	if got := puReadFile(t, filepath.Join(dir, "main.js")); got != puImportNew+puMainBody {
		t.Fatalf("main.js = %q", got)
	}
	if got, _ := bundleFile(t, e.fake.submitBody, "main.js"); got != puImportNew+puMainBody {
		t.Fatalf("the bundle's main.js = %q", got)
	}
	wantLine := "Applied Civitai platform update " + puID + " to main.js (" + puStaff + ": " + puReason + ").\n"
	if !strings.Contains(errOut, wantLine) {
		t.Fatalf("want on stderr:\n%s\ngot:\n%s", wantLine, errOut)
	}
	// No commit to name: reported merged WITHOUT one (civitai/civitai#10977).
	if got := e.fake.resolved(); len(got) != 1 || got[0] != (puResolve{puID, "merged", ""}) || e.fake.resolveNoShaAttempts != 1 {
		t.Fatalf("resolve calls = %+v (no-sha requests %d), want one merged with no commit", got, e.fake.resolveNoShaAttempts)
	}
}

// 🔴 Already applied (by hand, beside the developer's own edits): nothing is
// written, nothing committed, nothing printed, and the submit goes ahead.
func TestSubmitPlatformUpdateAlreadyAppliedIsANoop(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	puStaticUpdate(t, e)
	files := puStaticSeed(t)
	files["main.js"] = puDevLine + puImportNew + puMainBody
	dev := newForeignRepo(t, files)
	before := strings.TrimSpace(mustGitOut(t, dev, "rev-parse", "HEAD"))

	_, errOut, err := run(t, "app", "submit", dev, "--yes")
	if err != nil {
		t.Fatalf("submit: %v\n%s", err, errOut)
	}
	if after := strings.TrimSpace(mustGitOut(t, dev, "rev-parse", "HEAD")); after != before {
		t.Fatalf("HEAD moved for an update the tree already holds (%s → %s)", before, after)
	}
	if got := puReadFile(t, filepath.Join(dev, "main.js")); got != files["main.js"] {
		t.Fatalf("main.js was rewritten: %q", got)
	}
	if strings.Contains(errOut, "platform update") {
		t.Fatalf("a no-op must print nothing about the update:\n%s", errOut)
	}
	if e.fake.submitBody == nil {
		t.Fatal("the submit route was not reached")
	}
	// Held at HEAD: reported merged with HEAD, so it stops being listed.
	if got := e.fake.resolved(); len(got) != 1 || got[0] != (puResolve{puID, "merged", before}) {
		t.Fatalf("resolve calls = %+v, want merged with HEAD %s", got, before)
	}
}

// 🔴 A conflict stops the submit before anything is written or uploaded, and
// says exactly what to do: the update's id, reason and sender, the file, the
// conflicting hunk, the update's own change to that file, and the command to
// run once it is fixed. `app platform-updates --json` reports the same thing
// for an agent.
func TestSubmitPlatformUpdateConflictIsExplained(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	sha := puStaticUpdate(t, e)
	const devImport = "import { Civitai } from 'https://cdn.jsdelivr.net/npm/@civitai/sdk@0.35.0/+esm';\n"
	files := puStaticSeed(t)
	files["main.js"] = devImport + puMainBody
	dev := newForeignRepo(t, files)
	before := strings.TrimSpace(mustGitOut(t, dev, "rev-parse", "HEAD"))

	_, errOut, err := run(t, "app", "submit", dev, "--yes")
	if !errors.Is(err, ErrUnmergedPlatformUpdate) {
		t.Fatalf("want ErrUnmergedPlatformUpdate, got %v\n%s", err, errOut)
	}
	if e.fake.submitBody != nil {
		t.Fatal("the submit route was reached despite the conflict")
	}
	if got := puReadFile(t, filepath.Join(dev, "main.js")); got != files["main.js"] {
		t.Fatalf("main.js was touched on a conflict: %q", got)
	}
	if after := strings.TrimSpace(mustGitOut(t, dev, "rev-parse", "HEAD")); after != before {
		t.Fatal("HEAD moved on a conflict")
	}
	for _, want := range []string{
		"Platform update " + puID + " (commit " + sha + ") conflicts with your changes in " + dev + ", so nothing was applied.\n",
		"  " + puStaff + " updated your app: " + puReason + "\n",
		"  Conflict in main.js:\n",
		"    <<<<<<< yours: main.js\n    " + devImport + "    =======\n    " + puImportNew + "    >>>>>>> platform update " + puID + "\n",
		"  The update's change to main.js (apply it by hand, keeping your own changes):\n",
		"    -" + puImportOld,
		"    +" + puImportNew,
		"To resolve: edit the file(s) above so they carry the update's change, then run `civitai app submit` again; it detects the change and goes ahead.\n",
	} {
		if !strings.Contains(errOut, want) {
			t.Fatalf("stderr lacks:\n%s\ngot:\n%s", want, errOut)
		}
	}

	// The same report as JSON, for an agent.
	out, _, err := run(t, "app", "platform-updates", dev, "--json")
	if !errors.Is(err, ErrUnmergedPlatformUpdate) {
		t.Fatalf("platform-updates --json: want ErrUnmergedPlatformUpdate, got %v\n%s", err, out)
	}
	var rep struct {
		Slug      string `json:"slug"`
		Status    string `json:"status"`
		Conflicts []struct {
			ID        string `json:"id"`
			Reason    string `json:"reason"`
			By        string `json:"by"`
			CommitSha string `json:"commitSha"`
			Files     []struct {
				Path       string   `json:"path"`
				Kind       string   `json:"kind"`
				Hunks      []string `json:"hunks"`
				UpdateDiff string   `json:"updateDiff"`
			} `json:"files"`
			Resolve string `json:"resolve"`
		} `json:"conflicts"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, out)
	}
	if rep.Slug != gitSlug || rep.Status != "conflict" || len(rep.Conflicts) != 1 {
		t.Fatalf("report = %+v", rep)
	}
	c := rep.Conflicts[0]
	if c.ID != puID || c.Reason != puReason || c.By != puStaff || c.CommitSha != sha || len(c.Files) != 1 {
		t.Fatalf("conflict = %+v", c)
	}
	f := c.Files[0]
	if f.Path != "main.js" || f.Kind != "content" || len(f.Hunks) != 1 ||
		!strings.Contains(f.Hunks[0], devImport) || !strings.Contains(f.Hunks[0], puImportNew) ||
		!strings.Contains(f.UpdateDiff, "-"+puImportOld) || !strings.Contains(f.UpdateDiff, "+"+puImportNew) {
		t.Fatalf("file = %+v", f)
	}
	if !strings.Contains(c.Resolve, "civitai app submit") {
		t.Fatalf("resolve = %q", c.Resolve)
	}
}

// 🔴 The server is the judge. An update the CLI's listing does not offer (one
// reported merged elsewhere — App Assistant, another checkout — but shipped in
// no approved version) is still refused by the server's bundle check. The
// refusal names its commits, so the CLI applies it and submits once more.
func TestSubmitAppliesWhatTheServersRefusalNamesAndRetries(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	sha := e.staffCommit(t, "main", puBranch, "Platform update", map[string]string{"main.js": puImportNew + puMainBody})
	base := strings.TrimSpace(mustGitOut(t, e.srcBare(), "rev-parse", sha+"^"))
	e.fake.pending = nil // listPending does not offer it
	e.fake.submitStatus = http.StatusConflict
	e.fake.submitRefusals = 1
	e.fake.submitResp = `{"code":"platform_update_missing","message":"this bundle does not contain a platform update",` +
		`"details":{"updates":[{"id":"` + puID + `","reason":"` + puReason + `","by":"` + puStaff + `","paths":["main.js"],` +
		`"commitSha":"` + sha + `","baseCommitSha":"` + base + `"}]}}`
	dev := newForeignRepo(t, puStaticSeed(t))

	_, errOut, err := run(t, "app", "submit", dev, "--yes")
	if err != nil {
		t.Fatalf("submit: %v\n%s", err, errOut)
	}
	if e.fake.submitCalls != 2 {
		t.Fatalf("submit calls = %d, want 2 (refused, then the retry)", e.fake.submitCalls)
	}
	if got, _ := bundleFile(t, e.fake.submitBody, "main.js"); got != puImportNew+puMainBody {
		t.Fatalf("the retried bundle's main.js = %q", got)
	}
	if !strings.Contains(errOut, "Applied Civitai platform update "+puID+" to main.js (") {
		t.Fatalf("no apply notice:\n%s", errOut)
	}
	if len(e.fake.resolved()) != 0 {
		t.Fatalf("an update the refusal named must not be reported: %+v", e.fake.resolved())
	}
}

// 🔴 An update the refusal named that CONFLICTS is explained and not retried,
// and is NOT reported `conflicted`: it may be `merged` on the server already
// (App Assistant's report), and a `conflicted` report would rewrite that.
func TestSubmitRefusalNamedUpdateConflictIsNotReported(t *testing.T) {
	e := newPUEnv(t, puStaticSeed(t))
	sha := e.staffCommit(t, "main", puBranch, "Platform update", map[string]string{"main.js": puImportNew + puMainBody})
	e.fake.submitStatus = http.StatusConflict
	e.fake.submitResp = `{"code":"platform_update_missing","message":"missing","details":{"updates":[{"id":"` + puID +
		`","reason":"` + puReason + `","by":"` + puStaff + `","paths":["main.js"],"commitSha":"` + sha + `"}]}}`
	files := puStaticSeed(t)
	files["main.js"] = "import { Civitai } from 'https://cdn.jsdelivr.net/npm/@civitai/sdk@0.35.0/+esm';\n" + puMainBody
	dev := newForeignRepo(t, files)

	_, errOut, err := run(t, "app", "submit", dev, "--yes")
	if !errors.Is(err, ErrUnmergedPlatformUpdate) {
		t.Fatalf("want ErrUnmergedPlatformUpdate, got %v\n%s", err, errOut)
	}
	if e.fake.submitCalls != 1 {
		t.Fatalf("submit calls = %d, want 1 (no retry over a conflict)", e.fake.submitCalls)
	}
	if !strings.Contains(errOut, "  Conflict in main.js:\n") {
		t.Fatalf("the conflict was not explained:\n%s", errOut)
	}
	if got := e.fake.resolved(); len(got) != 0 {
		t.Fatalf("reported an update the listing never offered: %+v", got)
	}
}
