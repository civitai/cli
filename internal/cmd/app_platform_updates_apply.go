package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/civitai/cli/internal/appapi"
)

// STAFF PLATFORM UPDATES, APPLIED TO THE WORKING TREE.
//
// `git merge` of the recorded commit (app_platform_updates.go) needs a checkout
// that shares history with the app's source repository and has no uncommitted
// work. Many developers have neither: an app whose source lives in their own
// repository (GitHub, say) shares no history with civitai-apps-src/<slug>; a
// scaffolded app is not a git checkout at all; a tree mid-edit is dirty. For
// those the update is applied FILE BY FILE with a 3-way merge — the file at the
// update's base, the file at its commit, and the developer's file — so their own
// edits to the same files are kept, and a staff update never asks them to make
// the same edit by hand.
//
// 🔴 ALL OR NOTHING PER UPDATE. Every file of an update is planned before any is
// written; one conflict and nothing of that update is written. A conflict stops
// the run with a report an agent can act on (PlatformUpdateConflictError).
//
// 🔴 "ALREADY APPLIED" IS THE SERVER'S PREDICATE (puHolds), not byte
// equality: a developer who merged the update by hand beside their own edits
// must not be told it conflicts, every run, forever. It mirrors civitai's
// `platform-update-containment.ts` `updatePathGaps`: the line rule
// (puPathHolds) and the package.json / pnpm-lock.yaml dependency reading
// (app_platform_updates_deps.go). A pnpm-lock.yaml that neither holds nor merges
// is never hand-merged: the developer is told to run `pnpm install`.
//
// 🔴 REPORTED `merged` WITH THE COMMIT THAT HOLDS IT (reportHeld): the update's
// files committed and unchanged from HEAD, on a branch. That clears an earlier
// `conflicted` and stops it being listed. Outside a checkout it is reported
// `merged` WITHOUT a commit (civitai/civitai#10977); a server older than that
// refuses it with one specific BAD_REQUEST, which is ignored quietly.
//
// 🔴 COMMITTED ONLY WHEN THAT TOUCHES NOTHING ELSE. In a git checkout the files
// the update wrote are committed on their own (`git commit -- <paths>`), so the
// submit's provenance names a commit that holds them and the dirty-tree guard
// stays meaningful. When the developer already has uncommitted changes to one of
// those files, the update is left uncommitted beside them: committing would
// sweep their unfinished work into a commit they did not make.

// PlatformUpdateReport is what `civitai app platform-updates --json` prints.
type PlatformUpdateReport struct {
	Slug           string                   `json:"slug"`
	Status         string                   `json:"status"` // "ok" | "conflict" | "error"
	Applied        []PlatformUpdateApplied  `json:"applied"`
	AlreadyApplied []string                 `json:"alreadyApplied"`
	Conflicts      []PlatformUpdateConflict `json:"conflicts"`
	Error          string                   `json:"error,omitempty"`
}

// PlatformUpdateApplied is one update this run applied.
type PlatformUpdateApplied struct {
	ID     string   `json:"id"`
	Reason string   `json:"reason"`
	By     string   `json:"by"`
	Files  []string `json:"files"`
	// Method is "merge" (a git merge commit of the recorded commit) or "3-way"
	// (applied to the working tree file by file).
	Method string `json:"method"`
	// Commit is the commit that holds it; empty when it was left uncommitted
	// (not a git checkout, or beside the developer's own uncommitted changes).
	Commit string `json:"commit,omitempty"`
}

// PlatformUpdateConflict is one update that could not be applied.
type PlatformUpdateConflict struct {
	ID        string                       `json:"id"`
	Reason    string                       `json:"reason"`
	By        string                       `json:"by"`
	CommitSha string                       `json:"commitSha"`
	Files     []PlatformUpdateConflictFile `json:"files"`
	// Resolve is what to do, in one sentence.
	Resolve string `json:"resolve"`
}

