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

const (
	localSettings  = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"python3 /a/local.py"}]}]}}`
	sharedSettings = `{"hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"python3 /a/shared.py"},{"type":"command","command":"/a/other.sh"}]}]}}`
)

type projEnv struct {
	home, repo, sub, local, shared, user string
	env                                  []string
}

func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@example.com", "-c", "user.name=t", "-c", "commit.gpgsign=false"}, args...)...)
	c.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// newProjEnv builds a temp HOME with a repo that commits .claude/settings.json and leaves
// .claude/settings.local.json untracked, and a transcript whose first record ran in a subdirectory.
func newProjEnv(t *testing.T) projEnv {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	home := t.TempDir()
	p := projEnv{home: home, repo: filepath.Join(home, "work", "proj")}
	p.sub = filepath.Join(p.repo, "sub")
	for _, d := range []string{filepath.Join(p.repo, ".claude"), p.sub} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	p.shared = filepath.Join(p.repo, ".claude", "settings.json")
	p.local = filepath.Join(p.repo, ".claude", "settings.local.json")
	os.WriteFile(p.shared, []byte(sharedSettings), 0o644)
	os.WriteFile(p.local, []byte(localSettings), 0o644)
	gitIn(t, p.repo, "init", "-q")
	gitIn(t, p.repo, "add", ".claude/settings.json")
	gitIn(t, p.repo, "commit", "-q", "-m", "x")
	tdir := filepath.Join(home, ".claude", "projects", "-work-proj")
	os.MkdirAll(tdir, 0o755)
	os.WriteFile(filepath.Join(tdir, "s.jsonl"), []byte(jl(t, map[string]any{"type": "summary"})+"\n"+jl(t, map[string]any{"cwd": p.sub, "type": "user"})+"\n"), 0o644)
	p.user = filepath.Join(home, ".claude", "settings.json")
	os.WriteFile(p.user, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"python3 /a/user.py"}]}]}}`), 0o644)
	p.env = append(os.Environ(), "HOME="+home)
	return p
}

func (p projEnv) run(t *testing.T, args ...string) (string, int) {
	t.Helper()
	c := exec.Command(builtBin, args...)
	c.Env = p.env
	var o bytes.Buffer
	c.Stdout, c.Stderr = &o, &o
	err := c.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	}
	return o.String(), code
}

func TestProjectSettingsClassifiesByGit(t *testing.T) {
	p := newProjEnv(t)
	got := projectSettingsIn(p.home, filepath.Join(p.home, ".claude", "projects"), time.Hour)
	want := map[string]string{p.local: gitUntracked, p.shared: gitTracked}
	if len(got) != 2 {
		t.Fatalf("got %+v", got)
	}
	for _, g := range got {
		if want[g.Path] != g.Git {
			t.Errorf("%s: %s, want %s", g.Path, g.Git, want[g.Path])
		}
	}
	if gitState(filepath.Join(p.user)) != gitNone {
		t.Errorf("a file outside a repo should be %q", gitNone)
	}
	// A transcript older than maxAge finds nothing.
	old := time.Now().Add(-48 * time.Hour)
	os.Chtimes(filepath.Join(p.home, ".claude", "projects", "-work-proj", "s.jsonl"), old, old)
	if got := projectSettingsIn(p.home, filepath.Join(p.home, ".claude", "projects"), time.Hour); len(got) != 0 {
		t.Errorf("an old transcript still found %+v", got)
	}
}

func TestInstallWrapsOnlyUntrackedProjectFiles(t *testing.T) {
	p := newProjEnv(t)
	sharedBefore, _ := os.ReadFile(p.shared)
	userBefore, _ := os.ReadFile(p.user)
	localBefore, _ := os.ReadFile(p.local)

	out, code := p.run(t, "install")
	if code != 0 || !strings.Contains(out, p.local+": 1 command hooks to wrap") || !strings.Contains(out, p.shared+": 2 command hooks, tracked, left alone") || !strings.Contains(out, "dry run") {
		t.Fatalf("dry run: code %d\n%s", code, out)
	}
	if b, _ := os.ReadFile(p.local); !bytes.Equal(b, localBefore) {
		t.Error("a dry run changed the local file")
	}
	if _, err := os.Stat(projectBackup(p.home, p.local)); err == nil {
		t.Error("a dry run wrote a backup")
	}

	if out, code := p.run(t, "install", "--apply"); code != 0 {
		t.Fatalf("apply: %d\n%s", code, out)
	}
	if got := commands(t, p.local)["Stop/0/0"]; !strings.Contains(got, " run --sync -- 'python3 /a/local.py'") {
		t.Errorf("local hook not wrapped: %s", got)
	}
	if got := commands(t, p.user)["Stop/0/0"]; !strings.Contains(got, " run --sync -- ") {
		t.Errorf("user hook not wrapped: %s", got)
	}
	if b, _ := os.ReadFile(projectBackup(p.home, p.local)); !bytes.Equal(b, localBefore) {
		t.Error("local backup missing or different")
	}
	if _, err := os.Stat(p.local + ".pre-demurrage"); err == nil {
		t.Error("a project file's backup must not land in the project, where git add would find it")
	}
	if b, _ := os.ReadFile(strings.TrimSuffix(projectBackup(p.home, p.local), ".json") + ".path"); strings.TrimSpace(string(b)) != p.local {
		t.Errorf("backup sidecar names %q", b)
	}
	if b, _ := os.ReadFile(p.user + ".pre-demurrage"); !bytes.Equal(b, userBefore) {
		t.Error("user backup missing or different")
	}
	if b, _ := os.ReadFile(p.shared); !bytes.Equal(b, sharedBefore) {
		t.Error("the tracked file changed")
	}
	if _, err := os.Stat(p.shared + ".pre-demurrage"); err == nil {
		t.Error("the tracked file got a backup")
	}

	if out, code := p.run(t, "uninstall", "--apply"); code != 0 {
		t.Fatalf("uninstall: %d\n%s", code, out)
	}
	if got := commands(t, p.local)["Stop/0/0"]; got != "python3 /a/local.py" {
		t.Errorf("local hook not restored: %s", got)
	}
	if b, _ := os.ReadFile(p.shared); !bytes.Equal(b, sharedBefore) {
		t.Error("uninstall changed the tracked file")
	}
}

func TestInstallUserOnlyAndSettingsLeaveProjectFilesAlone(t *testing.T) {
	p := newProjEnv(t)
	localBefore, _ := os.ReadFile(p.local)
	for _, args := range [][]string{{"install", "--apply", "--user-only"}, {"install", "--apply", "--settings", p.user}} {
		if out, code := p.run(t, args...); code != 0 {
			t.Fatalf("%v: %d\n%s", args, code, out)
		}
		if b, _ := os.ReadFile(p.local); !bytes.Equal(b, localBefore) {
			t.Errorf("%v touched the project file", args)
		}
	}
}

func TestSelectListShowsSourceAndWrapped(t *testing.T) {
	p := newProjEnv(t)
	if out, code := p.run(t, "install", "--apply"); code != 0 {
		t.Fatalf("%d\n%s", code, out)
	}
	env, _ := selectEnv(t)
	p.env = append(env, "HOME="+p.home)
	out, code := p.run(t, "select", "list", "--project", p.sub, "--settings", p.user)
	if code != 0 {
		t.Fatalf("%d\n%s", code, out)
	}
	var got struct {
		Hooks []struct {
			Hook, Source string
			Wrapped      bool
		}
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err, out)
	}
	want := map[string]struct {
		source  string
		wrapped bool
	}{
		"user.py":   {"user", true},
		"local.py":  {"project-local", true},
		"shared.py": {"project", false},
		"other.sh":  {"project", false},
	}
	if len(got.Hooks) != len(want) {
		t.Fatalf("rows: %s", out)
	}
	for _, h := range got.Hooks {
		if w := want[h.Hook]; h.Source != w.source || h.Wrapped != w.wrapped {
			t.Errorf("%s: source %q wrapped %v, want %+v", h.Hook, h.Source, h.Wrapped, w)
		}
	}
}

func TestSelectCheckFlagsRuleThatOnlyMatchesUnwrappedHooks(t *testing.T) {
	p := newProjEnv(t)
	env, _ := selectEnv(t)
	p.env = append(env, "HOME="+p.home)
	writeRules(t, globalFile(), rule{Match: "shared.py*", Action: "off"})
	out, code := p.run(t, "select", "check")
	if code == 0 || !strings.Contains(out, "not wrapped") {
		t.Errorf("code %d\n%s", code, out)
	}
}

func TestHooksReportListsUnwrappedHooksOfTrackedFiles(t *testing.T) {
	p := newProjEnv(t)
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	os.WriteFile(log, nil, 0o600)
	out, code := p.run(t, "hooks", "-log", log)
	if code != 0 {
		t.Fatalf("%d\n%s", code, out)
	}
	var got hooksOut
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err, out)
	}
	if len(got.Unwrapped) != 2 || got.Unwrapped[0].File != p.shared || got.Unwrapped[0].Event != "PreToolUse" {
		t.Errorf("unwrapped %+v", got.Unwrapped)
	}
}
