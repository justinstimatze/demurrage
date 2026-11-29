package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

type result struct {
	stdout, stderr string
	code           int
}

// wrap runs `demurrage run -- cmd` with stdin and a private log, as Claude Code would.
func wrap(t *testing.T, logf, stdin, cmd string) result {
	t.Helper()
	c := exec.Command(builtBin, "run", "--", cmd)
	c.Env = append(os.Environ(), "DEMURRAGE_LOG="+logf)
	c.Stdin = strings.NewReader(stdin)
	var o, e bytes.Buffer
	c.Stdout, c.Stderr = &o, &e
	err := c.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return result{o.String(), e.String(), code}
}

func readRuns(t *testing.T, logf string) []hookRun {
	t.Helper()
	b, err := os.ReadFile(logf)
	if err != nil {
		t.Fatal(err)
	}
	var out []hookRun
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var r hookRun
		if err := json.Unmarshal([]byte(l), &r); err != nil {
			t.Fatalf("log line is not json: %q", l)
		}
		out = append(out, r)
	}
	return out
}

func TestRunPassesThroughOutputInputAndExitCode(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	r := wrap(t, logf, "typed by claude", `cat; echo to-stderr >&2; exit 7`)
	if r.code != 7 {
		t.Errorf("exit code = %d, want 7", r.code)
	}
	if r.stdout != "typed by claude" || r.stderr != "to-stderr\n" {
		t.Errorf("stdout %q stderr %q", r.stdout, r.stderr)
	}
	runs := readRuns(t, logf)
	if len(runs) != 1 || runs[0].Exit != 7 || runs[0].OutBytes != len("typed by claude") || runs[0].ErrBytes != len("to-stderr\n") {
		t.Errorf("log = %+v", runs)
	}
}

func TestRunEmptyStdinReachesHookAsEOF(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	r := wrap(t, logf, "", `cat; echo done`)
	if r.code != 0 || r.stdout != "done\n" {
		t.Errorf("hook hung or lost EOF: %+v", r)
	}
}

func TestRunUsageErrors(t *testing.T) {
	for _, args := range [][]string{{"run"}, {"run", "--"}, {"run", "--", "a", "b"}} {
		c := exec.Command(builtBin, args...)
		c.Env = append(os.Environ(), "DEMURRAGE_LOG="+filepath.Join(t.TempDir(), "l"))
		err := c.Run()
		ee, ok := err.(*exec.ExitError)
		if !ok || ee.ExitCode() != 2 {
			t.Errorf("%v: err = %v, want exit 2", args, err)
		}
	}
}

func TestRunWorksWithoutTheDoubleDash(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	c := exec.Command(builtBin, "run", "echo hi")
	c.Env = append(os.Environ(), "DEMURRAGE_LOG="+logf)
	out, err := c.Output()
	if err != nil || string(out) != "hi\n" {
		t.Errorf("out %q err %v", out, err)
	}
}

func TestRunSetsHookEnvironment(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	cmd := `echo $DEMURRAGE_HOOK`
	r := wrap(t, logf, "", cmd)
	if want := fmt.Sprintf("%016x\n", hashText(cmd)); r.stdout != want {
		t.Errorf("DEMURRAGE_HOOK = %q, want %q", r.stdout, want)
	}
}

func TestRunLogsEventSessionAndTool(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	wrap(t, logf, `{"hook_event_name":"PreToolUse","session_id":"s-123","tool_name":"Bash","tool_input":{"command":"ls"}}`, `true`)
	r := readRuns(t, logf)[0]
	if r.Event != "PreToolUse" || r.Session != "s-123" || r.Tool != "Bash" {
		t.Errorf("meta = %+v", r)
	}
	if _, err := time.Parse(time.RFC3339Nano, r.TS); err != nil {
		t.Errorf("ts = %q: %v", r.TS, err)
	}
}

func TestRunSurvivesUnparseableStdin(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	r := wrap(t, logf, "this is not json", `echo ok`)
	if r.code != 0 || r.stdout != "ok\n" {
		t.Errorf("%+v", r)
	}
	if got := readRuns(t, logf)[0]; got.Event != "" || got.Exit != 0 {
		t.Errorf("run = %+v", got)
	}
}

