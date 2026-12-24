package cmd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// outputDirError is the ONE wording of "the output directory could not be
// created", shared by the real run (downloadOne's MkdirAll) and the dry-run
// plan (checkOutputDir), so the two cannot drift. `dir` is user-typed: see the
// comment above downloadOne's MkdirAll for why it is not gated.
func outputDirError(dir string, err error) error {
	return fmt.Errorf("create output directory %s: %w", dir, err)
}

// isRealDirectory is the ONE predicate for "this download target is an existing
// real directory, so the final rename of its .part can never succeed" — shared by
// `download` (checkTargetNotDir, civitai/cli#1027) and `generate`
// (downloadBlobTo, civitai/cli#1030), which word their refusals differently
// because their flags differ. os.Lstat, not os.Stat: a SYMLINK to a directory is
// not one, because os.Rename replaces the link itself and succeeds.
func isRealDirectory(target string) bool {
	info, err := os.Lstat(target)
	return err == nil && info.IsDir()
}

// checkTargetNotDir is the ONE refusal of a target that is an existing real
// directory (civitai/cli#1027), shared by the real run (downloadOne) and the
// dry-run plan (printDownloadPlan) so the two cannot drift. Without it the real
// run streamed and hashed the WHOLE file and only then failed to rename the
// ".part" over the directory ("rename X.part X: file exists"), while the dry
// run planned "would download" and exited 0. It returns nil for anything else.
//
// os.Lstat, not os.Stat: a SYMLINK to a directory is not refused, because the
// real run's rename replaces the link itself and succeeds (the issue's control).
// A trailing slash ("--out link/") makes Lstat follow the link, which is right
// too: the real run then writes "link/.part" inside the directory and fails the
// rename onto it.
//
// The error is untagged → exit 1, the code the real run already exited with, so
// a script branching on it sees no change; only the wasted transfer is gone.
// With --out the target IS o.out, bytes the user typed, echoed raw exactly as
// outputDirError echoes `dir` (saferune does not apply to user input, #393).
// Otherwise its leaf is the SERVER's file name (see targetPath), so it is
// sanitised.
func checkTargetNotDir(target string, o *downloadOpts) error {
	if !isRealDirectory(target) {
		return nil
	}
	if o.out != "" {
		return fmt.Errorf("refusing to download: --out %s is an existing directory, not a file path — pass a file path inside it, or use --out-dir to save the file there under its server name", o.out)
	}
	// The advice names only flags the current mode accepts: --out conflicts with
	// --all and with --layout, and --out-dir conflicts with --layout, so a hint
	// naming them there would send the user straight into a usage error.
	advice := "move it aside, or choose another path with --out <file> or --out-dir <dir>"
	switch {
	case o.layout != "":
		advice = "move it aside"
	case o.all:
		advice = "move it aside, or choose another directory with --out-dir <dir>"
	}
	return fmt.Errorf("refusing to download: target %s is an existing directory — %s", safeTermSingle(target), advice)
}

// checkOutputDir predicts, WITHOUT creating anything, whether the real run's
// os.MkdirAll(dir) would fail (civitai/cli#963), and returns an error in the
// real run's wording ("create output directory <dir>: …") — or nil. For a
// regular file in the path the error is byte-identical to MkdirAll's; for an
// unwritable directory the errno is access(2)'s PREDICTION, and for an
// unsearchable ancestor the cause is the stat that failed, so those match the
// real run's failure and exit code but not always its exact text.
//
// It walks up from dir to the nearest path that exists:
//   - an existing NON-directory there is a path component MkdirAll cannot
//     descend through ("mkdir f: not a directory");
//   - an existing directory with nothing missing below it needs no creation;
//   - otherwise MkdirAll would create the first missing component inside that
//     directory, so the directory must be writable and searchable
//     (dirCreatable; a read-only filesystem fails here too).
//
// It is a prediction, not a lock: the filesystem can change between the dry
// run and the real run. It does not check that the final file can be written
// into an EXISTING directory — the real run fails that at the ".part" create,
// after the transfer has started, which is outside what #963 covers; the help
// says so.
func checkOutputDir(dir string) error {
	if dir == "" || dir == "." {
		return nil // matches downloadOne, which skips MkdirAll for these
	}
	p := filepath.Clean(dir)
	firstMissing := ""
	for {
		info, err := os.Stat(p)
		if err == nil {
			if !info.IsDir() {
				return outputDirError(dir, &fs.PathError{Op: "mkdir", Path: p, Err: syscall.ENOTDIR})
			}
			break
		}
		// ENOTDIR: some ancestor is a regular file. Keep walking up so the
		// error names that file, as MkdirAll's own recursion does.
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
			return outputDirError(dir, err)
		}
		// A DANGLING symlink stats as not-exist, but it occupies the name, so
		// MkdirAll fails on it with EEXIST rather than creating it.
		if _, lerr := os.Lstat(p); lerr == nil {
			return outputDirError(dir, &fs.PathError{Op: "mkdir", Path: p, Err: syscall.EEXIST})
		}
		firstMissing = p
		parent := filepath.Dir(p)
		if parent == p {
			break // no existing ancestor at all (e.g. a missing volume)
		}
		p = parent
	}
	if firstMissing == "" {
		return nil // dir already exists
	}
	if err := dirCreatable(p); err != nil {
		return outputDirError(dir, &fs.PathError{Op: "mkdir", Path: firstMissing, Err: err})
	}
	return nil
}
