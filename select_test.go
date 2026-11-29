package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// selectEnv points the gate at private state, config and log, and returns the env to pass a child.
func selectEnv(t *testing.T) (env []string, log string) {
	t.Helper()
	d := t.TempDir()
	log = filepath.Join(d, "hooks.jsonl")
	t.Setenv("DEMURRAGE_SELECT_DIR", filepath.Join(d, "select"))
	t.Setenv("DEMURRAGE_SELECT_CONFIG", filepath.Join(d, "select.json"))
	t.Setenv("DEMURRAGE_LOG", log)
	// Inside a Claude Code session this names the running session, which select uses as its default scope.
	t.Setenv("CLAUDE_CODE_SESSION_ID", "")
	return append(os.Environ(), "DEMURRAGE_SELECT_DIR="+filepath.Join(d, "select"),
		"DEMURRAGE_SELECT_CONFIG="+filepath.Join(d, "select.json"), "DEMURRAGE_LOG="+log), log
}

func writeRules(t *testing.T, file string, rules ...rule) {
	t.Helper()
	if err := writeJSONAtomic(file, ruleFile{Rules: rules}); err != nil {
		t.Fatal(err)
	}
}

func TestDecideLayersLastMatchWinsAndExpiry(t *testing.T) {
	selectEnv(t)
	const cmd = "python3 /a/slow_hook.py stop"
	writeRules(t, globalFile(), rule{Match: "slow_hook.py*", Action: "off"})
	if d, _ := decide("Stop", cmd, "s1", "/p", time.Now()); !d.off || d.layer != "global" {
		t.Fatalf("global off: %+v", d)
	}
	writeRules(t, projectFile("/p"), rule{Match: "Stop | slow_hook.py*", Action: "on"})
	if d, _ := decide("Stop", cmd, "s1", "/p", time.Now()); d.off || d.layer != "project" {
		t.Errorf("project on should beat global off: %+v", d)
	}
	if d, _ := decide("Stop", cmd, "s1", "/other", time.Now()); !d.off {
		t.Errorf("another project still sees the global rule: %+v", d)
	}
	writeRules(t, sessionFile("s1"), rule{Match: hookID("Stop", cmd), Action: "off"})
	if d, _ := decide("Stop", cmd, "s1", "/p", time.Now()); !d.off || d.layer != "session" {
		t.Errorf("session off by id should beat project on: %+v", d)
	}
	if d, _ := decide("Stop", cmd, "s2", "/p", time.Now()); d.off {
		t.Errorf("another session is unaffected: %+v", d)
	}
	writeRules(t, sessionFile("s1"), rule{Match: "*", Action: "off", Until: time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)})
	if d, _ := decide("Stop", cmd, "s1", "/p", time.Now()); d.off && d.layer == "session" {
		t.Errorf("an expired rule must be ignored: %+v", d)
	}
	if d, _ := decide("PreToolUse", cmd, "s2", "", time.Now()); !d.off {
		t.Errorf("a label glob with no event prefix matches in any event: %+v", d)
	}
	if d, _ := decide("Stop", "other.sh", "s2", "", time.Now()); d.off {
		t.Errorf("unrelated hook: %+v", d)
	}
}

func TestProjectRuleCoversSubdirectoriesAndNearestWins(t *testing.T) {
	selectEnv(t)
	const cmd = "python3 /a/slow_hook.py stop"
	writeRules(t, globalFile(), rule{Match: "slow_hook.py*", Action: "off"})
	writeRules(t, projectFile("/p"), rule{Match: "slow_hook.py*", Action: "on"})
	if d, _ := decide("Stop", cmd, "s1", "/p/wt-a/web", time.Now()); d.off || d.layer != "project" {
		t.Errorf("a rule on /p should cover /p/wt-a/web: %+v", d)
	}
	if d, _ := decide("Stop", cmd, "s1", "/pq", time.Now()); !d.off {
		t.Errorf("/pq is not under /p: %+v", d)
	}
	writeRules(t, projectFile("/p/wt-a"), rule{Match: "slow_hook.py*", Action: "off"})
	if d, _ := decide("Stop", cmd, "s1", "/p/wt-a/web", time.Now()); !d.off {
		t.Errorf("the nearer project rule should win: %+v", d)
	}
	if d, _ := decide("Stop", cmd, "s1", "/p/other", time.Now()); d.off {
		t.Errorf("a sibling keeps the /p rule: %+v", d)
	}
}

