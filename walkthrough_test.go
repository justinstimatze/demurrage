package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestFreshHomeWalkthrough drives the README's steps in order from an empty HOME, the way a new
// user meets the tool: the report, install with and without --apply, one wrapped run, the hooks
// JSON, select list and uninstall. Every step must exit 0 and none may print a raw file error.
func TestFreshHomeWalkthrough(t *testing.T) {
	home := t.TempDir()
	settings := filepath.Join(home, ".claude", "settings.json")
	env := append(filterEnv(os.Environ(), "DEMURRAGE_LOG"), "HOME="+home)
	step := func(stdin string, args ...string) string {
		t.Helper()
		c := exec.Command(builtBin, args...)
		c.Env, c.Dir = env, home
		c.Stdin = strings.NewReader(stdin)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("demurrage %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		for _, bad := range []string{"panic", "no such file", "goroutine"} {
			if strings.Contains(string(out), bad) {
				t.Errorf("demurrage %s printed %q:\n%s", strings.Join(args, " "), bad, out)
			}
		}
		return string(out)
	}

	// Nothing exists yet.
	if err := os.MkdirAll(filepath.Join(home, ".claude", "projects", "-work-x"), 0o755); err != nil {
		t.Fatal(err)
	}
	step("", "-days", "1")
	if out := step("", "install"); !strings.Contains(out, "not found, no user hooks to wrap") {
		t.Errorf("install with no settings.json:\n%s", out)
	}
	if out := step("", "select", "list", "--session", "s1"); !strings.Contains(out, `"hooks": []`) {
		t.Errorf("select list with no settings.json:\n%s", out)
	}

	// One hook and one transcript that saw it.
	orig := `{"hooks":{"UserPromptSubmit":[{"hooks":[{"type":"command","command":"echo remember-the-plan"}]}]}}`
	if err := os.WriteFile(settings, []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	rec := func(m map[string]any) string { m["timestamp"] = ts; return jl(t, m) }
	transcript := strings.Join([]string{
		rec(map[string]any{"type": "attachment", "attachment": map[string]any{"type": "hook_success", "hookEvent": "UserPromptSubmit",
			"command": "echo remember-the-plan", "stdout": "remember-the-plan\n", "durationMs": 12}}),
		rec(map[string]any{"type": "assistant", "message": map[string]any{"id": "m1", "usage": map[string]any{
			"input_tokens": 10, "cache_creation_input_tokens": 100, "cache_read_input_tokens": 0, "output_tokens": 5}}}),
	}, "\n") + "\n"
	if err := os.WriteFile(filepath.Join(home, ".claude", "projects", "-work-x", "s1.jsonl"), []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := step("", "-days", "1"); !strings.Contains(out, "UserPromptSubmit | echo remember-the-plan") {
		t.Errorf("report misses the hook:\n%s", out)
	}

	if out := step("", "install"); !strings.Contains(out, "1 command hooks to wrap") || !strings.Contains(out, "dry run") {
		t.Errorf("install dry run:\n%s", out)
	}
	if b, _ := os.ReadFile(settings); string(b) != orig {
		t.Fatalf("dry run wrote settings.json:\n%s", b)
	}
	step("", "install", "--apply")
	wrapped := commands(t, settings)["UserPromptSubmit/0/0"]
	if !strings.Contains(wrapped, " run --sync -- ") {
		t.Fatalf("not wrapped: %q", wrapped)
	}

	// Claude Code runs the wrapped command through a shell with the event on stdin.
	c := exec.Command("sh", "-c", wrapped)
	c.Env, c.Dir = env, home
	c.Stdin = strings.NewReader(`{"hook_event_name":"UserPromptSubmit","session_id":"s1"}`)
	if out, err := c.CombinedOutput(); err != nil || string(out) != "remember-the-plan\n" {
		t.Fatalf("wrapped run: %v %q", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, ".local", "state", "demurrage", "hooks.jsonl")); err != nil {
		t.Fatalf("no log at the default path: %v", err)
	}

	var rep struct {
		Runs  int `json:"runs"`
		Hooks []struct {
			Hook string `json:"hook"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte(step("", "hooks", "-days", "1")), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Runs != 1 || len(rep.Hooks) != 1 {
		t.Errorf("hooks JSON = %+v", rep)
	}
	if out := step("", "select", "list", "--session", "s1"); !strings.Contains(out, `"Wrapped": true`) {
		t.Errorf("select list after install:\n%s", out)
	}

	step("", "uninstall", "--apply")
	if got := commands(t, settings)["UserPromptSubmit/0/0"]; got != "echo remember-the-plan" {
		t.Errorf("uninstall left %q", got)
	}
}