func TestRunLogsContextHashTheSameWayTheReportReadsIt(t *testing.T) {
	prompt := `{"hook_event_name":"UserPromptSubmit","session_id":"s"}`
	logf := filepath.Join(t.TempDir(), "l.jsonl")

	wrap(t, logf, prompt, `printf '  plain context  \n'`)
	wrap(t, logf, prompt, `printf '{"hookSpecificOutput":{"additionalContext":"json context"}}'`)
	wrap(t, logf, `{"hook_event_name":"PreToolUse"}`, `printf 'not context on this event'`)
	wrap(t, logf, `{"hook_event_name":"Stop"}`, `printf '{"decision":"block"}'`)
	runs := readRuns(t, logf)

	if want := fmt.Sprintf("%016x", hashText("plain context")); runs[0].CtxHash != want || runs[0].CtxChars != len("plain context") {
		t.Errorf("plain: %+v want hash %s", runs[0], want)
	}
	if want := fmt.Sprintf("%016x", hashText("json context")); runs[1].CtxHash != want || runs[1].CtxChars != len("json context") {
		t.Errorf("json: %+v want hash %s", runs[1], want)
	}
	if runs[2].CtxHash != "" || runs[3].CtxHash != "" {
		t.Errorf("text that never reaches context was hashed: %+v %+v", runs[2], runs[3])
	}
}

func TestRunLogNeverHoldsHookText(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	stdin := `{"hook_event_name":"UserPromptSubmit","session_id":"s","prompt":"sentinelprompt"}`
	r := wrap(t, logf, stdin, `tr a-z A-Z | tee /dev/stderr`)
	if !strings.Contains(r.stdout, "SENTINELPROMPT") || !strings.Contains(r.stderr, "SENTINELPROMPT") {
		t.Fatalf("the hook did not echo its input: %+v", r)
	}
	raw, _ := os.ReadFile(logf)
	for _, s := range []string{"sentinelprompt", "SENTINELPROMPT"} {
		if bytes.Contains(raw, []byte(s)) {
			t.Errorf("log holds hook text %q:\n%s", s, raw)
		}
	}
}

func TestRunRedactsSecretsInLoggedCommand(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	r := wrap(t, logf, "", `API_TOKEN=hunter2 sh -c 'echo $API_TOKEN'`)
	if r.stdout != "hunter2\n" {
		t.Fatalf("the hook itself must still see the real value: %q", r.stdout)
	}
	raw, _ := os.ReadFile(logf)
	if bytes.Contains(raw, []byte("hunter2")) {
		t.Errorf("secret reached the log:\n%s", raw)
	}
	if got := readRuns(t, logf)[0].Cmd; !strings.HasPrefix(got, "API_TOKEN=<redacted> ") {
		t.Errorf("name should stay visible, cmd = %q", got)
	}
}

func TestRunReportsSignalDeathAs128PlusSignal(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	r := wrap(t, logf, "", `kill -TERM $$`)
	if r.code != 128+int(syscall.SIGTERM) {
		t.Errorf("exit = %d, want 143", r.code)
	}
	if got := readRuns(t, logf)[0].Exit; got != 143 {
		t.Errorf("logged exit = %d", got)
	}
}

func TestRunMissingCommandIs127(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	r := wrap(t, logf, "", `/no/such/binary-xyz`)
	if r.code != 127 {
		t.Errorf("exit = %d, want 127", r.code)
	}
}

func TestRunLargeOutputPassesThroughWhole(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	r := wrap(t, logf, "", `head -c 700000 /dev/zero | tr '\0' x`)
	if len(r.stdout) != 700000 {
		t.Errorf("stdout truncated to %d bytes", len(r.stdout))
	}
	if got := readRuns(t, logf)[0].OutBytes; got != 700000 {
		t.Errorf("out_bytes = %d, want the full count", got)
	}
}

func TestRunLargeInputPassesThroughWhole(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	in := `{"hook_event_name":"PreToolUse","pad":"` + strings.Repeat("y", 500000) + `"}`
	r := wrap(t, logf, in, `wc -c`)
	if strings.TrimSpace(r.stdout) != fmt.Sprint(len(in)) {
		t.Errorf("hook read %q bytes, want %d", strings.TrimSpace(r.stdout), len(in))
	}
}

func TestRunRecordsCPUAndWallTime(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	wrap(t, logf, "", `sleep 0.3`)
	r := readRuns(t, logf)[0]
	if r.WallMs < 250 || r.WallMs > 5000 {
		t.Errorf("wall_ms = %d", r.WallMs)
	}
}

