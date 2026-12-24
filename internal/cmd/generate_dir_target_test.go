package cmd

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Regression coverage for civitai/cli#1030, the `generate` twin of #1027: an
// output target that is an existing REAL directory. downloadBlobTo refused an
// existing FILE there but not a directory, so the blob was fetched in full and
// the final rename of its .part then failed (exit 1). It is now refused with the
// same exit code BEFORE ANY output is fetched — downloadOutputs checks every
// target first, as it already did for existing files and duplicate names — so
// a directory at output 2 no longer lets output 1 be fetched and saved first.
// A SYMLINK to a directory is still written — the rename replaces it.

func genDirRefusal(target string) string {
	return "refusing to download to " + target + ": it is an existing directory, which --force does not replace — move it aside, or write somewhere else with --out-dir <dir> or --out-name <template>"
}

// runGenerateTwoOutputs drives the real command path (runGenerate, fake
// submit/poll seams, a loopback blob server — no generation API, no spend) for
// a succeeded workflow with two outputs written into dir.
func runGenerateTwoOutputs(t *testing.T, dir string, force bool) (seen []string, stderr string, err error) {
	t.Helper()
	withStdinTTY(t, false)
	srv := blobServer(t, &seen)
	raw, merr := json.Marshal(succeededWorkflow(srv.URL, 2))
	if merr != nil {
		t.Fatal(merr)
	}
	clock := newFakeClock()
	calls := 0
	var s genSeams
	s.poll = clock.cfg()
	s.getWorkflow = scriptedWorkflows(&calls, string(raw))
	s.downloadBlob = presignedFetcher(t, srv.URL, "tok")

	o := waitOpts(dir)
	o.quantity, o.quantitySet = 2, true
	o.force = force

	c, _, errb := genCmd("")
	err = runGenerate(c, s.deps(t), o)
	return seen, errb.String(), err
}

func TestGenerateRefusesAnOutputTargetThatIsAnExistingDirectory(t *testing.T) {
	for _, tc := range []struct {
		name      string
		dirOutput int // which output's target is pre-created as a directory
		force     bool
		wantSeen  int // blob requests: none — every target is checked before any fetch
		wantSaved []string
	}{
		{"second output, no --force", 2, false, 0, nil},
		{"second output, --force", 2, true, 0, nil},
		{"first output, no --force", 1, false, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			blocked := filepath.Join(dir, "wf_123-"+string(rune('0'+tc.dirOutput))+".jpeg")
			if err := os.Mkdir(blocked, 0o755); err != nil {
				t.Fatal(err)
			}

			seen, stderr, err := runGenerateTwoOutputs(t, dir, tc.force)
			if err == nil {
				t.Fatal("generate exited 0 with a directory at an output target")
			}
			if want := genDirRefusal(blocked); err.Error() != want {
				t.Errorf("error = %q\nwant    %q", err, want)
			}
			assertGenericExit(t, err)

			// THE #1030 PROPERTY: the doomed output is never fetched.
			if len(seen) != tc.wantSeen {
				t.Errorf("the blob host saw %d request(s), want %d — the directory target must be refused before its fetch", len(seen), tc.wantSeen)
			}

			// Nothing is saved: the refusal comes before the first byte moves.
			for _, name := range tc.wantSaved {
				if b, err := os.ReadFile(filepath.Join(dir, name)); err != nil || !strings.HasPrefix(string(b), "image-bytes") {
					t.Errorf("%s should have been saved before the refusal: %q, %v", name, b, err)
				}
			}
			entries, _ := os.ReadDir(dir)
			if len(entries) != len(tc.wantSaved)+1 {
				t.Errorf("dir holds %v, want the saved outputs %v plus the directory", entries, tc.wantSaved)
			}
			if len(tc.wantSaved) > 0 && !strings.Contains(stderr, "1 of 2 output(s) were saved before this failed") {
				t.Errorf("stderr should report the partial save:\n%s", stderr)
			}

			// The directory is untouched and no .part was left beside it.
			info, lerr := os.Lstat(blocked)
			if lerr != nil || !info.IsDir() {
				t.Fatalf("the directory target was changed: info=%v err=%v", info, lerr)
			}
			if ents, _ := os.ReadDir(blocked); len(ents) != 0 {
				t.Errorf("the directory target gained entries: %v", ents)
			}
			if _, err := os.Lstat(blocked + ".part"); err == nil {
				t.Error("a .part file was left beside the directory")
			}
		})
	}
}

// Control, an invariant guard for the boundary (green before and after the
// fix): a SYMLINK to a directory at the target is not refused — the rename
// replaces the link, as `download` does (#1027). Red under an os.Stat mutation.
func TestGenerateOutputTargetSymlinkToDirectoryIsReplaced(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(t.TempDir(), "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "wf_123-2.jpeg")
	if err := os.Symlink(realDir, link); err != nil {
		t.Skipf("NOT A PASS: cannot create a symlink here: %v", err)
	}

	seen, _, err := runGenerateTwoOutputs(t, dir, false)
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if len(seen) != 2 {
		t.Errorf("the blob host saw %d request(s), want 2", len(seen))
	}
	info, err := os.Lstat(link)
	if err != nil || !info.Mode().IsRegular() {
		t.Fatalf("the link should now be the downloaded regular file: info=%v err=%v", info, err)
	}
	if b, _ := os.ReadFile(link); !strings.HasPrefix(string(b), "image-bytes") {
		t.Errorf("saved %q", b)
	}
	if ents, _ := os.ReadDir(realDir); len(ents) != 0 {
		t.Errorf("the symlink's directory gained entries: %v", ents)
	}
}

// downloadBlobTo is also reachable on its own (TestDownloadBlobTo_* drive it
// directly): the refusal must hold there too, before the fetcher is called.
func TestDownloadBlobToRefusesADirectoryBeforeFetching(t *testing.T) {
	target := filepath.Join(t.TempDir(), "wf_123-1.jpeg")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, force := range []bool{false, true} {
		fetched := 0
		fetch := func(context.Context, string) (*http.Response, error) {
			fetched++
			return nil, io.ErrUnexpectedEOF
		}
		err := downloadBlobTo(context.Background(), fetch, io.Discard, io.Discard, "https://example.invalid/o/a.jpeg", target, force)
		if err == nil || err.Error() != genDirRefusal(target) {
			t.Errorf("force=%v: got %v\nwant %s", force, err, genDirRefusal(target))
		}
		if fetched != 0 {
			t.Errorf("force=%v: the fetcher was called %d time(s) before the refusal", force, fetched)
		}
	}
}
