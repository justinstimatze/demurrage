package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeLog(t *testing.T, runs ...hookRun) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hooks.jsonl")
	var b strings.Builder
	for _, r := range runs {
		b.WriteString(jl(t, r) + "\n")
	}
	if err := os.WriteFile(p, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func ts(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339Nano) }

func TestReadLogAggregates(t *testing.T) {
	p := writeLog(t,
		hookRun{TS: ts(time.Hour), Event: "Stop", Cmd: "python3 /a/h.py stop", WallMs: 100, UserMs: 40, SysMs: 10, OutBytes: 5},
		hookRun{TS: ts(time.Hour), Event: "Stop", Cmd: "python3 /a/h.py stop", WallMs: 300, UserMs: 60, SysMs: 0, Exit: 143},
		hookRun{TS: ts(time.Hour), Event: "Stop", Cmd: "python3 /a/h.py stop", WallMs: 200, Exit: 137},
		hookRun{TS: ts(time.Hour), Event: "Stop", Cmd: "python3 /a/h.py stop", WallMs: 50, Exit: 2},
		hookRun{TS: ts(time.Hour), Event: "Stop", Cmd: "python3 /a/h.py stop", WallMs: 10, Exit: 1},
	)
	aggs, _, n := readLog(p, time.Now().Add(-24*time.Hour))
	a := aggs["Stop | h.py stop"]
	if n != 5 || a == nil {
		t.Fatalf("n=%d aggs=%v", n, aggs)
	}
	if len(a.wall) != 5 || a.cpuMs != 110 || a.outB != 5 {
		t.Errorf("agg = %+v", a)
	}
	if a.killed != 2 || a.fail != 2 {
		t.Errorf("killed %d fail %d, want 2 and 2", a.killed, a.fail)
	}
}

func TestReadLogWindowAndBadLines(t *testing.T) {
	p := writeLog(t,
		hookRun{TS: ts(48 * time.Hour), Event: "Stop", Cmd: "old", WallMs: 1},
		hookRun{TS: ts(time.Hour), Event: "Stop", Cmd: "new", WallMs: 1},
		hookRun{TS: "not a time", Event: "Stop", Cmd: "badts", WallMs: 1},
	)
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("garbage line\n\n{\"ts\":\n")
	f.Close()
	aggs, _, n := readLog(p, time.Now().Add(-24*time.Hour))
	if n != 1 || len(aggs) != 1 {
		t.Errorf("n=%d aggs=%v, want only the recent valid line", n, aggs)
	}
	if _, ok := aggs["Stop | new"]; !ok {
		t.Errorf("keys = %v", aggs)
	}
}

func TestReadLogMissingFile(t *testing.T) {
	aggs, byHash, n := readLog(filepath.Join(t.TempDir(), "nope"), time.Time{})
	if len(aggs) != 0 || len(byHash) != 0 || n != 0 {
		t.Errorf("missing file should read as empty: %v %v %d", aggs, byHash, n)
	}
}

func TestReadLogKeysAndHashes(t *testing.T) {
	h := hashText("some injected text")
	p := writeLog(t,
		hookRun{TS: ts(time.Minute), Event: "UserPromptSubmit", Cmd: "python3 /a/ctx.py", CtxHash: fmt.Sprintf("%016x", h), CtxChars: 18, WallMs: 5},
		hookRun{TS: ts(time.Minute), Cmd: "command hook 3", WallMs: 5},
		hookRun{TS: ts(time.Minute), Event: "Stop", Cmd: "/home/u/bin/demurrage run -- 'python3 /a/ctx.py'", WallMs: 5},
		hookRun{TS: ts(time.Minute), Event: "Stop", Cmd: "x", CtxHash: "zz-not-hex", WallMs: 5},
	)
	aggs, byHash, _ := readLog(p, time.Time{})
	if byHash[h] != "UserPromptSubmit | ctx.py" {
		t.Errorf("hash join = %v", byHash)
	}
	if len(byHash) != 1 {
		t.Errorf("a malformed hash was kept: %v", byHash)
	}
	if aggs["UserPromptSubmit | ctx.py"].ctxChrs != 18 {
		t.Errorf("ctx chars = %d", aggs["UserPromptSubmit | ctx.py"].ctxChrs)
	}
	if _, ok := aggs["(no event) | command hook 3"]; !ok {
		t.Errorf("an anonymous command with no event should keep its text: %v", keys2(aggs))
	}
	if _, ok := aggs["Stop | ctx.py"]; !ok {
		t.Errorf("a wrapped command should key like the plain one: %v", keys2(aggs))
	}
}