// A hook that touches 50 MB must log a peak near 50,000 KB on every OS. Darwin reports
// ru_maxrss in bytes, so a missing unit conversion reads about 50,000,000 there.
func TestRunRecordsMaxRSSInKB(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not on PATH")
	}
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	wrap(t, logf, "", `python3 -c "b = bytearray(50_000_000)"`)
	r := readRuns(t, logf)[0]
	if r.MaxRSSKB < 40_000 || r.MaxRSSKB > 500_000 {
		t.Errorf("maxrss_kb = %d, want about 50,000", r.MaxRSSKB)
	}
}

func TestRunConcurrentLinesStayWhole(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	const n = 24
	done := make(chan struct{})
	for i := 0; i < n; i++ {
		go func(i int) {
			wrap(t, logf, "", fmt.Sprintf("echo %d", i))
			done <- struct{}{}
		}(i)
	}
	for i := 0; i < n; i++ {
		<-done
	}
	if got := len(readRuns(t, logf)); got != n {
		t.Errorf("%d lines for %d runs (readRuns fails on a torn line)", got, n)
	}
}

// ---- install / uninstall ----

const sampleSettings = `{
  "model": "opus",
  "timeout": 600,
  "ratio": 1.50,
  "hooks": {
    "Stop": [
      {"hooks": [
        {"type": "command", "command": "python3 /a/h.py stop", "timeout": 30, "async": true},
        {"type": "prompt", "prompt": "is this done?"}
      ]}
    ],
    "PreToolUse": [
      {"matcher": "Bash", "hooks": [{"type": "command", "command": "echo it's <ok> & done"}]}
    ],
    "SessionStart": [
      {"hooks": [{"command": "/a/untyped.sh"}]}
    ]
  }
}`

func installRun(t *testing.T, verb, path string, extra ...string) (string, int) {
	t.Helper()
	args := append([]string{verb, "--settings", path}, extra...)
	c := exec.Command(builtBin, args...)
	var o bytes.Buffer
	c.Stdout, c.Stderr = &o, &o
	err := c.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	}
	return o.String(), code
}

func commands(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var s map[string]any
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("settings is no longer valid json: %v", err)
	}
	out := map[string]string{}
	for ev, gs := range s["hooks"].(map[string]any) {
		for i, g := range gs.([]any) {
			for j, h := range g.(map[string]any)["hooks"].([]any) {
				if c, ok := h.(map[string]any)["command"].(string); ok {
					out[fmt.Sprintf("%s/%d/%d", ev, i, j)] = c
				}
			}
		}
	}
	return out
}