// PlatformUpdateConflictFile is one file of a conflict.
type PlatformUpdateConflictFile struct {
	Path string `json:"path"`
	// Kind: "content" (both changed the same lines), "deleted-by-update" (you
	// changed a file the update deletes), "deleted-by-you" (you deleted a file the
	// update changes), "binary", or "unsupported" (a symlink, a submodule, a path
	// the CLI will not write).
	Kind string `json:"kind"`
	// Hunks are the conflicting regions, with git's conflict markers: yours
	// between <<<<<<< and =======, the update's between ======= and >>>>>>>.
	Hunks []string `json:"hunks,omitempty"`
	// UpdateDiff is the update's own change to this file (a unified diff from
	// its base to its commit): the edit to make by hand.
	UpdateDiff string `json:"updateDiff,omitempty"`
}

const puResolveSentence = "To resolve: edit the file(s) above so they carry the update's change, then run `civitai app submit` again; it detects the change and goes ahead."

// PlatformUpdateConflictError is a stop on a conflict. It is an
// ErrUnmergedPlatformUpdate, and carries the structured report.
type PlatformUpdateConflictError struct {
	Conflict PlatformUpdateConflict
	msg      string
}

func (e *PlatformUpdateConflictError) Error() string { return e.msg }
func (e *PlatformUpdateConflictError) Unwrap() error { return ErrUnmergedPlatformUpdate }

// puLazyHeader writes header before the first write, so a run whose only
// output is the one-line apply notice (written to the underlying writer) never
// prints the multi-line merge report's header.
type puLazyHeader struct {
	w      io.Writer
	header string
	done   bool
}

func (l *puLazyHeader) Write(p []byte) (int, error) {
	if !l.done {
		l.done = true
		if _, err := io.WriteString(l.w, l.header); err != nil {
			return 0, err
		}
	}
	return l.w.Write(p)
}

// puSender is the update's sender as the owner reads it.
func puSender(u appapi.PlatformUpdate) string {
	if u.By.Username != nil {
		if s := puText(strings.TrimSpace(*u.By.Username)); s != "" {
			return s
		}
	}
	return "Civitai staff"
}

// puFile is one file the update changes, with both sides' bytes (nil: absent).
type puFile struct {
	Path    string
	NewMode string
	Base    []byte
	Want    []byte
	// Unsupported names why the CLI will not write this path ("" when it will).
	Unsupported string
}

const puZeroSha = "0000000000000000000000000000000000000000"

// puBlob reads a blob from the object store at objDir.
func puBlob(objDir, sha string) ([]byte, error) {
	out, err := gitOutput(objDir, "cat-file", "blob", sha)
	if err != nil {
		return nil, err
	}
	return []byte(out), nil
}

// updateBase is the commit the update's change is measured from: its recorded
// baseCommitSha when that is here, else its commit's first parent (the update is
// one commit cut from its base, so the two are the same commit when both exist).
func puUpdateBase(objDir string, u appapi.PlatformUpdate) (string, error) {
	if platformUpdateShaRe.MatchString(u.BaseCommitSha) && u.BaseCommitSha != puZeroSha {
		if _, err := platformGit(objDir, "cat-file", "-e", u.BaseCommitSha+"^{commit}"); err == nil {
			return u.BaseCommitSha, nil
		}
	}
	out, err := gitOutput(objDir, "rev-parse", "--verify", "-q", u.CommitSha+"^1")
	if err != nil {
		return "", fmt.Errorf("the update's commit %s has no parent to measure it from", u.CommitSha)
	}
	return strings.TrimSpace(out), nil
}

// puUpdateFiles lists every file the update changes between base and its
// commit, with both sides read from objDir.
func puUpdateFiles(objDir, base, commit string) ([]puFile, error) {
	raw, err := gitOutput(objDir, "diff", "--raw", "-z", "--no-renames", "--no-abbrev", base, commit)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(raw, "\x00")
	var files []puFile
	for i := 0; i+1 < len(parts); i += 2 {
		head := strings.Fields(strings.TrimPrefix(parts[i], ":"))
		if len(head) < 5 {
			continue
		}
		oldMode, newMode, oldSha, newSha := head[0], head[1], head[2], head[3]
		f := puFile{Path: parts[i+1], NewMode: newMode}
		if bad := puUnsupportedMode(oldMode, newMode); bad != "" {
			f.Unsupported = bad
			files = append(files, f)
			continue
		}
		if oldSha != puZeroSha {
			if f.Base, err = puBlob(objDir, oldSha); err != nil {
				return nil, err
			}
		}
		if newSha != puZeroSha {
			if f.Want, err = puBlob(objDir, newSha); err != nil {
				return nil, err
			}
		}
		files = append(files, f)
	}
	return files, nil
}

