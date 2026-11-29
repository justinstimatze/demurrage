package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestHashTextTrimsWhitespace(t *testing.T) {
	if hashText("  abc\n") != hashText("abc") {
		t.Error("hash must ignore surrounding whitespace so wrapper and transcript hashes agree")
	}
	if hashText("abc") == hashText("abd") {
		t.Error("different text hashed the same")
	}
}

func TestHookKey(t *testing.T) {
	cases := []struct{ event, cmd, want string }{
		{"Stop", "", ""},
		{"Stop", "command hook 3", ""},
		{"Stop", "command hook 12", ""},
		{"Stop", "python3 /a/b/slow_hook.py stop", "Stop | slow_hook.py stop"},
		{"Stop", "/x/tool/bin/hook hook", "Stop | tool/hook hook"},
		{"Stop", "/x/thing/bin/run go", "Stop | thing/run go"},
		{"PreToolUse", "bash /a/gates/bash-footguns.sh", "PreToolUse | bash-footguns.sh"},
		{"PreToolUse", "/usr/local/bin/tool --flag x", "PreToolUse | tool --flag x"},
		{"SessionStart", "~/bin/tool sub", "SessionStart | tool sub"},
		{"Stop", "plugin:foo:bar", "Stop | plugin:foo:bar"},
		{"Stop", "/home/u/go/bin/demurrage run -- 'python3 /a/slow_hook.py stop'", "Stop | slow_hook.py stop"},
		{"Stop", "/home/u/go/bin/demurrage run -- '/x/tool/bin/hook hook'", "Stop | tool/hook hook"},
	}
	for _, c := range cases {
		if got := hookKey(c.event, c.cmd); got != c.want {
			t.Errorf("hookKey(%q, %q) = %q, want %q", c.event, c.cmd, got, c.want)
		}
	}
}

func TestHookKeyWrappedMatchesPlain(t *testing.T) {
	for _, c := range []string{"echo it's", "python3 /a/x.py --opt 'two words'", "/p/q/bin/hook hook"} {
		wrapped := "/home/u/bin/demurrage run -- " + shQuote(c)
		if hookKey("Stop", c) != hookKey("Stop", wrapped) {
			t.Errorf("wrapping changed the key of %q: %q vs %q", c, hookKey("Stop", c), hookKey("Stop", wrapped))
		}
	}
}