func writeSettings(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "settings.json")
	if err := os.WriteFile(p, []byte(sampleSettings), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInstallDryRunWritesNothing(t *testing.T) {
	p := writeSettings(t)
	out, code := installRun(t, "install", p)
	if code != 0 || !strings.Contains(out, "3 command hooks to wrap") || !strings.Contains(out, "dry run") {
		t.Errorf("code %d out %q", code, out)
	}
	if b, _ := os.ReadFile(p); string(b) != sampleSettings {
		t.Error("a dry run changed settings.json")
	}
	if _, err := os.Stat(p + ".pre-demurrage"); err == nil {
		t.Error("a dry run wrote a backup")
	}
	if _, err := os.Stat(p + ".demurrage.tmp"); err == nil {
		t.Error("a dry run left a temp file")
	}
}

func TestInstallApplyWrapsEveryCommandHookAndOnlyThose(t *testing.T) {
	p := writeSettings(t)
	before := commands(t, p)
	asyncs := asyncFlags(t, p)
	if out, code := installRun(t, "install", p, "--apply"); code != 0 {
		t.Fatalf("code %d: %s", code, out)
	}
	after := commands(t, p)
	if len(after) != len(before) {
		t.Fatalf("hook count changed: %d to %d", len(before), len(after))
	}
	for k, orig := range before {
		want := wrapCmd(builtBin, map[bool]string{false: "sync", true: "async"}[asyncs[k]], orig)
		if after[k] != want {
			t.Errorf("%s = %q, want %q", k, after[k], want)
		}
	}
	raw, _ := os.ReadFile(p)
	s := string(raw)
	for _, must := range []string{`"timeout": 600`, `"timeout": 30`, `"ratio": 1.50`, `"async": true`, `"is this done?"`, `"type": "prompt"`} {
		if !strings.Contains(s, must) {
			t.Errorf("settings lost %s after install:\n%s", must, s)
		}
	}
	if strings.Contains(s, `\u0026`) || strings.Contains(s, `\u003c`) {
		t.Error("shell characters were HTML-escaped in the rewritten settings")
	}
	bak, err := os.ReadFile(p + ".pre-demurrage")
	if err != nil || string(bak) != sampleSettings {
		t.Errorf("backup missing or different: %v", err)
	}
	if fi, _ := os.Stat(p + ".pre-demurrage"); fi.Mode().Perm() != 0o600 {
		t.Errorf("backup mode = %v", fi.Mode().Perm())
	}
	if _, err := os.Stat(p + ".demurrage.tmp"); err == nil {
		t.Error("temp file left behind")
	}
}

func TestInstallIsIdempotent(t *testing.T) {
	p := writeSettings(t)
	installRun(t, "install", p, "--apply")
	once, _ := os.ReadFile(p)
	out, code := installRun(t, "install", p, "--apply")
	twice, _ := os.ReadFile(p)
	if code != 0 || !strings.Contains(out, "0 command hooks to wrap") {
		t.Errorf("code %d out %q", code, out)
	}
	if !bytes.Equal(once, twice) {
		t.Error("a second install changed the file (double wrap)")
	}
}

func TestUninstallRestoresEveryCommand(t *testing.T) {
	p := writeSettings(t)
	before := commands(t, p)
	installRun(t, "install", p, "--apply")
	out, code := installRun(t, "uninstall", p, "--apply")
	if code != 0 || !strings.Contains(out, "3 command hooks to unwrap") {
		t.Fatalf("code %d out %q", code, out)
	}
	after := commands(t, p)
	for k, orig := range before {
		if after[k] != orig {
			t.Errorf("%s = %q, want %q", k, after[k], orig)
		}
	}
	// Nothing left to unwrap.
	out, _ = installRun(t, "uninstall", p)
	if !strings.Contains(out, "0 command hooks to unwrap") {
		t.Errorf("out %q", out)
	}
}

func TestUninstallLeavesUnrelatedRunCommandsAlone(t *testing.T) {
	p := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(p, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/usr/bin/other run -- 'x'"},{"type":"command","command":"make run -- go"}]}]}}`), 0o644)
	out, code := installRun(t, "uninstall", p, "--apply")
	if code != 0 || !strings.Contains(out, "0 command hooks to unwrap") {
		t.Errorf("code %d out %q", code, out)
	}
}

func TestUninstallUndoesAnotherInstallPath(t *testing.T) {
	p := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(p, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"/old/place/demurrage run -- 'echo hi'"}]}]}}`), 0o644)
	installRun(t, "uninstall", p, "--apply")
	if got := commands(t, p)["Stop/0/0"]; got != "echo hi" {
		t.Errorf("command = %q", got)
	}
}

func TestInstallErrors(t *testing.T) {
	if _, code := installRun(t, "install", filepath.Join(t.TempDir(), "missing.json")); code != 1 {
		t.Errorf("missing file: code %d", code)
	}
	bad := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(bad, []byte("{not json"), 0o644)
	if _, code := installRun(t, "install", bad, "--apply"); code != 1 {
		t.Errorf("invalid json: code %d", code)
	}
	if b, _ := os.ReadFile(bad); string(b) != "{not json" {
		t.Error("an invalid file was modified")
	}
}

func TestInstallWithNoHooksWritesNothing(t *testing.T) {
	p := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(p, []byte(`{"model":"x"}`), 0o644)
	out, code := installRun(t, "install", p, "--apply")
	if code != 0 || !strings.Contains(out, "0 command hooks") {
		t.Errorf("code %d out %q", code, out)
	}
	if _, err := os.Stat(p + ".pre-demurrage"); err == nil {
		t.Error("a backup was made when nothing changed")
	}
}

func TestBackupKeepsTheOriginalAcrossReinstall(t *testing.T) {
	p := writeSettings(t)
	installRun(t, "install", p, "--apply")
	installRun(t, "uninstall", p, "--apply")
	installRun(t, "install", p, "--apply")
	if b, _ := os.ReadFile(p + ".pre-demurrage"); string(b) != sampleSettings {
		t.Error("the backup was overwritten by a later install")
	}
}

func TestInstalledHookRunsAndIsLogged(t *testing.T) {
	p := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(p, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo \"it's fine\""}]}]}}`), 0o644)
	installRun(t, "install", p, "--apply")
	wrapped := commands(t, p)["Stop/0/0"]

	logf := filepath.Join(t.TempDir(), "l.jsonl")
	c := exec.Command("sh", "-c", wrapped) // the wrapper is POSIX sh, so the test needs no bash
	c.Env = append(os.Environ(), "DEMURRAGE_LOG="+logf)
	out, err := c.CombinedOutput()
	if err != nil || string(out) != "it's fine\n" {
		t.Fatalf("wrapped %q: output %q err %v", wrapped, out, err)
	}
	if got := readRuns(t, logf)[0].Cmd; got != `echo "it's fine"` {
		t.Errorf("logged cmd = %q, want the original", got)
	}
}

