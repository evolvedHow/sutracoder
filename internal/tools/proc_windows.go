//go:build windows

package tools

import "os/exec"

// setProcessGroup is a no-op on Windows; exec.CommandContext kills the
// direct child and WaitDelay bounds lingering grandchildren.
func setProcessGroup(cmd *exec.Cmd) {}