func keys2(m map[string]*logAgg) []string {
	var k []string
	for x := range m {
		k = append(k, x)
	}
	return k
}

func TestPrintLogSurvivesAHookThatWasOnlySkipped(t *testing.T) {
	p := writeLog(t,
		hookRun{TS: ts(time.Minute), Event: "UserPromptSubmit", Cmd: "gate hook", Skipped: true},
		hookRun{TS: ts(time.Minute), Event: "UserPromptSubmit", Cmd: "gate hook", Skipped: true},
		hookRun{TS: ts(time.Minute), Event: "Stop", Cmd: "python3 /a/ran.py", WallMs: 40},
	)
	aggs, _, n := readLog(p, time.Time{})
	out := capture(t, func() { printLog(aggs, n, 25, p) })
	if !strings.Contains(out, "ran.py") || !strings.Contains(out, "UserPromptSubmit | gate hook (2 skipped)") {
		t.Errorf("a skipped-only hook must be listed apart, not crash the table:\n%s", out)
	}
}

func TestPrintLog(t *testing.T) {
	var runs []hookRun
	for i := 1; i <= 100; i++ {
		runs = append(runs, hookRun{TS: ts(time.Minute), Event: "Stop", Cmd: "python3 /a/slow.py", WallMs: int64(i * 10), UserMs: 1000})
	}
	runs = append(runs, hookRun{TS: ts(time.Minute), Event: "Stop", Cmd: "python3 /a/fast.py", WallMs: 1})
	p := writeLog(t, runs...)
	aggs, _, n := readLog(p, time.Time{})
	out := capture(t, func() { printLog(aggs, n, 10, p) })
	var slow string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasSuffix(l, "slow.py") {
			slow = l
		}
	}
	// 100 runs of 10..1000 ms: total 50.5 s, mean 505, p95 = sorted[95] = 960, max 1000, cpu 100 s.
	for _, want := range []string{"50s", "100", "505", "960", "1000"} {
		if !strings.Contains(slow, want) {
			t.Errorf("slow row %q missing %q\n%s", slow, want, out)
		}
	}
	if strings.Index(out, "slow.py") > strings.Index(out, "fast.py") {
		t.Errorf("rows must be ordered by total time:\n%s", out)
	}

	out = capture(t, func() { printLog(aggs, n, 1, p) })
	if strings.Contains(out, "fast.py") {
		t.Errorf("-top 1 printed two rows:\n%s", out)
	}
	out = capture(t, func() { printLog(map[string]*logAgg{}, 0, 5, p) })
	if !strings.Contains(out, "demurrage install --apply") {
		t.Errorf("empty log gives no next step:\n%s", out)
	}
}