func puUnsupportedMode(modes ...string) string {
	for _, m := range modes {
		switch m {
		case "120000":
			return "a symlink"
		case "160000":
			return "a submodule"
		}
	}
	return ""
}

// puSafePath is root/rel when rel is a plain relative path that stays under
// root and crosses no symlink; "" otherwise.
func puSafePath(root, rel string) string {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") || path.Clean(rel) != rel {
		return ""
	}
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if p == ".." || p == "." || puGitDirAlias(p) {
			return ""
		}
	}
	cur := root
	for _, p := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, p)
		fi, err := os.Lstat(cur)
		if err != nil {
			break // a missing directory is created
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return ""
		}
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	if fi, err := os.Lstat(full); err == nil && (fi.Mode()&os.ModeSymlink != 0 || fi.IsDir()) {
		return ""
	}
	return full
}

// puNTFSShortGit matches the 8.3 short names Windows can give `.git`: GIT~N,
// and git's own hashed form GI7EBA~N (the names `core.protectNTFS` refuses).
var puNTFSShortGit = regexp.MustCompile(`(?i)^(git|gi7eba)~[0-9]+$`)

// puHFSIgnorable is a code point HFS+ drops when comparing names, so `.g<U+200C>it`
// names `.git` there (`core.protectHFS`).
func puHFSIgnorable(r rune) bool {
	switch {
	case r >= 0x200C && r <= 0x200F, r >= 0x202A && r <= 0x202E, r >= 0x206A && r <= 0x206F, r == 0xFEFF:
		return true
	}
	return false
}

// puGitDirAlias reports a path component a filesystem may resolve to `.git`:
// `.git` in any case; with trailing dots or spaces (Windows strips them); a
// Windows short name (GIT~1); anything with `:` (an NTFS stream, `.git::$INDEX_ALLOCATION`);
// and anything with an HFS-ignorable code point. The CLI writes with os.WriteFile,
// not through git, so git's own protectNTFS/protectHFS never see these paths.
func puGitDirAlias(c string) bool {
	if strings.ContainsRune(c, ':') || puNTFSShortGit.MatchString(c) {
		return true
	}
	for _, r := range c {
		if puHFSIgnorable(r) {
			return true
		}
	}
	return strings.EqualFold(strings.TrimRight(c, ". "), ".git")
}

// puLineCounts counts each non-blank line, CRLF and LF alike.
func puLineCounts(s string) map[string]int {
	m := map[string]int{}
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSuffix(l, "\r")
		if strings.TrimSpace(l) == "" {
			continue
		}
		m[l]++
	}
	return m
}

// puPathHolds is civitai's `pathHoldsUpdate`: does `have` already hold the
// update's change to a file whose sides are `base` and `want` (nil: absent)?
// Byte-for-byte the update's, or — every side UTF-8 — every line it adds at
// least as often as it has it, and every line it removes at most as often.
func puPathHolds(want, base, have []byte) bool {
	if want == nil {
		return have == nil
	}
	if have == nil {
		return false
	}
	if bytes.Equal(have, want) {
		return true
	}
	if !utf8.Valid(want) || !utf8.Valid(have) || (base != nil && !utf8.Valid(base)) {
		return false
	}
	w, b, h := puLineCounts(string(want)), puLineCounts(string(base)), puLineCounts(string(have))
	changed := false
	seen := map[string]bool{}
	for _, m := range []map[string]int{w, b} {
		for line := range m {
			if seen[line] {
				continue
			}
			seen[line] = true
			if w[line] == b[line] {
				continue
			}
			changed = true
			if w[line] > b[line] && h[line] < w[line] {
				return false
			}
			if w[line] < b[line] && h[line] > w[line] {
				return false
			}
		}
	}
	return changed
}

func puIsBinary(bs ...[]byte) bool {
	for _, b := range bs {
		n := len(b)
		if n > 8000 {
			n = 8000
		}
		if bytes.IndexByte(b[:n], 0) >= 0 {
			return true
		}
	}
	return false
}

