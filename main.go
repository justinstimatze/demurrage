// demurrage reports what each Claude Code hook costs: the context tokens its output adds and carries
// until compaction, read from transcripts, and the wall time, CPU and exit codes of each run, read from
// the hook log that `demurrage run` writes. This file holds the command dispatch; transcript.go reads
// transcripts and report.go prints the text report.
package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
)

const usageText = `demurrage: what each Claude Code hook costs.

usage:
  demurrage [-days N] [-top N] [-log FILE] [-labels]       report from transcripts and the hook log
  demurrage hooks [-days N] [-top N] [-log FILE]           the hook log as JSON, for an agent
  demurrage install [-apply] [-user-only] [-settings FILE] wrap command hooks; a dry run without -apply
  demurrage uninstall [-apply] [-user-only] [-settings FILE]
  demurrage run [--sync|--async] -- '<command>'            run one hook and log it; install writes this
  demurrage select list|on|off|check [flags]               switch wrapped hooks off and on
  demurrage export [-follow D] [-since D] [-log FILE]      send the hook log over OTLP
  demurrage dashboard up|down                              a local Grafana with the dashboard (Docker)
  demurrage mcp                                            serve the hook_report tool over stdio
  demurrage help | version

Flags take one dash or two. Run a subcommand with -h for its flags.
Exit codes: 0 ok, 1 failed, 2 bad usage. run returns the hook's own exit code.
select check exits 1 when it finds a problem.
`

// newFlags is a subcommand's flag set, with a usage line in place of flag's "Usage of".
func newFlags(name, synopsis string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: demurrage %s %s\n", name, synopsis)
		fs.PrintDefaults()
	}
	return fs
}

// flagExit is the exit code for a flag parse error: 0 for -h, which already printed the usage, else 2.
func flagExit(err error) int {
	if err == flag.ErrHelp {
		return 0
	}
	return 2
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "run":
			os.Exit(runHook(os.Args[2:]))
		case "select":
			os.Exit(selectCmd(os.Args[2:]))
		case "mcp":
			os.Exit(mcpCmd(os.Args[2:]))
		case "hooks":
			os.Exit(hooksCmd(os.Args[2:]))
		case "dashboard":
			os.Exit(dashboardCmd(os.Args[2:]))
		case "export":
			os.Exit(exportCmd(os.Args[2:]))
		case "install":
			os.Exit(installCmd(os.Args[2:], false))
		case "uninstall":
			os.Exit(installCmd(os.Args[2:], true))
		case "help", "-h", "-help", "--help":
			fmt.Print(usageText)
			return
		case "version":
			fmt.Println("demurrage", buildVersion())
			return
		default:
			if !strings.HasPrefix(os.Args[1], "-") {
				fmt.Fprintf(os.Stderr, "demurrage: unknown command %q\n\n%s", os.Args[1], usageText)
				os.Exit(2)
			}
		}
	}
	os.Exit(reportCmd())
}
