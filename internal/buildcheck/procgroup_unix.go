//go:build !windows

package buildcheck

import (
	"os/exec"
	"syscall"
)

// setProcessGroup starts c in its own process group and makes cancellation
// kill that group, children included.
func setProcessGroup(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error {
		if c.Process == nil {
			return nil
		}
		return syscall.Kill(-c.Process.Pid, syscall.SIGKILL)
	}
}
