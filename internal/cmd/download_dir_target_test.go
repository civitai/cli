package cmd

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/civitai/cli/pkg/civitai"
)

// Regression coverage for civitai/cli#1027: a target that is an existing REAL
// directory. The dry run planned "would download" and exited 0, while the real
// run streamed and hashed the whole file, then failed to rename the ".part" over
// the directory and exited 1. Both now refuse up front with the same error and
// the same (generic, 1) exit code, transferring and writing nothing. A SYMLINK
// to a directory is still downloaded: the real run replaces the link.

// assertGenericExit pins exit code 1 the way AGENTS.md item 7 requires — by
// classification, never by message: main.exitCode maps an error carrying none
// of these to exitGeneric (1). The net.Error check is stricter than main's
// isNetworkErr (item 24), so it cannot pass where exit 5 would be chosen.
func assertGenericExit(t *testing.T, err error) {
	t.Helper()
	for _, s := range []error{ErrUsage, civitai.ErrBadRequest, civitai.ErrUnauthorized, civitai.ErrNotFound, civitai.ErrRateLimited, civitai.ErrNetwork} {
		if errors.Is(err, s) {
			t.Errorf("error %q is classified as %q; want unclassified (exit 1, as the real run exited before #1027)", err, s)
		}
	}
	var ne net.Error
	if errors.As(err, &ne) {
		t.Errorf("error %q is a net.Error and would exit 5", err)
	}
}

// dirTargetRefused drives the dry run then the real run against a target that
// is an existing directory, and checks every promise of #1027's restoration
// check: both fail, with the SAME error naming the target, at exit 1; the plan
// says blocked rather than "would download"; nothing is transferred; and the
// directory is left exactly as it was (still a directory, still empty, no .part).
func dirTargetRefused(t *testing.T, d *dlServer, dir string, wantMsg string, args ...string) {
	t.Helper()
	plan, _, dryErr := run(t, append(append([]string{}, args...), "--dry-run")...)
	if dryErr == nil {
		t.Fatalf("dry run exited 0 for a target that is an existing directory:\n%s", plan)
	}
	if strings.Contains(plan, "status: would download") {
		t.Errorf("dry run still planned \"would download\":\n%s", plan)
	}
	if !strings.Contains(plan, "status: blocked — "+wantMsg) {
		t.Errorf("plan should mark the file blocked with %q:\n%s", wantMsg, plan)
	}

	_, _, realErr := run(t, args...)
	if realErr == nil {
		t.Fatal("the real run must refuse a directory target")
	}
	for _, e := range []error{dryErr, realErr} {
		if e.Error() != wantMsg {
			t.Errorf("error = %q\nwant    %q", e, wantMsg)
		}
		assertGenericExit(t, e)
	}
	if d.dlHits != 0 {
		t.Errorf("the refusal must come before any transfer (dlHits=%d)", d.dlHits)
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		t.Fatalf("the directory target was changed: info=%v err=%v", info, err)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("the directory target gained entries: %v", ents)
	}
	if _, err := os.Lstat(strings.TrimSuffix(dir, string(filepath.Separator)) + ".part"); err == nil {
		t.Error("a .part file was left beside the directory")
	}
}

func TestDownloadRefusesAnOutThatIsAnExistingDirectory(t *testing.T) {
	for _, tc := range []struct {
		name  string
		slash bool
		flags []string
	}{
		{"plain", false, nil},
		{"trailing slash", true, nil},
		{"with --force", false, []string{"--force"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := parityServer(t)
			dir := filepath.Join(t.TempDir(), "existing")
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			out := dir
			if tc.slash {
				out += string(filepath.Separator)
			}
			want := "refusing to download: --out " + out + " is an existing directory, not a file path — pass a file path inside it, or use --out-dir to save the file there under its server name"
			dirTargetRefused(t, d, dir, want, append([]string{"download", "128713", "--out", out}, tc.flags...)...)
		})
	}
}

func TestDownloadRefusesAnOutDirTargetThatIsAnExistingDirectory(t *testing.T) {
	d := parityServer(t)
	outDir := filepath.Join(t.TempDir(), "d")
	target := filepath.Join(outDir, "m.safetensors")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	want := "refusing to download: target " + target + " is an existing directory — move it aside, or choose another path with --out <file> or --out-dir <dir>"
	dirTargetRefused(t, d, target, want, "download", "128713", "--out-dir", outDir)
}

