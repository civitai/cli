package main

import (
	"os"
	"testing"

	"github.com/civitai/cli/internal/config/configtest"
)

// TestMain runs this package's tests with HOME, APPDATA and the XDG roots
// pointed at a temp tree, so no test can read or write the developer's real
// civitai config on any OS (issue #931). internal/config's
// TestEveryConfigReachingPackageIsolatesHome requires it.
//
// CIVITAI_NO_REGISTRY=1 is set in THIS process's environment: it keeps
// in-process commands, and child binaries that INHERIT that environment, off
// the live registry.civitai.com. A test that builds cmd.Env from scratch does
// not inherit it and must set it itself.
func TestMain(m *testing.M) {
	_ = os.Setenv("CIVITAI_NO_REGISTRY", "1")
	os.Exit(configtest.Run(m))
}
