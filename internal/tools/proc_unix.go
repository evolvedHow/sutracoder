//go:build !windows

package tools

import (
	"os/exec"
	"syscall"
)

// setProcessGroup runs the command in its own process group so cancellation
// kills the whole tree (pipelines, backgrounded children), not just the shell.
func setProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		// Negative pid signals the whole group.
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}
