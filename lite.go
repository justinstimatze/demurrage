//go:build lite

package main

// The lite build leaves out the OpenTelemetry and MCP libraries, whose package setup costs a few
// milliseconds of CPU on every wrapped hook. It hands the two commands that need them to a full build
// named demurrage-full beside it. `make install-lite` installs the pair.

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func exportCmd([]string) int { return execFull() }
func mcpCmd([]string) int    { return execFull() }

// execFull replaces this process with demurrage-full, passing the same arguments.
func execFull() int {
	exe, err := os.Executable()
	if err == nil {
		full := filepath.Join(filepath.Dir(exe), "demurrage-full")
		err = syscall.Exec(full, append([]string{full}, os.Args[1:]...), os.Environ())
	}
	fmt.Fprintf(os.Stderr, "demurrage: this is the lite build, and %s needs demurrage-full beside it: %v\n", os.Args[1], err)
	return 1
}
