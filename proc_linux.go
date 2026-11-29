//go:build linux

package main

import (
	"os/exec"
	"syscall"
)

// startGroup puts the hook in its own process group, so a signal to the wrapper reaches the hook's
// children too. If the wrapper itself is killed with SIGKILL, which it can't relay, the kernel sends
// the hook's shell SIGKILL as well.
func startGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
}
