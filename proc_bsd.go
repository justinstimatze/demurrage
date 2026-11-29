//go:build unix && !linux

package main

import (
	"os/exec"
	"syscall"
)

// startGroup puts the hook in its own process group, so a signal to the wrapper reaches the hook's
// children too. macOS has no parent-death signal, so a hook outlives a wrapper killed with SIGKILL.
func startGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}
