package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/civitai/cli/internal/config/configtest"
	"github.com/spf13/cobra"
)

// TestMain forces the interactive-stdin seam OFF by default so NO test can
// accidentally launch the huh scaffold form (which would block on terminal
// input when `go test` inherits a real TTY). Interactive-path tests opt back in
// explicitly by overriding stdinIsTTY + scaffoldPromptFn.
//
// 🔴 IT ALSO POINTS THE RELEASE ENDPOINT AT A DEAD LOOPBACK ADDRESS, for the same
// reason and with the same escape hatch. `civitai agent-setup --check` now resolves
// the newest published release to grade its `cli-version` row, and dozens of
// `--check` tests in this package drive the real command — so on the shipped
// default every one of them would make an unauthenticated call to api.github.com:
// a rate limit waiting to be hit and a source of flakes nobody could attribute.
//
// A refused connection is the FAIL-SOFT arm, which the row is REQUIRED to report as
// "could not check / ok: true", so the default here exercises that arm across the
// whole package rather than skipping the feature. Tests that need the stale,
// current or ahead arms call `pointAtServer` — the helper that already existed for
// `version` and `upgrade` — and TestAgentSetupCheckReadsTheRealReleaseEndpoint
// proves the production path really is wired to this var, so overriding it here
// cannot hide an unwired feature.
//
// Port 1 on loopback: privileged, nothing listens, and the refusal is immediate —
// no timeout is spent.
func TestMain(m *testing.M) {
	// The real-git credential tests (git_credential_git_test.go) install THIS
	// test binary as the `!` credential helper, so git runs it as the CLI. Under
	// that variable it is the CLI: run the command git asked for, never the suite.
	if os.Getenv(testBinaryIsCLIEnv) == "1" {
		os.Exit(runAsCLI(os.Args[1:]))
	}
	stdinIsTTY = func() bool { return false }
	latestReleaseURL = "http://127.0.0.1:1/no-release-endpoint-in-tests"
	// No test reaches the live registry: a command on the production base
	// would otherwise subscribe to registry.civitai.com (servicesFor). A test
	// that exercises discovery sets CIVITAI_NO_REGISTRY="" itself and points
	// the resolver at a local server.
	_ = os.Setenv("CIVITAI_NO_REGISTRY", "1")
	// HOME, APPDATA and the XDG roots point at a temp tree for the whole run:
	// most tests here set XDG_CONFIG_HOME only, which os.UserConfigDir ignores on
	// macOS and Windows (issue #931).
	os.Exit(configtest.Run(m))
}

// TestScaffoldNonInteractiveNoPrompt: with no name and a non-TTY stdin (the
// default), the huh form is NEVER invoked and the command errors asking for a
// name — the scripted/CI path is never blocked on a prompt.
func TestScaffoldNonInteractiveNoPrompt(t *testing.T) {
	orig := scaffoldPromptFn
	t.Cleanup(func() { scaffoldPromptFn = orig })
	scaffoldPromptFn = func(_ *cobra.Command, _ string, _ bool) (scaffoldInputs, error) {
		t.Fatal("huh prompt must NOT run on a non-TTY stdin")
		return scaffoldInputs{}, nil
	}

	tmp := t.TempDir()
	chdir(t, tmp)
	if _, _, err := run(t, "app", "init"); err == nil {
		t.Fatal("expected an error when no name is given on a non-TTY")
	}
}

// TestScaffoldYesSkipsPromptEvenOnTTY: --yes forces non-interactive even when
// stdin IS a TTY — the prompt must not run, and a missing name errors.
func TestScaffoldYesSkipsPromptEvenOnTTY(t *testing.T) {
	origTTY := stdinIsTTY
	origPrompt := scaffoldPromptFn
	t.Cleanup(func() { stdinIsTTY = origTTY; scaffoldPromptFn = origPrompt })

	stdinIsTTY = func() bool { return true }
	scaffoldPromptFn = func(_ *cobra.Command, _ string, _ bool) (scaffoldInputs, error) {
		t.Fatal("huh prompt must NOT run when --yes is set")
		return scaffoldInputs{}, nil
	}

	tmp := t.TempDir()
	chdir(t, tmp)
	if _, _, err := run(t, "app", "init", "--yes"); err == nil {
		t.Fatal("expected a missing-name error with --yes and no name")
	}
}

// TestScaffoldInteractiveUsesPromptValues: on an interactive TTY with no name,
// the (stubbed) prompt supplies the name + template and the scaffold is built
// from them.
func TestScaffoldInteractiveUsesPromptValues(t *testing.T) {
	origTTY := stdinIsTTY
	origPrompt := scaffoldPromptFn
	t.Cleanup(func() { stdinIsTTY = origTTY; scaffoldPromptFn = origPrompt })

	stdinIsTTY = func() bool { return true }
	scaffoldPromptFn = func(_ *cobra.Command, _ string, _ bool) (scaffoldInputs, error) {
		return scaffoldInputs{name: "prompted-block", template: "static"}, nil
	}

	tmp := t.TempDir()
	chdir(t, tmp)
	stdout, _, err := run(t, "app", "init")
	if err != nil {
		t.Fatalf("interactive init: %v\n%s", err, stdout)
	}
	if !strings.Contains(stdout, "prompted-block") || !strings.Contains(stdout, "(static)") {
		t.Errorf("scaffold should use the prompted name + template:\n%s", stdout)
	}
	if _, statErr := os.Stat(filepath.Join(tmp, "prompted-block", "block.manifest.json")); statErr != nil {
		t.Errorf("scaffold dir not created from prompted name: %v", statErr)
	}
}

// TestScaffoldNameArgSkipsPrompt: a supplied positional name skips the prompt
// even on a TTY.
func TestScaffoldNameArgSkipsPrompt(t *testing.T) {
	origTTY := stdinIsTTY
	origPrompt := scaffoldPromptFn
	t.Cleanup(func() { stdinIsTTY = origTTY; scaffoldPromptFn = origPrompt })

	stdinIsTTY = func() bool { return true }
	scaffoldPromptFn = func(_ *cobra.Command, _ string, _ bool) (scaffoldInputs, error) {
		t.Fatal("huh prompt must NOT run when a name is supplied")
		return scaffoldInputs{}, nil
	}

	tmp := t.TempDir()
	chdir(t, tmp)
	if _, _, err := run(t, "app", "init", "named-block"); err != nil {
		t.Fatalf("named init should not prompt: %v", err)
	}
}