func TestHooksJSONReportsModeStatsAndFindings(t *testing.T) {
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	now := time.Now().UTC()
	var lines []hookRun
	for i := 0; i < 5; i++ {
		lines = append(lines, hookRun{TS: now.Add(-time.Minute + time.Duration(i)*10*time.Second).Format(time.RFC3339Nano), Event: "Stop", Mode: "sync", Cmd: "python3 /a/slow.py", WallMs: 20000, UserMs: 100})
	}
	lines = append(lines, hookRun{TS: now.Add(-time.Minute).Format(time.RFC3339Nano), Event: "Stop", Mode: "async", Cmd: "python3 /a/bg.py", WallMs: 90000, Exit: 143})
	for i := 0; i < 12; i++ {
		lines = append(lines, hookRun{TS: now.Add(-time.Minute).Format(time.RFC3339Nano), Event: "UserPromptSubmit", Cmd: "python3 /a/ctx.py", WallMs: 10, CtxChars: 3000})
	}
	lines = append(lines, hookRun{TS: now.Add(-72 * time.Hour).Format(time.RFC3339Nano), Event: "Stop", Cmd: "python3 /a/old.py", WallMs: 5})
	writeRuns(t, log, lines...)
	cmd := exec.Command(builtBin, "hooks", "-log", log)
	// A temporary HOME: the unwrapped-hooks scan reads ~/.claude, and tests never touch the real one.
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir())
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	var got hooksOut
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("not json: %v\n%s", err, out)
	}
	by := map[string]hookReport{}
	for _, h := range got.Hooks {
		by[h.Hook] = h
	}
	if got.Runs != 18 || len(by) != 3 {
		t.Fatalf("runs %d hooks %d (the 3-day-old run should be outside the window)", got.Runs, len(by))
	}
	rules := func(h hookReport) string {
		var r []string
		for _, f := range h.Findings {
			r = append(r, f.Rule)
		}
		return strings.Join(r, ",")
	}
	slow := by["Stop | slow.py"]
	if slow.Mode != "sync" || slow.WallMs.Total != 100000 || slow.WallMs.Mean != 20000 || rules(slow) != "slow-foreground" {
		t.Errorf("slow: %+v", slow)
	}
	if bg := by["Stop | bg.py"]; bg.Mode != "async" || rules(bg) != "killed" {
		t.Errorf("an async hook is never slow-foreground, and a kill is a finding: %+v", bg)
	}
	if c := by["UserPromptSubmit | ctx.py"]; c.Mode != "unknown" || rules(c) != "context-heavy" || c.Event != "UserPromptSubmit" {
		t.Errorf("ctx: %+v", c)
	}
	if got.Hooks[0].Hook != "Stop | slow.py" || got.Findings != 3 || len(got.Notes) != 1 {
		t.Errorf("order, findings or notes: %+v", got)
	}
}

func TestMCPServerReturnsTheHookReport(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // the report lists unwrapped hooks from ~/.claude, never the real one
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	now := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	writeRuns(t, log, hookRun{TS: now, Event: "Stop", Mode: "sync", Cmd: "python3 /a/slow.py", WallMs: 70000})
	ct, st := mcp.NewInMemoryTransports()
	ctx := context.Background()
	go newMCPServer(log).Run(ctx, st)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	tools, err := cs.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 1 || tools.Tools[0].Name != "hook_report" || !tools.Tools[0].Annotations.ReadOnlyHint {
		t.Fatalf("tools %+v err %v", tools, err)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "hook_report", Arguments: map[string]any{"days": 1}})
	if err != nil || res.IsError {
		t.Fatalf("%v %+v", err, res)
	}
	raw, _ := json.Marshal(res.StructuredContent)
	var got hooksOut
	if err := json.Unmarshal(raw, &got); err != nil || len(got.Hooks) != 1 || got.Hooks[0].Hook != "Stop | slow.py" || got.Hooks[0].Findings[0].Rule != "slow-foreground" {
		t.Errorf("report %s err %v", raw, err)
	}
}

