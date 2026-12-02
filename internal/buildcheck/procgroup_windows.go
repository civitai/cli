//go:build windows

package buildcheck

import "os/exec"

// setProcessGroup is a no-op on Windows: CommandContext's default kill of the
// direct child applies.
func setProcessGroup(*exec.Cmd) {}