// puMerge3 runs `git merge-file -p` on the three sides. It returns the merged
// bytes and the number of conflicts (0: clean).
func puMerge3(ours, base, theirs []byte, labels [3]string) ([]byte, int, error) {
	tmp, err := os.MkdirTemp("", "civitai-pu-merge-")
	if err != nil {
		return nil, 0, err
	}
	defer os.RemoveAll(tmp)
	names := [3]string{filepath.Join(tmp, "ours"), filepath.Join(tmp, "base"), filepath.Join(tmp, "theirs")}
	for i, b := range [][]byte{ours, base, theirs} {
		if err := os.WriteFile(names[i], b, 0o600); err != nil {
			return nil, 0, err
		}
	}
	// The marker style is pinned: a developer's merge.conflictStyle=diff3/zdiff3
	// would put the base between the markers and change the hunks reported.
	// 🔴 `--no-diff3`, NOT `-c merge.conflictStyle=merge`: run outside a
	// repository (the temp files here), merge-file ignores the -c override and
	// still honours the global diff3/zdiff3 — measured on git 2.55. --no-diff3
	// beats both.
	c := exec.Command("git", "merge-file", "--no-diff3", "-p", "-L", labels[0], "-L", labels[1], "-L", labels[2], names[0], names[1], names[2])
	c.Env = gitScrubbedEnv(os.Environ())
	var stdout, stderr bytes.Buffer
	c.Stdout, c.Stderr = &stdout, &stderr
	err = c.Run()
	if err == nil {
		return stdout.Bytes(), 0, nil
	}
	if code := platformGitExitCode(err); code > 0 && code < 128 {
		return stdout.Bytes(), code, nil
	}
	return nil, 0, fmt.Errorf("git merge-file: %s", strings.TrimSpace(stderr.String()))
}

// puConflictHunks are the conflict-marked regions of merge-file's output.
func puConflictHunks(merged []byte) []string {
	var hunks []string
	var cur []string
	in := false
	for _, l := range strings.SplitAfter(string(merged), "\n") {
		if l == "" {
			continue
		}
		switch {
		case strings.HasPrefix(l, "<<<<<<< "):
			in, cur = true, []string{l}
		case in && strings.HasPrefix(l, ">>>>>>> "):
			cur = append(cur, l)
			hunks = append(hunks, strings.Join(cur, ""))
			in, cur = false, nil
		case in:
			cur = append(cur, l)
		}
	}
	return hunks
}

// puUpdateDiff is the update's own change to one file, from the first hunk
// header on.
func puUpdateDiff(objDir, base, commit, p string) string {
	out, err := gitOutput(objDir, "diff", "--no-color", "--no-ext-diff", "--no-renames", base, commit, "--", p)
	if err != nil {
		return ""
	}
	if i := strings.Index(out, "\n@@"); i >= 0 {
		return out[i+1:]
	}
	return out
}

// puWrite is one planned write (Del: remove the file).
type puWrite struct {
	Rel, Full string
	Data      []byte
	Del       bool
	Exec      bool
}

// puIsCRLF: a text file whose every line ends CRLF (Git for Windows' autocrlf
// working copy).
func puIsCRLF(b []byte) bool {
	n := bytes.Count(b, []byte("\n"))
	return n > 0 && bytes.Count(b, []byte("\r\n")) == n && !puIsBinary(b)
}

// puToLF turns CRLF into LF; nil (absent) and empty stay as they are.
func puToLF(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
}

func puToCRLF(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	return bytes.ReplaceAll(puToLF(b), []byte("\n"), []byte("\r\n"))
}

