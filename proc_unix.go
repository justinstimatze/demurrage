//go:build unix

package main

import (
	"os"
	"os/exec"
	"os/signal"
	"syscall"
)

// startGroup puts the hook in its own process group, so a signal to the wrapper reaches the
// hook's children too.
func startGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

// forwardSignals relays SIGTERM, SIGINT and SIGHUP to the hook's whole process group.
func forwardSignals(cmd *exec.Cmd) {
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	go func() {
		for s := range sigs {
			if sig, ok := s.(syscall.Signal); ok {
				syscall.Kill(-cmd.Process.Pid, sig)
			}
		}
	}()
}

// exitCode reports a signal death as 128+signal, the way a shell does.
func exitCode(st *os.ProcessState) int {
	if ws, ok := st.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return st.ExitCode()
}

// maxRSSKB is the hook's peak resident set in KB.
func maxRSSKB(st *os.ProcessState) int64 {
	if ru, ok := st.SysUsage().(*syscall.Rusage); ok {
		return int64(ru.Maxrss) / maxrssPerKB
	}
	return 0
}