func TestExactProjectRuleStaysInItsDirectory(t *testing.T) {
	selectEnv(t)
	const cmd = "python3 /a/slow_hook.py stop"
	writeRules(t, globalFile(), rule{Match: "slow_hook.py*", Action: "off"})
	writeRules(t, projectFile("/docs"), rule{Match: "slow_hook.py*", Action: "on", Exact: true})
	if d, _ := decide("Stop", cmd, "s1", "/docs", time.Now()); d.off || d.source() != "project /docs: slow_hook.py*" {
		t.Errorf("an exact rule applies in its own directory: %+v %q", d, d.source())
	}
	if d, _ := decide("Stop", cmd, "s1", "/docs/other", time.Now()); !d.off || d.layer != "global" {
		t.Errorf("an exact rule must not reach a subdirectory: %+v", d)
	}
	if d, _ := decide("Stop", cmd, "s1", "/docs/", time.Now()); d.off {
		t.Errorf("a trailing slash is the same directory: %+v", d)
	}
}

func TestGateFailsOpenAndProtectedAlwaysRuns(t *testing.T) {
	selectEnv(t)
	if err := os.MkdirAll(filepath.Dir(globalFile()), 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(globalFile(), []byte("{not json"), 0o600)
	skip, _, stateErr := gate("Stop", "x.sh", "s", "")
	if skip || stateErr == "" {
		t.Errorf("a corrupt state file must run the hook and report why: skip %v err %q", skip, stateErr)
	}
	writeRules(t, globalFile(), rule{Match: "git-leak-guard.sh", Action: "off"})
	if skip, _, _ := gate("PreToolUse", "/h/git-leak-guard.sh", "s", ""); !skip {
		t.Error("an unprotected hook with an off rule is skipped")
	}
	os.WriteFile(selectConfigPath(), []byte(`{"protected":["git-leak-guard.sh"]}`), 0o600)
	if skip, _, _ := gate("PreToolUse", "/h/git-leak-guard.sh", "s", ""); skip {
		t.Error("a protected hook runs even when a rule says off")
	}
}

func TestGateRunsAnOffHookWhenConfigIsUnreadable(t *testing.T) {
	selectEnv(t)
	writeRules(t, globalFile(), rule{Match: "git-leak-guard.sh", Action: "off"})
	os.WriteFile(selectConfigPath(), []byte(`{"protected":[`), 0o600)
	skip, _, stateErr := gate("PreToolUse", "/h/git-leak-guard.sh", "s", "")
	if skip || !strings.Contains(stateErr, "select.json") {
		t.Errorf("an unreadable protected list must run the hook and say why: skip %v err %q", skip, stateErr)
	}
}

func TestWrapperPassesExitTwoWhenConfigIsCorrupt(t *testing.T) {
	env, _ := selectEnv(t)
	writeRules(t, globalFile(), rule{Match: "echo*", Action: "off"})
	os.WriteFile(selectConfigPath(), []byte("{oops"), 0o600)
	if out, code := runGated(t, env, "s", "/p", "echo blocked; exit 2"); code != 2 || !strings.Contains(out, "blocked") {
		t.Errorf("a gate that can't read its protected list must still run and block: %d %q", code, out)
	}
}

func TestMalformedUntilIgnoresTheRuleAndSaysSo(t *testing.T) {
	selectEnv(t)
	writeRules(t, globalFile(), rule{Match: "x.sh", Action: "off", Until: "tomorrow"})
	skip, _, stateErr := gate("Stop", "x.sh", "s", "")
	if skip || !strings.Contains(stateErr, "tomorrow") {
		t.Errorf("a rule whose until doesn't parse must not apply, and the log must say why: skip %v err %q", skip, stateErr)
	}
}

func TestSelectOffChecksProjectHooksAndFailsClosed(t *testing.T) {
	env, _ := selectEnv(t)
	user := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(user, []byte(`{"hooks":{}}`), 0o644)
	proj := t.TempDir()
	os.MkdirAll(filepath.Join(proj, ".claude"), 0o755)
	os.WriteFile(filepath.Join(proj, ".claude", "settings.local.json"),
		[]byte(`{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"/h/project-guard.sh"}]}]}}`), 0o644)
	sel := func(args ...string) (string, int) {
		cmd := exec.Command(builtBin, append([]string{"select"}, args...)...)
		cmd.Env = env
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	if out, code := sel("off", "project-guard.sh", "--project", proj, "--settings", user); code != 1 || !strings.Contains(out, "PreToolUse | project-guard.sh") {
		t.Errorf("a blocking hook in a project file must be refused: %d %s", code, out)
	}
	if out, code := sel("off", "x.sh", "--global", "--settings", filepath.Join(t.TempDir(), "missing.json")); code != 1 || !strings.Contains(out, "can't check") {
		t.Errorf("unreadable settings must refuse rather than skip the check: %d %s", code, out)
	}
	if rf, _ := readRules(globalFile()); len(rf.Rules) != 0 {
		t.Errorf("nothing may be written: %+v", rf)
	}
	if out, code := sel("off", "no-such-hook.sh", "--project", proj, "--settings", user); code != 0 || !strings.Contains(out, "matches no hook") {
		t.Errorf("a match that reaches no hook warns and still writes: %d %s", code, out)
	}
	if _, code := sel("off", "project-guard.sh", "--project", proj, "--settings", user, "--force"); code != 0 {
		t.Error("--force writes it anyway")
	}
}

// runGated runs the built wrapper on `sh -c <script>` with a hook payload on stdin.
func runGated(t *testing.T, env []string, session, cwd, script string) (string, int) {
	t.Helper()
	payload := `{"session_id":"` + session + `","cwd":"` + cwd + `","hook_event_name":"Stop"}`
	cmd := exec.Command(builtBin, "run", "--sync", "--", script)
	cmd.Env = env
	cmd.Stdin = strings.NewReader(payload)
	var out bytes.Buffer
	cmd.Stdout = &out
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return out.String(), code
}

func TestWrapperSkipsDisabledHookForOneSessionOnly(t *testing.T) {
	env, log := selectEnv(t)
	marker := filepath.Join(t.TempDir(), "ran")
	script := "echo ran >> " + marker + "; echo hi"
	writeRules(t, sessionFile("s1"), rule{Match: "echo*", Action: "off", Reason: "test"})

	out, code := runGated(t, env, "s1", "/p", script)
	if out != "" || code != 0 {
		t.Fatalf("skipped hook: out %q code %d", out, code)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the hook ran although the session switched it off")
	}
	if out, _ := runGated(t, env, "s2", "/p", script); !strings.Contains(out, "hi") {
		t.Fatalf("another session must still run it: %q", out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("hook didn't run for the other session")
	}
	raw, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 {
		t.Fatalf("log lines %d: %s", len(lines), raw)
	}
	var skipped, ran hookRun
	json.Unmarshal([]byte(lines[0]), &skipped)
	json.Unmarshal([]byte(lines[1]), &ran)
	if !skipped.Skipped || skipped.Session != "s1" || skipped.Event != "Stop" || !strings.HasPrefix(skipped.Gate, "session: echo*") || skipped.WallMs != 0 {
		t.Errorf("skipped record: %+v", skipped)
	}
	if ran.Skipped || ran.Session != "s2" || ran.Exit != 0 {
		t.Errorf("ran record: %+v", ran)
	}
	// Re-enabling takes effect on the next run, with no restart.
	writeRules(t, sessionFile("s1"), rule{Match: "echo*", Action: "on"})
	if out, _ := runGated(t, env, "s1", "/p", script); !strings.Contains(out, "hi") {
		t.Errorf("switched back on: %q", out)
	}
}

func TestWrapperRunsHookWhenStateIsCorrupt(t *testing.T) {
	env, log := selectEnv(t)
	os.MkdirAll(filepath.Dir(globalFile()), 0o700)
	os.WriteFile(globalFile(), []byte("oops"), 0o600)
	if out, _ := runGated(t, env, "s", "/p", "echo hi"); !strings.Contains(out, "hi") {
		t.Fatalf("hook should run: %q", out)
	}
	raw, _ := os.ReadFile(log)
	var r hookRun
	json.Unmarshal(raw, &r)
	if r.StateErr == "" || r.Skipped {
		t.Errorf("record: %+v", r)
	}
}

func TestSkippedRunsAreNotRunsInTheReport(t *testing.T) {
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	now := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano)
	writeRuns(t, log,
		hookRun{TS: now, Event: "Stop", Mode: "sync", Cmd: "a.sh", WallMs: 100},
		hookRun{TS: now, Event: "Stop", Mode: "sync", Cmd: "a.sh", Skipped: true, Gate: "session: a.sh"},
		hookRun{TS: now, Event: "Stop", Mode: "sync", Cmd: "b.sh", Skipped: true, Gate: "global: b.sh"})
	got := buildHooksReport(log, 1, 25)
	by := map[string]hookReport{}
	for _, h := range got.Hooks {
		by[h.Hook] = h
	}
	if got.Runs != 1 || by["Stop | a.sh"].Runs != 1 || by["Stop | a.sh"].Skipped != 1 {
		t.Errorf("a.sh: %+v runs %d", by["Stop | a.sh"], got.Runs)
	}
	if b := by["Stop | b.sh"]; b.Runs != 0 || b.Skipped != 1 {
		t.Errorf("a hook that only ever skipped: %+v", b)
	}
}

func TestSelectCommandsEditStateAndRefuseProtected(t *testing.T) {
	env, _ := selectEnv(t)
	settings := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(settings, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/x/demurrage run --sync -- 'python3 /a/slow_hook.py stop'"}]}],
	  "PreToolUse":[{"hooks":[{"type":"command","command":"/h/git-leak-guard.sh"}]}]}}`), 0o644)
	os.WriteFile(selectConfigPath(), []byte(`{"protected":["git-leak-guard.sh"]}`), 0o600)
	sel := func(args ...string) (string, int) {
		cmd := exec.Command(builtBin, append([]string{"select"}, args...)...)
		cmd.Env = env
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return string(out), code
	}
	if out, code := sel("off", "slow_hook.py*", "--session", "s1", "--for", "1h", "--reason", "noise", "--settings", settings); code != 0 {
		t.Fatalf("off: %d %s", code, out)
	}
	out, _ := sel("list", "--session", "s1", "--settings", settings)
	var l struct {
		Hooks []struct{ Hook, State, By string }
	}
	if err := json.Unmarshal([]byte(out), &l); err != nil || len(l.Hooks) != 2 {
		t.Fatalf("list: %v %s", err, out)
	}
	for _, h := range l.Hooks {
		if h.Hook == "slow_hook.py stop" && (h.State != "off" || !strings.HasPrefix(h.By, "session")) {
			t.Errorf("slow hook should be off by the session rule: %+v", h)
		}
		if h.Hook == "git-leak-guard.sh" && h.State != "on" {
			t.Errorf("%+v", h)
		}
	}
	out, _ = sel("list", "--session", "s2", "--settings", settings)
	if strings.Contains(out, `"off"`) {
		t.Errorf("another session sees nothing off: %s", out)
	}
	if out, code := sel("off", "git-leak-guard.sh", "--session", "s1", "--settings", settings); code == 0 || !strings.Contains(out, "protected") {
		t.Errorf("protected hook must be refused: %d %s", code, out)
	}
	if out, code := sel("off", "*", "--global", "--settings", settings); code == 0 || !strings.Contains(out, "PreToolUse | git-leak-guard.sh") || !strings.Contains(out, "--force") {
		t.Errorf("a glob that reaches a blocking gate must be refused and name it: %d %s", code, out)
	}
	if rf, _ := readRules(globalFile()); len(rf.Rules) != 0 {
		t.Errorf("a refused off writes nothing: %+v", rf)
	}
	if out, code := sel("off", "x.sh"); code != 2 || !strings.Contains(out, "--session") {
		t.Errorf("a scope is required: %d %s", code, out)
	}
	if _, code := sel("on", "slow_hook.py*", "--session", "s1", "--settings", settings); code != 0 {
		t.Error("on")
	}
	if out, _ := sel("list", "--session", "s1", "--settings", settings); strings.Contains(out, `"off"`) || !strings.Contains(out, `"by": "session: slow_hook.py*"`) {
		t.Errorf("after on, the hook is on and list names the rule that turned it on: %s", out)
	}
	if out, code := sel("off", "x.sh", "--global", "--exact"); code != 2 || !strings.Contains(out, "--exact works only with --project") {
		t.Errorf("--exact needs --project: %d %s", code, out)
	}
	proj := t.TempDir()
	out, code := sel("off", "slow_hook.py*", "--project", proj, "--exact", "--settings", settings)
	if code != 0 || !strings.Contains(out, proj+" only") {
		t.Fatalf("exact off: %d %s", code, out)
	}
	if rf, err := readRules(projectFile(proj)); err != nil || rf.Dir != proj || len(rf.Rules) != 1 || !rf.Rules[0].Exact {
		t.Errorf("the project file records its directory and the exact rule: %+v %v", rf, err)
	}
	if out, _ := sel("list", "--project", filepath.Join(proj, "sub"), "--settings", settings); strings.Contains(out, `"off"`) {
		t.Errorf("an exact rule must not show in a subdirectory: %s", out)
	}
}

func TestWrapperStartsAHookThatGetsNoStdin(t *testing.T) {
	env, _ := selectEnv(t)
	cmd := exec.Command(builtBin, "run", "--sync", "--", "echo started")
	cmd.Env = env
	w, err := cmd.StdinPipe() // open and never written, as if the caller forgot to close it
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		cmd.Process.Kill()
		t.Fatal("the wrapper waited on a stdin that never arrived")
	}
	if !strings.Contains(out.String(), "started") {
		t.Errorf("hook output %q", out.String())
	}
}
