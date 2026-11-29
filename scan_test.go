package main

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const text40 = "0123456789012345678901234567890123456789" // 40 chars = 10 tokens

func hookSuccess(t *testing.T, event, cmd, stdout string, dur *int64) string {
	a := map[string]any{"type": "hook_success", "hookEvent": event, "command": cmd, "stdout": stdout}
	if dur != nil {
		a["durationMs"] = *dur
	}
	return jl(t, map[string]any{"type": "attachment", "attachment": a})
}

func additionalContext(t *testing.T, parts ...string) string {
	return jl(t, map[string]any{"type": "attachment", "attachment": map[string]any{"type": "hook_additional_context", "content": parts}})
}

func reply(t *testing.T, id string, in, create, read, h1 int64) string {
	u := map[string]any{"input_tokens": in, "cache_creation_input_tokens": create, "cache_read_input_tokens": read, "output_tokens": 7}
	if h1 > 0 {
		u["cache_creation"] = map[string]any{"ephemeral_1h_input_tokens": h1}
	}
	return jl(t, map[string]any{"type": "assistant", "message": map[string]any{"id": id, "usage": u}})
}

func scanLines(t *testing.T, logByHash map[uint64]string, lines ...string) *stats {
	t.Helper()
	s := newStats()
	s.scan(strings.NewReader(strings.Join(lines, "\n")+"\n"), logByHash, time.Time{})
	return s
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestScanChargesFirstWriteThenReadsThenRewrite(t *testing.T) {
	s := scanLines(t, nil,
		hookSuccess(t, "UserPromptSubmit", "python3 /a/foo.py", text40, nil),
		reply(t, "m1", 0, 1000, 0, 1000),   // first reply pays the 1h write: 10 * 2.0
		reply(t, "m2", 0, 10, 5000, 0),     // read: 10 * 0.1
		reply(t, "m3", 0, 3000, 100, 3000), // wrote more than it read: pays the write again
	)
	h := s.hooks["UserPromptSubmit | foo.py"]
	if h == nil {
		t.Fatalf("hook not keyed by its command: %v", keys(s))
	}
	if !near(h.cost, 20+1+20) {
		t.Errorf("cost = %v, want 41", h.cost)
	}
	if h.rewrites != 1 {
		t.Errorf("rewrites = %d, want 1", h.rewrites)
	}
	if h.fires != 1 || h.injected != 10 || h.carried != 30 {
		t.Errorf("fires %d injected %d carried %d", h.fires, h.injected, h.carried)
	}
	if want := 2000.0 + (10*2.0 + 5000*readX) + (3000*2.0 + 100*readX); !near(s.allInput, want) {
		t.Errorf("allInput = %v, want %v", s.allInput, want)
	}
	if s.injections != 1 || s.resolved != 1 {
		t.Errorf("injections %d resolved %d", s.injections, s.resolved)
	}
}

func TestScanCountsEachReplyOnce(t *testing.T) {
	// A reply is written as one line per content block, all with one message.id.
	s := scanLines(t, nil,
		hookSuccess(t, "UserPromptSubmit", "python3 /a/foo.py", text40, nil),
		reply(t, "same", 0, 1000, 0, 1000),
		reply(t, "same", 0, 1000, 0, 1000),
		reply(t, "same", 0, 1000, 0, 1000),
	)
	if !near(s.allInput, 2000) {
		t.Errorf("allInput = %v, want 2000 (duplicates counted)", s.allInput)
	}
	if h := s.hooks["UserPromptSubmit | foo.py"]; h == nil || !near(h.cost, 20) || h.carried != 10 {
		t.Errorf("hook = %+v", h)
	}
}

func TestScanRepliesWithoutIDAreAllCounted(t *testing.T) {
	s := scanLines(t, nil, reply(t, "", 100, 0, 0, 0), reply(t, "", 100, 0, 0, 0))
	if !near(s.allInput, 200) {
		t.Errorf("allInput = %v, want 200", s.allInput)
	}
}

func TestScanCompactionStopsCarrying(t *testing.T) {
	s := scanLines(t, nil,
		hookSuccess(t, "UserPromptSubmit", "python3 /a/foo.py", text40, nil),
		reply(t, "m1", 0, 1000, 0, 1000),
		jl(t, map[string]any{"type": "system", "subtype": "compact_boundary"}),
		reply(t, "m2", 0, 10, 5000, 0),
		reply(t, "m3", 0, 10, 5000, 0),
	)
	h := s.hooks["UserPromptSubmit | foo.py"]
	if !near(h.cost, 20) || h.carried != 10 {
		t.Errorf("cost %v carried %d: compaction should end the carry after one reply", h.cost, h.carried)
	}
}

func TestScanTwoInjectionsEachCharged(t *testing.T) {
	s := scanLines(t, nil,
		hookSuccess(t, "UserPromptSubmit", "python3 /a/one.py", text40, nil),
		reply(t, "m1", 0, 100, 0, 100),
		hookSuccess(t, "UserPromptSubmit", "python3 /a/two.py", text40+text40, nil),
		reply(t, "m2", 0, 100, 5000, 100),
	)
	one, two := s.hooks["UserPromptSubmit | one.py"], s.hooks["UserPromptSubmit | two.py"]
	if one == nil || two == nil {
		t.Fatalf("keys: %v", keys(s))
	}
	if !near(one.cost, 10*2.0+10*readX) { // wrote at m1, read at m2
		t.Errorf("one.cost = %v", one.cost)
	}
	if !near(two.cost, 20*2.0) { // first reply after it injected pays the write
		t.Errorf("two.cost = %v", two.cost)
	}
}

func TestScanBlendedWritePrice(t *testing.T) {
	line := jl(t, map[string]any{"type": "assistant", "message": map[string]any{"id": "m", "usage": map[string]any{
		"cache_creation_input_tokens": 100,
		"cache_creation":              map[string]any{"ephemeral_5m_input_tokens": 100},
	}}})
	s := scanLines(t, nil, hookSuccess(t, "SessionStart", "python3 /a/foo.py", text40, nil), line)
	if h := s.hooks["SessionStart | foo.py"]; !near(h.cost, 10*write5mX) {
		t.Errorf("cost = %v, want %v", h.cost, 10*write5mX)
	}
}

func TestScanResolvesJSONStdoutByTextHash(t *testing.T) {
	ctx := "context that came back as additionalContext, long enough to count"
	stdout := jl(t, map[string]any{"hookSpecificOutput": map[string]any{"additionalContext": ctx}})
	s := scanLines(t, nil,
		hookSuccess(t, "UserPromptSubmit", "python3 /a/ctxhook.py", stdout, nil),
		additionalContext(t, ctx),
		reply(t, "m1", 0, 100, 0, 100),
	)
	if h := s.hooks["UserPromptSubmit | ctxhook.py"]; h == nil || h.fires != 1 {
		t.Fatalf("json-stdout injection not attributed: %v", keys(s))
	}
	if s.resolved != 1 || s.injections != 1 {
		t.Errorf("resolved %d of %d", s.resolved, s.injections)
	}
}

func TestScanCreditsEachPartOfAJoinedContextBlock(t *testing.T) {
	big := strings.Repeat("horizon line ", 40)
	small := "plans notice, a short one"
	out := func(c string) string {
		return jl(t, map[string]any{"hookSpecificOutput": map[string]any{"additionalContext": c}})
	}
	s := scanLines(t, nil,
		hookSuccess(t, "SessionStart", "/bin/planner horizon-hook", out(big), nil),
		hookSuccess(t, "SessionStart", "/bin/plans-notice", out(small), nil),
		additionalContext(t, small, big),
		reply(t, "m1", 0, 100, 0, 100),
	)
	h, p := s.hooks["SessionStart | planner horizon-hook"], s.hooks["SessionStart | plans-notice"]
	if h == nil || p == nil || h.injected != int64(len(big)/4) || p.injected != int64(len(small)/4) {
		t.Fatalf("each hook should be credited with its own part: %v", keys(s))
	}
	if s.injections != 2 || s.resolved != 2 {
		t.Errorf("resolved %d of %d", s.resolved, s.injections)
	}
}

func TestScanJSONStdoutIsNotCountedTwice(t *testing.T) {
	stdout := jl(t, map[string]any{"hookSpecificOutput": map[string]any{"additionalContext": "abc"}})
	s := scanLines(t, nil, hookSuccess(t, "UserPromptSubmit", "python3 /a/x.py", stdout, nil))
	if s.injections != 0 {
		t.Errorf("a hook_success with JSON stdout injected %d times on its own", s.injections)
	}
}

func TestScanResolvesFromWrapperLog(t *testing.T) {
	text := "anonymous injection whose command the transcript never named"
	byHash := map[uint64]string{hashText(text): "SessionStart | from-the-log"}
	s := scanLines(t, byHash, additionalContext(t, text), reply(t, "m1", 0, 100, 0, 100))
	if h := s.hooks["SessionStart | from-the-log"]; h == nil || h.fires != 1 {
		t.Fatalf("log join failed: %v", keys(s))
	}
	if s.resolved != 1 {
		t.Errorf("resolved = %d", s.resolved)
	}
}

func TestScanUnmatchedIsUnnamedAndLeaksNoText(t *testing.T) {
	old := showLabels
	t.Cleanup(func() { showLabels = old })
	showLabels = false
	s := scanLines(t, nil, additionalContext(t, "PRIVATEMEMORY the user's note about their plans"), reply(t, "m1", 0, 100, 0, 100))
	if s.resolved != 0 || s.injections != 1 {
		t.Fatalf("resolved %d of %d", s.resolved, s.injections)
	}
	for k := range s.hooks {
		if strings.Contains(k, "PRIVATEMEMORY") || strings.Contains(k, "plans") {
			t.Errorf("row key leaks hook text: %q", k)
		}
		if !strings.HasPrefix(k, "? ") || !strings.Contains(k, "unnamed") {
			t.Errorf("unmatched row = %q", k)
		}
	}
}

func TestScanTimingsAndAnonymousCommands(t *testing.T) {
	d1, d2 := int64(100), int64(300)
	s := scanLines(t, nil,
		hookSuccess(t, "PreToolUse", "bash /a/gate.sh", "", &d1),
		hookSuccess(t, "PreToolUse", "bash /a/gate.sh", "", &d2),
		hookSuccess(t, "PreToolUse", "command hook 4", "", &d1),
		hookSuccess(t, "PreToolUse", "bash /a/nodur.sh", "", nil),
	)
	g := s.timings["PreToolUse | gate.sh"]
	if g == nil || g.fires != 2 || g.total != 400 || g.max != 300 {
		t.Errorf("gate timing = %+v", g)
	}
	if a := s.timings["PreToolUse | command hook N"]; a == nil || a.fires != 1 {
		t.Errorf("anonymous timing = %+v", a)
	}
	if _, ok := s.timings["PreToolUse | nodur.sh"]; ok {
		t.Error("a record with no durationMs should not create a timing row")
	}
}

func TestScanStopPhaseSyncAndAsync(t *testing.T) {
	sum := func(infos ...map[string]any) string {
		return jl(t, map[string]any{"type": "system", "subtype": "stop_hook_summary", "hookInfos": infos})
	}
	slow := func(d int) map[string]any {
		return map[string]any{"command": "python3 /a/slow_hook.py stop", "durationMs": d}
	}
	async := map[string]any{"command": "python3 /a/slow_hook.py stop"}
	anon := map[string]any{"command": "command hook 2", "durationMs": 50}
	s := scanLines(t, nil, sum(slow(1000), anon), sum(slow(3000)), sum(async), sum(async))
	h := s.stopPhase["Stop | slow_hook.py stop"]
	if h == nil || h.sync != 2 || h.async != 2 || h.total != 4000 || h.max != 3000 {
		t.Errorf("slow = %+v", h)
	}
	if a := s.stopPhase["Stop | command hook N"]; a == nil || a.sync != 1 || a.total != 50 {
		t.Errorf("anon = %+v", a)
	}
}

func TestScanHeadlessSessionsByCwd(t *testing.T) {
	mk := func(id, cwd, entry string, in, out int64) string {
		return jl(t, map[string]any{"type": "assistant", "entrypoint": entry, "cwd": cwd, "message": map[string]any{"id": id,
			"usage": map[string]any{"input_tokens": in, "output_tokens": out, "cache_read_input_tokens": 5}}})
	}
	s := scanLines(t, nil, mk("a", "/w1", "sdk-cli", 10, 1), mk("b", "/w1", "sdk-cli", 20, 2), mk("c", "/w2", "sdk-cli", 5, 5), mk("d", "/w3", "cli", 99, 99))
	if u := s.headless["/w1"]; u == nil || u.Input != 30 || u.Output != 3 || u.CacheRead != 10 {
		t.Errorf("/w1 = %+v", u)
	}
	if s.headless["/w2"] == nil {
		t.Error("/w2 missing")
	}
	if _, ok := s.headless["/w3"]; ok {
		t.Error("an interactive session was counted as headless")
	}
}

func TestScanSurvivesGarbage(t *testing.T) {
	s := scanLines(t, nil,
		"",
		"not json at all",
		`{"type":"assistant"`, // truncated
		`{"type":"user","message":{"content":"mentions usage and hook words but is not a record we read"}}`,
		`{"attachment":{"type":"hook_success"}}`,
		reply(t, "ok", 10, 0, 0, 0),
	)
	if !near(s.allInput, 10) {
		t.Errorf("allInput = %v after garbage", s.allInput)
	}
}

func TestScanHandlesLongLines(t *testing.T) {
	big := strings.Repeat("x", 3<<20) // 3 MB of tool output on one line
	line := jl(t, map[string]any{"type": "user", "message": map[string]any{"content": big, "usage_note": "hook"}})
	s := scanLines(t, nil, line, reply(t, "m", 10, 0, 0, 0))
	if !near(s.allInput, 10) {
		t.Errorf("a long line stopped the scan: allInput = %v", s.allInput)
	}
}

func TestScanSkipsStopStdoutAndPlainStdoutOnOtherEvents(t *testing.T) {
	s := scanLines(t, nil,
		hookSuccess(t, "Stop", "python3 /a/x.py", "visible only in the terminal", nil),
		hookSuccess(t, "PostToolUse", "python3 /a/x.py", "also not context", nil),
	)
	if s.injections != 0 {
		t.Errorf("counted %d injections that never reached context", s.injections)
	}
}

func keys(s *stats) []string {
	var k []string
	for x := range s.hooks {
		k = append(k, x)
	}
	return k
}

func TestScanTreeSeparatesSideAgents(t *testing.T) {
	root := t.TempDir()
	write := func(rel string, lines ...string) {
		p := filepath.Join(root, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
	}
	inj := hookSuccess(t, "UserPromptSubmit", "python3 /a/foo.py", text40, nil)
	write("proj/main.jsonl", inj, reply(t, "m1", 0, 1000, 0, 1000))
	write("proj/sess/subagents/agent-1.jsonl", inj, reply(t, "s1", 0, 500, 0, 500))
	write("proj/sess/subagents/agent-2.jsonl", inj, reply(t, "s2", 0, 500, 0, 500))
	write("proj/notes.txt", "ignored")

	all, side, files, sideFiles := scanTree(root, time.Now().Add(-time.Hour), nil)
	if files != 3 || sideFiles != 2 {
		t.Errorf("files %d side %d, want 3 and 2", files, sideFiles)
	}
	if !near(all.allInput, 2000+1000+1000) || !near(side.allInput, 2000) {
		t.Errorf("allInput all %v side %v", all.allInput, side.allInput)
	}
	if h := all.hooks["UserPromptSubmit | foo.py"]; h == nil || h.fires != 3 || !near(h.cost, 60) {
		t.Errorf("all hook = %+v", h)
	}
	if h := side.hooks["UserPromptSubmit | foo.py"]; h == nil || h.fires != 2 || !near(h.cost, 40) {
		t.Errorf("side hook = %+v", h)
	}
}

func TestScanTreeHonoursTheWindow(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "old.jsonl")
	os.WriteFile(p, []byte(reply(t, "m", 10, 0, 0, 0)+"\n"), 0o644)
	old := time.Now().Add(-72 * time.Hour)
	os.Chtimes(p, old, old)
	all, _, files, _ := scanTree(root, time.Now().Add(-24*time.Hour), nil)
	if files != 0 || all.allInput != 0 {
		t.Errorf("a file outside the window was read: files %d", files)
	}
}

func TestIsSideAgent(t *testing.T) {
	cases := map[string]bool{
		"/h/.claude/projects/p/s/subagents/agent-1.jsonl": true,
		"/h/.claude/projects/p/s.jsonl":                   false,
		"/h/.claude/projects/subagents-notes/s.jsonl":     false,
	}
	for p, want := range cases {
		if isSideAgent(p) != want {
			t.Errorf("isSideAgent(%q) = %v", p, !want)
		}
	}
}

func TestMergeAddsEverything(t *testing.T) {
	a, b := newStats(), newStats()
	a.hooks["k"] = &tally{fires: 1, injected: 10, carried: 20, cost: 5, rewrites: 1}
	b.hooks["k"] = &tally{fires: 2, injected: 1, carried: 2, cost: 3, rewrites: 2}
	b.hooks["only-b"] = &tally{fires: 1}
	a.timings["t"] = &timing{fires: 1, total: 10, max: 10}
	b.timings["t"] = &timing{fires: 1, total: 5, max: 50}
	a.stopPhase["s"] = &stopTally{sync: 1, total: 7, max: 7}
	b.stopPhase["s"] = &stopTally{sync: 1, async: 2, total: 3, max: 3}
	a.headless["/w"] = &usage{Input: 1, Output: 1}
	b.headless["/w"] = &usage{Input: 2, CacheRead: 4}
	a.allInput, b.allInput = 1, 2
	a.injections, b.injections, a.resolved, b.resolved = 1, 2, 1, 1
	a.merge(b)
	if h := a.hooks["k"]; h.fires != 3 || h.injected != 11 || h.carried != 22 || !near(h.cost, 8) || h.rewrites != 3 {
		t.Errorf("hooks = %+v", h)
	}
	if a.hooks["only-b"] == nil {
		t.Error("a row only in b was dropped")
	}
	if m := a.timings["t"]; m.fires != 2 || m.total != 15 || m.max != 50 {
		t.Errorf("timing = %+v", m)
	}
	if m := a.stopPhase["s"]; m.sync != 2 || m.async != 2 || m.total != 10 || m.max != 7 {
		t.Errorf("stop = %+v", m)
	}
	if u := a.headless["/w"]; u.Input != 3 || u.Output != 1 || u.CacheRead != 4 {
		t.Errorf("headless = %+v", u)
	}
	if !near(a.allInput, 3) || a.injections != 3 || a.resolved != 2 {
		t.Errorf("totals = %v %d %d", a.allInput, a.injections, a.resolved)
	}
}

func TestPrintSide(t *testing.T) {
	all, side := newStats(), newStats()
	all.allInput, side.allInput = 1000, 250
	all.hooks["a"] = &tally{cost: 10}
	side.hooks["a"] = &tally{cost: 5, injected: 50, fires: 2}
	out := capture(t, func() { printSide(side, all, 3, 10, 5) })
	for _, want := range []string{"3 of 10 transcripts", "25.0% of all input-side spend", "2.0% of what they spend", "50.0% of all hook cost"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	out = capture(t, func() { printSide(newStats(), all, 0, 10, 5) })
	if !strings.Contains(out, "none in this window") {
		t.Errorf("empty case:\n%s", out)
	}
}

// at stamps a transcript line with a record timestamp.
func at(t *testing.T, line string, ts time.Time) string {
	t.Helper()
	return strings.TrimSuffix(line, "}") + `,"timestamp":"` + ts.UTC().Format(time.RFC3339Nano) + `"}`
}

func TestScanSkipsRecordsBeforeTheWindow(t *testing.T) {
	now := time.Now()
	old, recent := now.Add(-30*24*time.Hour), now.Add(-time.Hour)
	s := newStats()
	lines := []string{
		at(t, hookSuccess(t, "UserPromptSubmit", "python3 /a/old.py", text40, nil), old),
		at(t, reply(t, "m1", 1, 0, 100, 0), old),
		at(t, hookSuccess(t, "UserPromptSubmit", "python3 /a/new.py", text40, nil), recent),
		at(t, reply(t, "m2", 1, 0, 100, 0), recent),
	}
	s.scan(strings.NewReader(strings.Join(lines, "\n")+"\n"), nil, now.Add(-48*time.Hour))
	if _, ok := s.hooks["UserPromptSubmit | old.py"]; ok {
		t.Errorf("an injection from before the window must not count: %+v", s.hooks)
	}
	h := s.hooks["UserPromptSubmit | new.py"]
	if h == nil || h.fires != 1 || h.carried != 10 {
		t.Errorf("the recent injection counts once, carried by the one recent reply: %+v", h)
	}
	if s.injections != 1 {
		t.Errorf("injections = %d, want 1", s.injections)
	}
}