// TestDownloadRefusalSanitizesAServerNamedDirectoryTarget: under --out-dir the
// refused target's LEAF is the server's file name, so the refusal must not let
// it reach the terminal raw (the safeTermSingle in checkTargetNotDir).
func TestDownloadRefusalSanitizesAServerNamedDirectoryTarget(t *testing.T) {
	hostile := "m\u2800\u034f.safetensors"
	d := newDLServer(t, false, []dlFile{{id: 1, name: hostile, typ: "Model", primary: true, body: parityBody, withSHA: true}})
	setupDownloadEnv(t, d, "")
	outDir := filepath.Join(t.TempDir(), "d")
	if err := os.MkdirAll(filepath.Join(outDir, hostile), 0o755); err != nil {
		t.Skipf("NOT A PASS: cannot create that name here: %v", err)
	}
	for _, extra := range [][]string{{"--dry-run"}, nil} {
		_, _, err := run(t, append([]string{"download", "128713", "--out-dir", outDir}, extra...)...)
		if err == nil {
			t.Fatalf("%v: want a refusal", extra)
		}
		if !strings.Contains(err.Error(), "is an existing directory") {
			t.Fatalf("%v: not the #1027 refusal: %v", extra, err)
		}
		if strings.ContainsAny(err.Error(), "\u2800\u034f") {
			t.Errorf("%v: refusal printed the server name raw: %q", extra, err)
		}
	}
	if d.dlHits != 0 {
		t.Errorf("dlHits=%d, want 0", d.dlHits)
	}
}

// Controls: the shapes the real run DOES install must still plan "would
// download", exit 0, and save. These pass before and after the fix (invariant
// guards for the fix's boundary: Lstat, not Stat, and only the target itself).
func TestDownloadDirectoryTargetControls(t *testing.T) {
	t.Run("symlink to a directory is replaced", func(t *testing.T) {
		parityServer(t)
		tmp := t.TempDir()
		realDir := filepath.Join(tmp, "real")
		if err := os.Mkdir(realDir, 0o755); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(tmp, "link")
		if err := os.Symlink(realDir, link); err != nil {
			t.Skipf("NOT A PASS: cannot create a symlink here: %v", err)
		}
		plan, _, err := run(t, "download", "128713", "--out", link, "--dry-run")
		if err != nil || !strings.Contains(plan, "status: would download") {
			t.Fatalf("dry run: err=%v\n%s", err, plan)
		}
		if _, _, err := run(t, "download", "128713", "--out", link); err != nil {
			t.Fatalf("real run: %v", err)
		}
		info, err := os.Lstat(link)
		if err != nil || !info.Mode().IsRegular() {
			t.Fatalf("link should now be the downloaded regular file: info=%v err=%v", info, err)
		}
		if got, _ := os.ReadFile(link); string(got) != parityBody {
			t.Errorf("saved %q, want %q", got, parityBody)
		}
		if ents, _ := os.ReadDir(realDir); len(ents) != 0 {
			t.Errorf("the symlink's directory gained entries: %v", ents)
		}
	})
	t.Run("file path inside an existing directory", func(t *testing.T) {
		parityServer(t)
		dir := filepath.Join(t.TempDir(), "existing")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		out := filepath.Join(dir, "x.safetensors")
		plan, _, err := run(t, "download", "128713", "--out", out, "--dry-run")
		if err != nil || !strings.Contains(plan, "status: would download") {
			t.Fatalf("dry run: err=%v\n%s", err, plan)
		}
		if _, _, err := run(t, "download", "128713", "--out", out); err != nil {
			t.Fatalf("real run: %v", err)
		}
		if got, _ := os.ReadFile(out); string(got) != parityBody {
			t.Errorf("saved %q, want %q", got, parityBody)
		}
	})
}

// TestDirTargetRefusalAdviceNamesOnlyFlagsTheModeAccepts: the refusal's advice
// must not name a flag that conflicts with the current mode (--out conflicts
// with --all and --layout; --out-dir with --layout), or following it is a usage
// error. Whole strings pinned per mode.
func TestDirTargetRefusalAdviceNamesOnlyFlagsTheModeAccepts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "m.safetensors")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	pre := "refusing to download: target " + dir + " is an existing directory — "
	for _, tc := range []struct {
		name string
		o    downloadOpts
		want string
	}{
		{"single file", downloadOpts{}, pre + "move it aside, or choose another path with --out <file> or --out-dir <dir>"},
		{"--all", downloadOpts{all: true}, pre + "move it aside, or choose another directory with --out-dir <dir>"},
		{"--layout", downloadOpts{layout: "comfyui"}, pre + "move it aside"},
		{"--layout --all", downloadOpts{layout: "comfyui", all: true}, pre + "move it aside"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.o
			err := checkTargetNotDir(dir, &o)
			if err == nil || err.Error() != tc.want {
				t.Errorf("got  %v\nwant %s", err, tc.want)
			}
		})
	}
}