func TestHooksReportCriticalPathAndRecent(t *testing.T) {
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	t0 := time.Now().UTC().Add(-10 * time.Minute)
	at := func(d time.Duration) string { return t0.Add(d).Format(time.RFC3339Nano) }
	writeRuns(t, log,
		// One Stop instance: three hooks start within 50 ms; the 5 s one is the wait, 1 s longer than the 4 s one.
		hookRun{TS: at(0), Session: "s", Event: "Stop", Mode: "sync", Cmd: "a.sh", WallMs: 100},
		hookRun{TS: at(20 * time.Millisecond), Session: "s", Event: "Stop", Mode: "sync", Cmd: "b.sh", WallMs: 5000},
		hookRun{TS: at(50 * time.Millisecond), Session: "s", Event: "Stop", Mode: "sync", Cmd: "c.sh", WallMs: 4000},
		// An async hook in the same instance never counts, however slow.
		hookRun{TS: at(30 * time.Millisecond), Session: "s", Event: "Stop", Mode: "async", Cmd: "bg.sh", WallMs: 90000},
		// An older run of a hook that is async now, from before the wrapper recorded the flag.
		hookRun{TS: at(40 * time.Millisecond), Session: "s", Event: "Stop", Cmd: "bg.sh", WallMs: 60000},
		// A second instance 10 s later, with b.sh alone.
		hookRun{TS: at(10 * time.Second), Session: "s", Event: "Stop", Mode: "sync", Cmd: "b.sh", WallMs: 3000},
		// Another session's run at the same moment is its own instance.
		hookRun{TS: at(20 * time.Millisecond), Session: "other", Event: "Stop", Mode: "sync", Cmd: "a.sh", WallMs: 700},
		// An old slow hook that is fast now: its last-hour mean is small.
		hookRun{TS: at(-2 * time.Hour), Session: "s", Event: "UserPromptSubmit", Mode: "sync", Cmd: "old.sh", WallMs: 30000},
		hookRun{TS: at(-2*time.Hour + time.Minute), Session: "s", Event: "UserPromptSubmit", Mode: "sync", Cmd: "old.sh", WallMs: 40000},
		hookRun{TS: at(-2*time.Hour + 2*time.Minute), Session: "s", Event: "UserPromptSubmit", Mode: "sync", Cmd: "old.sh", WallMs: 50000},
		hookRun{TS: at(time.Minute), Session: "s", Event: "UserPromptSubmit", Mode: "sync", Cmd: "old.sh", WallMs: 100},
		hookRun{TS: at(2 * time.Minute), Session: "s", Event: "UserPromptSubmit", Mode: "sync", Cmd: "old.sh", WallMs: 100},
		hookRun{TS: at(3 * time.Minute), Session: "s", Event: "UserPromptSubmit", Mode: "sync", Cmd: "old.sh", WallMs: 100},
	)
	got := buildHooksReport(log, 1, 25)
	by := map[string]hookReport{}
	for _, h := range got.Hooks {
		by[h.Hook] = h
	}
	b := by["Stop | b.sh"]
	if b.HeldUpMs != 1000+3000 || b.Slowest != 2 {
		t.Errorf("b.sh held up %d ms, slowest %d times", b.HeldUpMs, b.Slowest)
	}
	if by["Stop | c.sh"].HeldUpMs != 0 || by["Stop | a.sh"].HeldUpMs != 700 || by["Stop | bg.sh"].HeldUpMs != 0 {
		t.Errorf("only the slowest foreground hook holds anything up: a %d c %d bg %d", by["Stop | a.sh"].HeldUpMs, by["Stop | c.sh"].HeldUpMs, by["Stop | bg.sh"].HeldUpMs)
	}
	var stop eventReport
	for _, e := range got.Events {
		if e.Event == "Stop" {
			stop = e
		}
	}
	if stop.Instances != 3 || stop.WaitMs.Total != 5000+3000+700 || stop.WaitMs.Max != 5000 {
		t.Errorf("Stop event: %+v", stop)
	}
	old := by["UserPromptSubmit | old.sh"]
	if old.Recent == nil || old.Recent.Runs != 3 || old.Recent.MeanMs != 100 {
		t.Errorf("recent: %+v", old.Recent)
	}
	for _, f := range old.Findings {
		if f.Rule == "slow-foreground" {
			t.Errorf("a hook that is fast this hour shouldn't be reported slow: %+v", old)
		}
	}
	if got.Method == "" {
		t.Error("the report should say how it grouped events")
	}
}