func TestJSONContext(t *testing.T) {
	cases := map[string]string{
		`{"hookSpecificOutput":{"additionalContext":"hello"}}`:       "hello",
		"  {\"hookSpecificOutput\":{\"additionalContext\":\"x\"}}\n": "x",
		`{"hookSpecificOutput":{}}`:                                  "",
		`{"decision":"block"}`:                                       "",
		`not json`:                                                   "",
		`{broken`:                                                    "",
		``:                                                           "",
	}
	for in, want := range cases {
		if got := jsonContext(in); got != want {
			t.Errorf("jsonContext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInjectedText(t *testing.T) {
	cases := []struct {
		name string
		a    attachment
		want string
	}{
		{"plain stdout on prompt submit", attachment{Type: "hook_success", HookEvent: "UserPromptSubmit", Stdout: "  hi there \n"}, "hi there"},
		{"plain stdout on session start", attachment{Type: "hook_success", HookEvent: "SessionStart", Stdout: "boot"}, "boot"},
		{"plain stdout on Stop is not context", attachment{Type: "hook_success", HookEvent: "Stop", Stdout: "noise"}, ""},
		{"plain stdout on PreToolUse is not context", attachment{Type: "hook_success", HookEvent: "PreToolUse", Stdout: "noise"}, ""},
		{"json stdout is counted via additional_context", attachment{Type: "hook_success", HookEvent: "UserPromptSubmit", Stdout: `{"a":1}`}, ""},
		{"empty stdout", attachment{Type: "hook_success", HookEvent: "UserPromptSubmit", Stdout: " \n"}, ""},
		{"additional context array", attachment{Type: "hook_additional_context", Content: []byte(`["a","b"]`)}, "a\nb"},
		{"additional context string", attachment{Type: "hook_additional_context", Content: []byte(`"just one"`)}, "just one"},
		{"system message", attachment{Type: "hook_system_message", Content: []byte(`["m"]`)}, "m"},
		{"async response", attachment{Type: "async_hook_response", Content: []byte(`["z"]`)}, "z"},
		{"bad content", attachment{Type: "hook_additional_context", Content: []byte(`{"x":1}`)}, ""},
		{"unrelated type", attachment{Type: "todo_reminder", Content: []byte(`["a"]`)}, ""},
	}
	for _, c := range cases {
		a := c.a
		if got := injectedText(&a); got != c.want {
			t.Errorf("%s: injectedText = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestLabelHidesTextByDefault(t *testing.T) {
	old := showLabels
	t.Cleanup(func() { showLabels = old })

	showLabels = false
	got := label("UserPromptSubmit", "SECRETNOTE: the user's private memory")
	if !regexp.MustCompile(`^UserPromptSubmit \| unnamed [0-9a-f]{4}$`).MatchString(got) {
		t.Errorf("default label = %q", got)
	}
	if strings.Contains(got, "SECRET") {
		t.Error("default label leaked hook text")
	}
	first, again := label("X", "same text"), label("X", "same text")
	if first != again || label("X", "one") == label("X", "two") {
		t.Error("unnamed labels must be stable per text and differ across texts")
	}

	showLabels = true
	cases := map[string]string{
		"[Turn estimate 12: more":            "UserPromptSubmit | Turn estimate N",
		"first line\nsecond":                 "UserPromptSubmit | first line",
		`"quoted start (rest)`:               "UserPromptSubmit | quoted start",
		strings.Repeat("a", 80):              "UserPromptSubmit | " + strings.Repeat("a", 48),
		"  spaced  ":                         "UserPromptSubmit | spaced",
		"has 3 numbers 44 and 555 in a row ": "UserPromptSubmit | has N numbers N and N in a row",
	}
	for in, want := range cases {
		if got := label("UserPromptSubmit", in); got != want {
			t.Errorf("label(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestUsagePricing(t *testing.T) {
	var u usage
	if u.writeX() != write1hX {
		t.Errorf("no breakdown should price at the 1h rate, got %v", u.writeX())
	}
	u.CacheWrite.M5 = 100
	if u.writeX() != write5mX {
		t.Errorf("all 5m = %v, want %v", u.writeX(), write5mX)
	}
	u.CacheWrite.M5, u.CacheWrite.H1 = 0, 100
	if u.writeX() != write1hX {
		t.Errorf("all 1h = %v, want %v", u.writeX(), write1hX)
	}
	u.CacheWrite.M5, u.CacheWrite.H1 = 50, 50
	if got, want := u.writeX(), (write5mX+write1hX)/2; got != want {
		t.Errorf("even split = %v, want %v", got, want)
	}
	u.CacheWrite.M5, u.CacheWrite.H1 = 300, 100
	if got, want := u.writeX(), (3*write5mX+write1hX)/4; got != want {
		t.Errorf("3:1 split = %v, want %v", got, want)
	}
}

func TestUsageMissed(t *testing.T) {
	cases := []struct {
		create, read int64
		want         bool
	}{{0, 0, false}, {10, 10, false}, {11, 10, true}, {5000, 100, true}, {10, 5000, false}}
	for _, c := range cases {
		u := usage{CacheCreate: c.create, CacheRead: c.read}
		if u.missed() != c.want {
			t.Errorf("create %d read %d: missed = %v", c.create, c.read, u.missed())
		}
	}
}

func TestHuman(t *testing.T) {
	cases := map[int64]string{0: "0", 999: "999", 1000: "1k", 1499: "1k", 1500: "2k", 999_999: "1000k", 1_000_000: "1.0M", 255_500_000: "255.5M"}
	for n, want := range cases {
		if got := human(n); got != want {
			t.Errorf("human(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestFirstExecutableAndMarkers(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncurl https://api.anthropic.com/v1/messages\nclaude -p hi\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, cmd := range []string{script + " arg", "FOO=bar " + script, "env " + script, "timeout 5 " + script, "'" + script + "'"} {
		if got := firstExecutable(cmd); got != script {
			t.Errorf("firstExecutable(%q) = %q, want %q", cmd, got, script)
		}
	}
	for _, cmd := range []string{wrapCmd("/x/demurrage", "sync", script+" arg"), "/x/demurrage run --sync -- " + shQuote(script)} {
		if got := firstExecutable(cmd); got != script {
			t.Errorf("a wrapped hook must be scanned, not the wrapper: firstExecutable(%q) = %q", cmd, got)
		}
	}
	if got := firstExecutable("/no/such/file x"); got != "" {
		t.Errorf("missing file gave %q", got)
	}
	if got := firstExecutable(dir); got != "" {
		t.Errorf("a directory is not an executable, got %q", got)
	}
	if got := firstExecutable(""); got != "" {
		t.Errorf("empty command gave %q", got)
	}
	hits := markersIn(script)
	want := map[string]bool{"api.anthropic.com": true, "/v1/messages": true, "claude -p": true}
	if len(hits) != len(want) {
		t.Errorf("markers = %v", hits)
	}
	for _, h := range hits {
		if !want[h] {
			t.Errorf("unexpected marker %q", h)
		}
	}
	clean := filepath.Join(dir, "clean.sh")
	os.WriteFile(clean, []byte("echo hi\n"), 0o755)
	if got := markersIn(clean); len(got) != 0 {
		t.Errorf("clean script flagged: %v", got)
	}
	if got := markersIn(filepath.Join(dir, "missing")); got != nil {
		t.Errorf("missing file flagged: %v", got)
	}
}

func TestScanCommands(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	caller := filepath.Join(home, "caller.sh")
	quiet := filepath.Join(home, "quiet.sh")
	os.WriteFile(caller, []byte("curl api.anthropic.com\n"), 0o755)
	os.WriteFile(quiet, []byte("true\n"), 0o755)
	settings := fmt.Sprintf(`{"hooks":{"Stop":[{"hooks":[
		{"type":"command","command":%q},
		{"type":"command","command":%q},
		{"type":"command","command":%q},
		{"type":"prompt","prompt":"judge it"}]}]}}`, caller, quiet, caller)
	os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(settings), 0o644)

	out := capture(t, func() { scanCommands(home) })
	if strings.Count(out, caller) != 1 {
		t.Errorf("a binary listed twice or not at all:\n%s", out)
	}
	if strings.Contains(out, quiet) {
		t.Errorf("a binary with no model marker was listed:\n%s", out)
	}
	if !strings.Contains(out, "api.anthropic.com") || !strings.Contains(out, "runs a model by design (type prompt)") {
		t.Errorf("missing expected lines:\n%s", out)
	}
	if !strings.Contains(out, "does not") && !strings.Contains(out, "not that every run calls it") {
		t.Errorf("caveat missing:\n%s", out)
	}

	empty := t.TempDir()
	out = capture(t, func() { scanCommands(empty) })
	if !strings.Contains(out, "no ~/.claude/settings.json") {
		t.Errorf("missing settings not reported:\n%s", out)
	}
}

func TestBuildVersion(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })
	version = "v1.2.3-4-gabc"
	if got := buildVersion(); got != "v1.2.3-4-gabc" {
		t.Errorf("ldflags value ignored: %q", got)
	}
	version = "dev"
	if got := buildVersion(); got == "" {
		t.Error("empty version")
	}
}

func TestVersionFlag(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "demurrage")
	build := exec.Command("go", "build", "-ldflags", "-X main.version=v9.9.9", "-o", bin, ".")
	build.Env = append(os.Environ(), "HOME="+realHome) // the build cache lives under the real HOME
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, arg := range []string{"-version", "version"} {
		if out, err := exec.Command(bin, arg).Output(); err != nil || string(out) != "demurrage v9.9.9\n" {
			t.Errorf("%s: out %q err %v", arg, out, err)
		}
	}
}

func TestHookKeyDropsLeadingEnvAssignments(t *testing.T) {
	got := hookKey("UserPromptSubmit", "NOTES_BIN=<redacted> /home/u/src/notes/bin/notes-agent notes-hook")
	if got != "UserPromptSubmit | notes-agent notes-hook" {
		t.Errorf("got %q", got)
	}
	if got := hookKey("Stop", "A=1 B=2 python3 /x/y.py stop"); got != "Stop | y.py stop" {
		t.Errorf("got %q", got)
	}
	if got := hookKey("Stop", "FOO=bar"); got != "Stop | FOO=<redacted>" {
		t.Errorf("a command that is only an assignment keeps its name, with the value redacted: %q", got)
	}
}