// puPlan plans the update's files against the tree at root. installs are
// lockfiles that do not hold the update and could not be merged: the
// developer's package manager must rewrite them (never written here).
//
// A CRLF working copy is compared and merged in LF, and written back in CRLF:
// otherwise every line differs and every apply is a whole-file conflict.
func puPlan(root, objDir, base string, u appapi.PlatformUpdate, files []puFile) (writes []puWrite, conflicts []PlatformUpdateConflictFile, installs []string, err error) {
	for _, f := range files {
		full := puSafePath(root, f.Path)
		conflict := func(kind string, hunks []string) {
			conflicts = append(conflicts, PlatformUpdateConflictFile{
				Path: puText(f.Path), Kind: kind, Hunks: hunks,
				UpdateDiff: puUpdateDiff(objDir, base, u.CommitSha, f.Path),
			})
		}
		if full == "" || f.Unsupported != "" {
			conflict("unsupported", nil)
			continue
		}
		var have []byte
		if b, rerr := os.ReadFile(full); rerr == nil {
			have = b
		} else if !errors.Is(rerr, os.ErrNotExist) {
			return nil, nil, nil, rerr
		}
		fWant, fBase, crlf := f.Want, f.Base, have != nil && puIsCRLF(have)
		if crlf {
			fWant, fBase, have = puToLF(f.Want), puToLF(f.Base), puToLF(have)
		}
		ending := func(b []byte) []byte {
			if crlf {
				return puToCRLF(b)
			}
			return b
		}
		if puHolds(f.Path, fWant, fBase, have) {
			continue
		}
		w := puWrite{Rel: f.Path, Full: full, Exec: f.NewMode == "100755"}
		switch {
		case (have == nil && fBase == nil) || (have != nil && fBase != nil && bytes.Equal(have, fBase)):
			// Untouched since the update's base: take the update's side whole.
			w.Data, w.Del = ending(fWant), fWant == nil
			writes = append(writes, w)
		case fWant == nil:
			conflict("deleted-by-update", nil)
		case have == nil:
			conflict("deleted-by-you", nil)
		case puIsBinary(have, fBase, fWant):
			conflict("binary", nil)
		default:
			baseText := fBase
			if baseText == nil {
				baseText = []byte{}
			}
			merged, n, merr := puMerge3(have, baseText, fWant,
				[3]string{"yours: " + f.Path, "base", "platform update " + u.ID})
			if merr != nil {
				return nil, nil, nil, merr
			}
			if n > 0 {
				if puIsLockfile(f.Path) {
					// A lockfile is the package manager's to rewrite, never a
					// hand merge: once it resolves the update's versions it holds
					// (puHolds' dependency reading).
					installs = append(installs, f.Path)
					continue
				}
				conflict("content", puConflictHunks(merged))
				continue
			}
			w.Data = ending(merged)
			writes = append(writes, w)
		}
	}
	return writes, conflicts, installs, nil
}