func TestRewriteHooksIgnoresMalformedShapes(t *testing.T) {
	for _, in := range []string{`{}`, `{"hooks":[]}`, `{"hooks":{"Stop":"x"}}`, `{"hooks":{"Stop":[1,{"hooks":"y"},{"hooks":[null,{"command":""},{"type":"command"}]}]}}`} {
		var s map[string]any
		if err := json.Unmarshal([]byte(in), &s); err != nil {
			t.Fatal(err)
		}
		if n := rewriteHooks(s, func(c string, _ bool) (string, bool) { return c + "x", true }); n != 0 {
			t.Errorf("%s: rewrote %d hooks", in, n)
		}
	}
}

func TestCappedKeepsHeadAndCountsAll(t *testing.T) {
	c := &capped{max: 5}
	c.Write([]byte("abc"))
	c.Write([]byte("defgh"))
	c.Write([]byte("ij"))
	if string(c.buf) != "abcde" || c.n != 10 {
		t.Errorf("buf %q n %d", c.buf, c.n)
	}
	u := &capped{} // max 0: count only
	u.Write([]byte("xyz"))
	if len(u.buf) != 0 || u.n != 3 {
		t.Errorf("count-only = %+v", u)
	}
}

func TestLogPathHonoursEnvironment(t *testing.T) {
	t.Setenv("DEMURRAGE_LOG", "/x/y.jsonl")
	if logPath() != "/x/y.jsonl" {
		t.Errorf("logPath = %q", logPath())
	}
	t.Setenv("DEMURRAGE_LOG", "")
	t.Setenv("HOME", "/home/someone")
	if got := logPath(); got != "/home/someone/.local/state/demurrage/hooks.jsonl" {
		t.Errorf("default logPath = %q", got)
	}
}

func TestAppendLogCreatesPrivateFile(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "nested", "dir", "l.jsonl")
	t.Setenv("DEMURRAGE_LOG", logf)
	appendLog(hookRun{Cmd: "x"})
	fi, err := os.Stat(logf)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("log mode = %v, want 0600", fi.Mode().Perm())
	}
	if di, _ := os.Stat(filepath.Dir(logf)); di.Mode().Perm() != 0o700 {
		t.Errorf("log dir mode = %v, want 0700", di.Mode().Perm())
	}
}

func TestHookMeta(t *testing.T) {
	cases := []struct {
		name, in, ev, sess, tool string
	}{
		{"complete", `{"session_id":"s","hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"x"}}`, "PreToolUse", "s", "Bash"},
		{"empty", ``, "", "", ""},
		{"not an object", `[1,2]`, "", "", ""},
		{"garbage", `nope`, "", "", ""},
		{"cut inside a late value", `{"session_id":"s","hook_event_name":"PostToolUse","tool_name":"Read","tool_response":{"content":"aaaa`, "PostToolUse", "s", "Read"},
		{"cut before the tool name", `{"session_id":"s","hook_event_name":"Stop","tool_resp`, "Stop", "s", ""},
		{"nested keys are not top level", `{"tool_input":{"hook_event_name":"FAKE","tool_name":"FAKE"},"hook_event_name":"Stop"}`, "Stop", "", ""},
		{"non-string values", `{"hook_event_name":5,"session_id":null,"tool_name":"T"}`, "", "", "T"},
	}
	for _, c := range cases {
		ev, sess, tool := hookMeta([]byte(c.in))
		if ev != c.ev || sess != c.sess || tool != c.tool {
			t.Errorf("%s: got %q %q %q, want %q %q %q", c.name, ev, sess, tool, c.ev, c.sess, c.tool)
		}
	}
}

