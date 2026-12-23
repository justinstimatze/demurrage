//go:build !lite

package main

import (
	"context"
	"fmt"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type reportInput struct {
	Days float64 `json:"days,omitempty" jsonschema:"days of the hook log to read; default 1"`
	Top  int     `json:"top,omitempty" jsonschema:"how many hooks to return, by time held up and then total wall time; default 25"`
}

// newMCPServer exposes the hook report to an agent as one read-only tool.
func newMCPServer(logFile string) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{Name: "demurrage", Version: buildVersion()}, nil)
	mcp.AddTool(srv, &mcp.Tool{
		Name: "hook_report",
		Description: "What each Claude Code hook costs, from demurrage's hook log: runs, wall time (total, mean, p95, max), CPU, " +
			"context characters, failures and kills per hook, plus findings (slow-foreground, killed, failing, context-heavy). " +
			"Hooks whose mode is unknown need `demurrage install --apply` run again before async can be told from foreground.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true},
	}, func(_ context.Context, _ *mcp.CallToolRequest, in reportInput) (*mcp.CallToolResult, hooksOut, error) {
		days, top := in.Days, in.Top
		if days <= 0 {
			days = 1
		}
		if top <= 0 {
			top = 25
		}
		out := buildHooksReport(logFile, days, top)
		home, _ := os.UserHomeDir()
		out.Unwrapped = unwrappedHooks(home)
		return nil, out, nil
	})
	return srv
}

// mcpCmd serves the tool over stdio until the client disconnects.
func mcpCmd(args []string) int {
	const usage = "usage: demurrage mcp\n\nServes the hook_report tool over MCP on stdin and stdout, for Claude Code to start:\n  claude mcp add demurrage -- demurrage mcp"
	if len(args) == 1 && isHelp(args[0]) {
		fmt.Println(usage)
		return 0
	}
	if len(args) > 0 {
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
	if err := newMCPServer(logPath()).Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, "demurrage mcp:", err)
		return 1
	}
	return 0
}