func puApplyWrites(writes []puWrite) error {
	for _, w := range writes {
		if w.Del {
			if err := os.Remove(w.Full); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(w.Full), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if w.Exec {
			mode = 0o755
		}
		if fi, err := os.Stat(w.Full); err == nil {
			mode = fi.Mode().Perm()
		}
		if err := os.WriteFile(w.Full, w.Data, mode); err != nil {
			return err
		}
	}
	return nil
}

// puConflictReport prints a conflict and returns its error.
func (r *platformUpdateRun) puConflictReport(ctx context.Context, u appapi.PlatformUpdate, verified bool, files []PlatformUpdateConflictFile) error {
	c := PlatformUpdateConflict{
		ID: u.ID, Reason: puText(strings.TrimSpace(u.Reason)), By: puSender(u), CommitSha: u.CommitSha,
		Files: files, Resolve: puResolveSentence,
	}
	if r.report != nil {
		r.report.Conflicts = append(r.report.Conflicts, c)
	}
	r.resolve(ctx, u, appapi.PlatformUpdateConflicted, "") // resolve skips it under noReport
	fmt.Fprintf(r.out, "Platform update %s (commit %s) conflicts with your changes in %s, so nothing was applied.\n", u.ID, u.CommitSha, r.dir)
	printPlatformUpdateSummary(r.out, u, verified, true)
	r.printConflictFiles(files)
	fmt.Fprintln(r.out, puResolveSentence)
	names := make([]string, 0, len(files))
	for _, f := range files {
		names = append(names, f.Path)
	}
	return &PlatformUpdateConflictError{Conflict: c, msg: fmt.Sprintf(
		"%s: platform update %s conflicts with your changes in %s — fix the file(s) as shown above, then run the command again",
		ErrUnmergedPlatformUpdate, u.ID, strings.Join(names, ", "))}
}

func (r *platformUpdateRun) printConflictFiles(files []PlatformUpdateConflictFile) {
	indent := func(s string) {
		for _, l := range strings.SplitAfter(s, "\n") {
			if l == "" {
				continue
			}
			fmt.Fprintf(r.out, "    %s", puText(strings.TrimSuffix(l, "\n"))+"\n")
		}
	}
	for _, f := range files {
		switch f.Kind {
		case "content":
			fmt.Fprintf(r.out, "  Conflict in %s:\n", f.Path)
			for _, h := range f.Hunks {
				indent(h)
			}
		case "deleted-by-update":
			fmt.Fprintf(r.out, "  Conflict in %s: the update deletes it, and you changed it.\n", f.Path)
		case "deleted-by-you":
			fmt.Fprintf(r.out, "  Conflict in %s: the update changes it, and you deleted it.\n", f.Path)
		case "binary":
			fmt.Fprintf(r.out, "  Conflict in %s: a binary file both you and the update changed.\n", f.Path)
		default:
			fmt.Fprintf(r.out, "  Conflict in %s: the CLI does not write this path (a symlink, a submodule or an unsafe path).\n", f.Path)
		}
		if f.UpdateDiff != "" {
			fmt.Fprintf(r.out, "  The update's change to %s (apply it by hand, keeping your own changes):\n", f.Path)
			indent(f.UpdateDiff)
		}
	}
}

// applyTree applies one update to the working tree at root, reading its
// commits from objDir. It returns whether it wrote anything.
func (r *platformUpdateRun) applyTree(ctx context.Context, u appapi.PlatformUpdate, verified bool, root, objDir string, isCheckout bool) (bool, error) {
	base, err := puUpdateBase(objDir, u)
	if err != nil {
		return false, fmt.Errorf("%w: platform update %s: %s; nothing was applied", ErrUnmergedPlatformUpdate, u.ID, err)
	}
	files, err := puUpdateFiles(objDir, base, u.CommitSha)
	if err != nil {
		return false, fmt.Errorf("%w: could not read platform update %s (%s); nothing was applied", ErrUnmergedPlatformUpdate, u.ID, puText(err.Error()))
	}
	writes, conflicts, installs, err := puPlan(root, objDir, base, u, files)
	if err != nil {
		return false, fmt.Errorf("%w: could not apply platform update %s to %s (%s); nothing was applied", ErrUnmergedPlatformUpdate, u.ID, r.dir, puText(err.Error()))
	}
	if len(conflicts) > 0 {
		return false, r.puConflictReport(ctx, u, verified, conflicts)
	}
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	if len(writes) == 0 && len(installs) == 0 {
		if r.report != nil {
			r.report.AlreadyApplied = append(r.report.AlreadyApplied, u.ID)
		}
		if isCheckout {
			r.reportHeld(ctx, u, root, paths)
		} else {
			r.resolve(ctx, u, appapi.PlatformUpdateMerged, "") // applied outside git: no commit to name
		}
		return false, nil
	}
	if len(writes) == 0 {
		return false, r.puInstallReport(u, root, installs)
	}
	rels := make([]string, 0, len(writes))
	for _, w := range writes {
		rels = append(rels, w.Rel)
	}
	// Decided BEFORE writing: the developer's own uncommitted changes to these
	// paths — tracked OR untracked — keep the update out of any commit. LITERAL
	// pathspecs: `pages/[id].tsx` is a glob to git, and would match pages/i.tsx.
	commit := false
	if isCheckout {
		st, serr := gitOutput(root, append([]string{"--literal-pathspecs", "status", "--porcelain", "-z", "--untracked-files=all", "--"}, rels...)...)
		commit = serr == nil && st == ""
	}
	if err := puApplyWrites(writes); err != nil {
		return false, fmt.Errorf("%w: writing platform update %s into %s failed partway (%s); check `git status` there", ErrUnmergedPlatformUpdate, u.ID, r.dir, puText(err.Error()))
	}
	all := make([]string, 0, len(rels))
	shown := make([]string, 0, len(rels))
	for i, p := range rels {
		all = append(all, puText(p))
		if i == platformUpdatePathsCap {
			shown = append(shown, fmt.Sprintf("and %d more", len(rels)-platformUpdatePathsCap))
		} else if i < platformUpdatePathsCap {
			shown = append(shown, puText(p))
		}
	}
	what := fmt.Sprintf("Applied Civitai platform update %s to %s (%s: %s)", u.ID, strings.Join(shown, ", "), puSender(u), puText(strings.TrimSpace(u.Reason)))
	applied := PlatformUpdateApplied{ID: u.ID, Reason: puText(strings.TrimSpace(u.Reason)), By: puSender(u), Files: all, Method: "3-way"}
	switch {
	case !isCheckout:
		fmt.Fprintf(r.raw, "%s.\n", what)
	case !commit:
		fmt.Fprintf(r.raw, "%s; it is not committed, because you have uncommitted changes to the same file(s).\n", what)
	default:
		sha, cerr := puCommit(root, u, writes)
		if cerr != nil {
			return true, fmt.Errorf("%w: applied platform update %s to %s but could not commit it (%s) — commit %s yourself, then run the command again",
				ErrUnmergedPlatformUpdate, u.ID, r.dir, puText(cerr.Error()), strings.Join(shown, ", "))
		}
		applied.Commit = sha
		fmt.Fprintf(r.raw, "%s and committed it as %s; push it so your repository keeps it.\n", what, sha[:12])
	}
	if !verified {
		fmt.Fprintf(r.raw, "  Could not verify that this update came from Civitai staff (the server did not confirm commit %s); review the change before you push it.\n", u.CommitSha)
	}
	if u.TouchesManifest {
		fmt.Fprintf(r.raw, "  It changes block.manifest.json or a storage hook, which decide what your app is allowed to do — review it before you submit.\n")
	}
	if r.report != nil {
		r.report.Applied = append(r.report.Applied, applied)
	}
	if len(installs) > 0 {
		return true, r.puInstallReport(u, root, installs)
	}
	// Committed, so HEAD holds it: reported merged with that commit (it clears
	// an earlier `conflicted` too). Never from a detached HEAD, and never for a
	// change left uncommitted.
	if isCheckout && commit {
		r.reportHeld(ctx, u, root, paths)
	}
	if !isCheckout {
		// Outside a checkout there is no commit: `merged` without one
		// (civitai/civitai#10977). An older server's refusal of that is quiet.
		r.resolve(ctx, u, appapi.PlatformUpdateMerged, "")
	}
	return true, nil
}

// reportHeld reports the update merged with HEAD when HEAD holds it: on a
// branch, born, with none of the update's paths changed from HEAD (tracked or
// not). The server only needs a commit that contains the update.
func (r *platformUpdateRun) reportHeld(ctx context.Context, u appapi.PlatformUpdate, root string, paths []string) {
	if r.noReport {
		return
	}
	if _, err := platformGit(root, "symbolic-ref", "-q", "HEAD"); err != nil {
		return
	}
	head, err := gitOutput(root, "rev-parse", "--verify", "-q", "HEAD")
	if err != nil {
		return
	}
	st, err := gitOutput(root, append([]string{"--literal-pathspecs", "status", "--porcelain", "-z", "--untracked-files=all", "--"}, paths...)...)
	if err != nil || st != "" {
		return
	}
	r.resolve(ctx, u, appapi.PlatformUpdateMerged, strings.TrimSpace(head))
}

// puInstallReport stops on a lockfile that needs the package manager: the
// rest of the update is applied; the lockfile is never hand-merged.
func (r *platformUpdateRun) puInstallReport(u appapi.PlatformUpdate, root string, installs []string) error {
	c := PlatformUpdateConflict{ID: u.ID, Reason: puText(strings.TrimSpace(u.Reason)), By: puSender(u), CommitSha: u.CommitSha,
		Files: []PlatformUpdateConflictFile{}}
	var cmds []string
	for _, p := range installs {
		dir := filepath.Join(root, filepath.FromSlash(path.Dir(p)))
		cmd := "pnpm install --dir " + shellQuote(dir)
		cmds = append(cmds, cmd)
		c.Files = append(c.Files, PlatformUpdateConflictFile{Path: puText(p), Kind: "needs-install"})
		fmt.Fprintf(r.out, "Platform update %s changes the dependencies in %s, which could not be merged with yours. Run:\n  %s\n", u.ID, puText(p), cmd)
	}
	c.Resolve = "Run " + strings.Join(cmds, " && ") + ", then run the command again; the lockfile counts as updated once it resolves the update's versions."
	fmt.Fprintln(r.out, "then run the command again; the lockfile counts as updated once it resolves the update's versions.")
	if r.report != nil {
		r.report.Conflicts = append(r.report.Conflicts, c)
	}
	return &PlatformUpdateConflictError{Conflict: c, msg: fmt.Sprintf(
		"%s: platform update %s needs `%s` to update its lockfile, then run the command again",
		ErrUnmergedPlatformUpdate, u.ID, strings.Join(cmds, " && "))}
}

// puCommit commits exactly the update's paths and returns the new HEAD.
// Literal pathspecs throughout: a path is a name, never a glob.
func puCommit(root string, u appapi.PlatformUpdate, writes []puWrite) (string, error) {
	var add, del, all []string
	for _, w := range writes {
		all = append(all, w.Rel)
		if w.Del {
			del = append(del, w.Rel)
		} else {
			add = append(add, w.Rel)
		}
	}
	if len(add) > 0 {
		if out, err := platformGit(root, append([]string{"--literal-pathspecs", "add", "--"}, add...)...); err != nil {
			return "", errors.New(gitErrLine(out))
		}
	}
	if len(del) > 0 {
		if out, err := platformGit(root, append([]string{"--literal-pathspecs", "rm", "-q", "--cached", "--ignore-unmatch", "--"}, del...)...); err != nil {
			return "", errors.New(gitErrLine(out))
		}
	}
	msg := "Apply Civitai platform update " + u.ID
	if reason := puText(strings.TrimSpace(u.Reason)); reason != "" {
		msg += "\n\n" + reason
	}
	if out, err := platformGit(root, append([]string{"--literal-pathspecs", "commit", "-q", "-m", msg, "--"}, all...)...); err != nil {
		return "", errors.New(gitErrLine(out))
	}
	head, err := gitOutput(root, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(head), nil
}

// fetchInto fetches the update's commit into the repository at objDir: by sha,
// then by its branch when the server named one. It reports whether the commit
// is there afterwards, with the last fetch's output.
func (r *platformUpdateRun) fetchInto(objDir string, u appapi.PlatformUpdate) (bool, string) {
	have := func() bool {
		_, err := platformGit(objDir, "cat-file", "-e", u.CommitSha+"^{commit}")
		return err == nil
	}
	if have() {
		return true, ""
	}
	out, _ := platformGit(objDir, r.gitArgs("fetch", "--no-tags", "--", r.sourceURL, u.CommitSha)...)
	if !have() && u.Branch != "" {
		out, _ = platformGit(objDir, r.gitArgs("fetch", "--no-tags", "--", r.sourceURL, u.Branch)...)
	}
	if have() && platformUpdateShaRe.MatchString(u.BaseCommitSha) && u.BaseCommitSha != puZeroSha {
		if _, err := platformGit(objDir, "cat-file", "-e", u.BaseCommitSha+"^{commit}"); err != nil {
			_, _ = platformGit(objDir, r.gitArgs("fetch", "--no-tags", "--", r.sourceURL, u.BaseCommitSha)...)
		}
	}
	return have(), out
}

// applyOutsideCheckout applies one update to a directory that is not a git
// checkout, reading its commits from a scratch repository.
func (r *platformUpdateRun) applyOutsideCheckout(ctx context.Context, u appapi.PlatformUpdate) (bool, error) {
	if r.scratch == "" {
		tmp, err := os.MkdirTemp("", "civitai-pu-objects-")
		if err != nil {
			return false, err
		}
		if out, err := platformGit(tmp, "init", "-q", "--bare"); err != nil {
			os.RemoveAll(tmp)
			return false, fmt.Errorf("%w: could not prepare to fetch platform update %s (%s)", ErrUnmergedPlatformUpdate, u.ID, gitErrLine(out))
		}
		r.scratch = tmp
	}
	ok, out := r.fetchInto(r.scratch, u)
	if !ok {
		return false, fmt.Errorf("%w: could not fetch platform update %s from %s (%s); nothing was applied — run the command again",
			ErrUnmergedPlatformUpdate, u.ID, puText(r.sourceURL), gitErrLine(out))
	}
	return r.applyTree(ctx, u, r.verify(ctx, u.CommitSha), r.dir, r.scratch, false)
}
