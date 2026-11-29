//go:build !unix

package main

import (
	"os"
	"os/exec"
)

// Windows is unsupported. These stubs keep the build compiling: the hook runs without a process
// group, signals aren't forwarded and peak memory isn't recorded.

func startGroup(*exec.Cmd)             {}
func forwardSignals(*exec.Cmd)         {}
func exitCode(st *os.ProcessState) int { return st.ExitCode() }
func maxRSSKB(*os.ProcessState) int64  { return 0 }