func TestRunRecordsMetaWhenHookIgnoresStdin(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	wrap(t, logf, `{"session_id":"quick","hook_event_name":"Stop"}`, `true`)
	r := readRuns(t, logf)[0]
	if r.Event != "Stop" || r.Session != "quick" {
		t.Errorf("a hook that never reads stdin lost its metadata: %+v", r)
	}
}

func TestRunRecordsMetaFromPayloadLargerThanTheCapture(t *testing.T) {
	logf := filepath.Join(t.TempDir(), "l.jsonl")
	in := `{"session_id":"big","hook_event_name":"PostToolUse","tool_name":"Read","tool_response":"` + strings.Repeat("z", 1<<20) + `"}`
	done := make(chan result, 1)
	go func() { done <- wrap(t, logf, in, `true`) }()
	select {
	case r := <-done:
		if r.code != 0 {
			t.Errorf("exit = %d", r.code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the wrapper hung on a hook that exited without reading 1 MB of stdin")
	}
	r := readRuns(t, logf)[0]
	if r.Event != "PostToolUse" || r.Session != "big" || r.Tool != "Read" {
		t.Errorf("meta = %+v", r)
	}
}

// asyncFlags maps each command hook, keyed as commands keys it, to its "async" setting.
func asyncFlags(t *testing.T, path string) map[string]bool {
	t.Helper()
	raw, _ := os.ReadFile(path)
	var s map[string]any
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for ev, gs := range s["hooks"].(map[string]any) {
		for i, g := range gs.([]any) {
			for j, h := range g.(map[string]any)["hooks"].([]any) {
				a, _ := h.(map[string]any)["async"].(bool)
				out[fmt.Sprintf("%s/%d/%d", ev, i, j)] = a
			}
		}
	}
	return out
}

func TestInstallRecordsAsyncAndUpgradesOlderWrappers(t *testing.T) {
	p := filepath.Join(t.TempDir(), "settings.json")
	os.WriteFile(p, []byte(`{"hooks":{"Stop":[{"hooks":[
	 {"type":"command","command":"/old/demurrage run -- 'a.sh'","async":true},
	 {"type":"command","command":"/old/demurrage run --sync -- 'b.sh'"},
	 {"type":"command","command":"/old/demurrage run --async -- 'c.sh'","async":true},
	 {"type":"command","command":"d.sh","async":true}]}]}}`), 0o644)
	if out, code := installRun(t, "install", p, "--apply"); code != 0 {
		t.Fatalf("code %d: %s", code, out)
	}
	got := commands(t, p)
	want := map[string]string{
		"Stop/0/0": wrapCmd("/old/demurrage", "async", "a.sh"),
		"Stop/0/1": wrapCmd("/old/demurrage", "sync", "b.sh"),
		"Stop/0/2": wrapCmd("/old/demurrage", "async", "c.sh"),
		"Stop/0/3": wrapCmd(builtBin, "async", "d.sh"),
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %q, want %q", k, got[k], w)
		}
	}
	if out, code := installRun(t, "uninstall", p, "--apply"); code != 0 {
		t.Fatalf("code %d: %s", code, out)
	}
	for k, c := range commands(t, p) {
		if strings.Contains(c, "demurrage") {
			t.Errorf("%s still wrapped: %q", k, c)
		}
	}
}

func TestRunRecordsModeFromTheWrapperFlag(t *testing.T) {
	for _, tc := range []struct{ flag, want string }{{"--async", "async"}, {"--sync", "sync"}, {"", ""}} {
		log := filepath.Join(t.TempDir(), "hooks.jsonl")
		args := []string{"run"}
		if tc.flag != "" {
			args = append(args, tc.flag)
		}
		cmd := exec.Command(builtBin, append(args, "--", "true")...)
		cmd.Env = append(os.Environ(), "DEMURRAGE_LOG="+log)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		raw, _ := os.ReadFile(log)
		var r hookRun
		if err := json.Unmarshal(raw, &r); err != nil || r.Mode != tc.want {
			t.Errorf("flag %q: mode %q, err %v", tc.flag, r.Mode, err)
		}
	}
}
