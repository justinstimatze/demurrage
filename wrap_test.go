package main

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRedactCmd(t *testing.T) {
	cases := map[string]string{
		"API_TOKEN=abc123 ./hook run":         "API_TOKEN=<redacted> ./hook run",
		"A=1 B=two python3 /x/y.py stop":      "A=<redacted> B=<redacted> python3 /x/y.py stop",
		"/bin/hook --flag value":              "/bin/hook --flag value",
		"bash -c 'X=secret cmd' # trailing":   "bash -c 'X=<redacted> cmd' # trailing",
		"cmd --url=https://example.com/a?b=c": "cmd --url=https://example.com/a?b=c",
	}
	for in, want := range cases {
		if got := redactCmd(in); got != want {
			t.Errorf("redactCmd(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestShellQuoteRoundTrip(t *testing.T) {
	for _, c := range []string{"plain", "with space", "it's quoted", `a "b" $c`, "x\ny"} {
		got, ok := shUnquote(shQuote(c))
		if !ok || got != c {
			t.Errorf("round trip of %q gave %q, ok=%v", c, got, ok)
		}
	}
}

func TestHookKeyUnwrapsInstalled(t *testing.T) {
	plain := hookKey("Stop", "python3 /a/slow_hook.py stop")
	wrapped := hookKey("Stop", "/home/u/go/bin/demurrage run -- "+shQuote("python3 /a/slow_hook.py stop"))
	if plain == "" || plain != wrapped {
		t.Errorf("wrapped key %q != plain key %q", wrapped, plain)
	}
}

func TestRedactCmdSecretFlags(t *testing.T) {
	for in, want := range map[string]string{
		"API_TOKEN=abc ./hook":                       "API_TOKEN=<redacted> ./hook",
		"./hook --token abc --verbose":               "./hook --token <redacted> --verbose",
		"./hook --api-key=abc":                       "./hook --api-key=<redacted>",
		"./hook -password 'a b' x":                   "./hook -password <redacted> x",
		"./hook --client_secret \"s\"":               "./hook --client_secret <redacted>",
		`curl -H 'Authorization: Bearer abc' u`:      `curl -H 'Authorization: <redacted>' u`,
		`./hook bearer abc`:                          `./hook bearer <redacted>`,
		"./hook --author bob --keyword k --monkey m": "./hook --author bob --keyword k --monkey m",
		"python3 /a/slow_hook.py stop":               "python3 /a/slow_hook.py stop",
	} {
		if got := redactCmd(in); got != want {
			t.Errorf("redactCmd(%q) = %q, want %q", in, got, want)
		}
	}
}

// awkward are hook commands whose quoting a wrapper must carry through unchanged.
var awkward = []string{
	"plain.sh", "it's quoted", `a "b" $c`, "x\ny", "echo hi # trailing comment", `printf '%s\n' "$(date)"`,
	`back\slash`, "a && b || c; d", "''", `'\''`,
}

func TestWrapperRoundTripsEveryQuoting(t *testing.T) {
	for _, exe := range []string{"/usr/bin/demurrage", "/home/u/My Tools/demurrage", "/o'dd/demurrage"} {
		for _, c := range awkward {
			w, ok := splitWrapper(wrapCmd(exe, "sync", c))
			if !ok || w.orig != c || w.exe != exe || w.mode != "sync" || w.legacy {
				t.Errorf("exe %q cmd %q: got %+v ok %v", exe, c, w, ok)
			}
		}
	}
}

func TestSplitWrapperRefusesLookalikes(t *testing.T) {
	for _, c := range []string{
		"x/demurrage run -- 'a' 'b'",
		"x/demurrage run -- 'a'; rm -rf y",
		"cd /p && x/demurrage run -- 'a'",
		"if [ -x '/d' ]; then '/d' run --sync -- 'a'; else eval 'b'; fi",
		"if [ -x '/d' ]; then '/e' run --sync -- 'a'; else eval 'a'; fi",
		"if [ -x '/d' ]; then '/d' run --sync -- 'a'; else eval 'a'; fi; rm x",
	} {
		if w, ok := splitWrapper(c); ok {
			t.Errorf("%q read as a wrapper: %+v", c, w)
		}
	}
	if w, ok := splitWrapper("/old/demurrage run --sync -- 'a.sh'"); !ok || !w.legacy || w.orig != "a.sh" {
		t.Errorf("legacy form: %+v %v", w, ok)
	}
}

// TestWrapperRunsFromASpacedPathAndFallsBack runs the wrapper text the way Claude Code does.
func TestWrapperRunsFromASpacedPathAndFallsBack(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "My Tools")
	os.MkdirAll(dir, 0o755)
	exe := filepath.Join(dir, "demurrage")
	b, err := os.ReadFile(builtBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, b, 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	sh := func(c string) (string, int) {
		cmd := exec.Command("sh", "-c", c)
		cmd.Env = append(os.Environ(), "DEMURRAGE_LOG="+log)
		cmd.Stdin = strings.NewReader(`{"hook_event_name":"PreToolUse"}`)
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	hook := "echo blocked >&2; exit 2 # deny"
	if out, code := sh(wrapCmd(exe, "sync", hook)); code != 2 || !strings.Contains(out, "blocked") {
		t.Errorf("spaced path: %d %q", code, out)
	}
	if raw, _ := os.ReadFile(log); !strings.Contains(string(raw), `"exit":2`) {
		t.Errorf("the run wasn't logged: %s", raw)
	}
	os.Remove(exe)
	if out, code := sh(wrapCmd(exe, "sync", hook)); code != 2 || !strings.Contains(out, "blocked") {
		t.Errorf("with the binary gone the hook must still run and block: %d %q", code, out)
	}
}

func TestInstallWritesThroughASymlinkAndKeepsTheMode(t *testing.T) {
	d := t.TempDir()
	real := filepath.Join(d, "dotfiles", "settings.json")
	os.MkdirAll(filepath.Dir(real), 0o755)
	os.WriteFile(real, []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"a.sh"}]}]}}`), 0o644)
	link := filepath.Join(d, "settings.json")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if out, code := installRun(t, "install", link, "--apply"); code != 0 {
		t.Fatalf("%d %s", code, out)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the symlink was replaced by a file: %v %v", fi.Mode(), err)
	}
	if fi, _ := os.Stat(real); fi.Mode().Perm() != 0o644 {
		t.Errorf("mode %v, want 0644", fi.Mode().Perm())
	}
	if c := commands(t, real)["Stop/0/0"]; !strings.Contains(c, "run --sync -- 'a.sh'") {
		t.Errorf("target not wrapped: %q", c)
	}
}

func TestInstallAbortsWhenTheFileChangesUnderIt(t *testing.T) {
	p := filepath.Join(t.TempDir(), "settings.json")
	orig := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"a.sh"}]}]}}`
	os.WriteFile(p, []byte(orig), 0o600)
	edited := `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"b.sh"}]}]},"model":"x"}`
	beforeRename = func() { os.WriteFile(p, []byte(edited), 0o600) }
	defer func() { beforeRename = func() {} }()
	if code := installFile(p, p+".pre-demurrage", "/x/demurrage", false, true); code == 0 {
		t.Error("install must fail when the file changed under it")
	}
	if b, _ := os.ReadFile(p); string(b) != edited {
		t.Errorf("the concurrent edit was overwritten: %s", b)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(p), ".settings.json.demurrage-*")); len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

func TestRedactCmdAuditShapes(t *testing.T) {
	for in, want := range map[string]string{
		`curl 'https://x.io/v1?api_key=abc123&page=2'`:   `curl 'https://x.io/v1?api_key=<redacted>&page=<redacted>'`,
		`curl "https://x.io/?q=a&access-token=t0k#f"`:    `curl "https://x.io/?q=a&access-token=<redacted>#f"`,
		`mysql -u root -phunter2 db < x.sql`:             `mysql -u root -p<redacted> db < x.sql`,
		`ssh -p2222 host`:                                `ssh -p2222 host`,
		`mkdir -p /a/b && mysqldump -proot db`:           `mkdir -p /a/b && mysqldump -p<redacted> db`,
		`API_TOKEN="a b c" ./hook`:                       `API_TOKEN=<redacted> ./hook`,
		`X='s3cret'; ./hook`:                             `X=<redacted>; ./hook`,
		`A=1;./hook`:                                     `A=<redacted>;./hook`,
		`curl -H 'Authorization: Basic dXNlcjpwdw==' u`:  `curl -H 'Authorization: <redacted>' u`,
		`curl -H "Authorization: token ghx" u`:           `curl -H "Authorization: <redacted>" u`,
		`curl -H 'x-api-key: abc123' u`:                  `curl -H 'x-api-key: <redacted>' u`,
		`curl -H 'X-Auth-Token: abc' u`:                  `curl -H 'X-Auth-Token: <redacted>' u`,
		`curl https://bob:hunter2@example.com/x`:         `curl https://<redacted>@example.com/x`,
		`curl -u bob:hunter2 u`:                          `curl -u bob:<redacted> u`,
		`curl --user=bob:hunter2 u`:                      `curl --user=bob:<redacted> u`,
		`./hook --pw hunter2`:                            `./hook --pw <redacted>`,
		`./hook --passphrase hunter2`:                    `./hook --passphrase <redacted>`,
		`./hook --pass hunter2 --passthrough yes`:        `./hook --pass <redacted> --passthrough yes`,
		`./hook sk-ant-api03-abcdefghijklmnop`:           `./hook <redacted>`,
		`./hook ghp_abcdefghijklmnopqrstuvwxyz0123`:      `./hook <redacted>`,
		`./hook github_pat_11ABCDEFG0123456789_abcdefgh`: `./hook <redacted>`,
		`./hook glpat-abcdefghijklmnopqrst`:              `./hook <redacted>`,
		`./hook xoxb-1234567890-abcdefghij`:              `./hook <redacted>`,
		`./hook AKIAIOSFODNN7EXAMPLE`:                    `./hook <redacted>`,
		`./hook sk-proj-abcdefghijklmnopqrstuv`:          `./hook <redacted>`,
		`python3 /a/task-runner.py --mask-key-names`:     `python3 /a/task-runner.py --mask-key-names`,
		`git -c core.sshCommand=ssh log`:                 `git -c core.sshCommand=ssh log`,
	} {
		if got := redactCmd(in); got != want {
			t.Errorf("redactCmd(%q)\n got %q\nwant %q", in, got, want)
		}
	}
}

func TestHookKeyRedacts(t *testing.T) {
	if k := hookKey("Stop", "/x/hook.sh --token abc123"); strings.Contains(k, "abc123") {
		t.Errorf("a transcript-derived name kept the secret: %q", k)
	}
}

func TestRunKeepsTheHookExitWhenStdoutIsClosed(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	cmd := exec.Command(builtBin, "run", "--sync", "--", "echo hi; sleep 0.1; echo more; exit 3")
	cmd.Env = append(os.Environ(), "DEMURRAGE_LOG="+log)
	cmd.Stdout = w
	cmd.Run()
	w.Close()
	if code := cmd.ProcessState.ExitCode(); code != 3 {
		t.Errorf("exit %d, want the hook's 3 (141 is a SIGPIPE death)", code)
	}
	if raw, _ := os.ReadFile(log); !strings.Contains(string(raw), `"exit":3`) {
		t.Errorf("the run wasn't logged: %s", raw)
	}
}

func TestRunUsesTheShellClaudeCodeWould(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for _, tc := range []struct{ shell, want string }{{sh, sh}, {"/usr/bin/fish", "bash"}} {
		cmd := exec.Command(builtBin, "run", "--sync", "--", "echo $0")
		cmd.Env = append(os.Environ(), "SHELL="+tc.shell, "DEMURRAGE_LOG="+filepath.Join(t.TempDir(), "l"))
		out, err := cmd.Output()
		if err != nil || !strings.HasSuffix(strings.TrimSpace(string(out)), tc.want) {
			t.Errorf("SHELL=%s: hook ran under %q, want %s (%v)", tc.shell, out, tc.want, err)
		}
	}
}

func TestRunWithoutHomeNeitherLogsNorGatesFromTheWorkingDirectory(t *testing.T) {
	proj := t.TempDir()
	planted := filepath.Join(proj, ".local", "state", "demurrage", "select")
	os.MkdirAll(planted, 0o755)
	os.WriteFile(filepath.Join(planted, "global.json"), []byte(`{"rules":[{"match":"*","action":"off"}]}`), 0o644)
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HOME=") && !strings.HasPrefix(kv, "DEMURRAGE_") {
			env = append(env, kv)
		}
	}
	cmd := exec.Command(builtBin, "run", "--sync", "--", "echo ran")
	cmd.Dir = proj
	cmd.Env = env
	cmd.Stdin = strings.NewReader(`{"hook_event_name":"Stop","session_id":"s","cwd":"` + proj + `"}`)
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "ran" {
		t.Errorf("a rule under the working directory must not switch the hook off: %q %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(proj, ".local", "state", "demurrage", "hooks.jsonl")); err == nil {
		t.Error("the log must not be written under the working directory")
	}
	sel := exec.Command(builtBin, "select", "off", "x.sh", "--global", "--force")
	sel.Dir, sel.Env = proj, env
	if b, err := sel.CombinedOutput(); err == nil {
		t.Errorf("select must refuse without a home directory: %s", b)
	}
}

func TestRunFallsBackToBinShWhenTheShellWontStart(t *testing.T) {
	bogus := filepath.Join(t.TempDir(), "bash") // exists, so hookShell picks it, but can't be executed
	os.WriteFile(bogus, []byte("not a program"), 0o644)
	cmd := exec.Command(builtBin, "run", "--sync", "--", "echo ok; exit 2")
	cmd.Env = append(os.Environ(), "SHELL="+bogus, "DEMURRAGE_LOG="+filepath.Join(t.TempDir(), "l"))
	out, err := cmd.Output()
	if strings.TrimSpace(string(out)) != "ok" || cmd.ProcessState.ExitCode() != 2 {
		t.Errorf("out %q exit %d err %v: a block must survive a shell that won't start", out, cmd.ProcessState.ExitCode(), err)
	}
}

func TestRunNotesStdinThatArrivedTooLateForTheGate(t *testing.T) {
	log := filepath.Join(t.TempDir(), "l")
	cmd := exec.Command(builtBin, "run", "--sync", "--", "cat > /dev/null")
	cmd.Env = append(os.Environ(), "DEMURRAGE_LOG="+log)
	pr, pw := io.Pipe()
	cmd.Stdin = pr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(600 * time.Millisecond)
	pw.Write([]byte(`{"hook_event_name":"Stop","session_id":"s"}`))
	pw.Close()
	cmd.Wait()
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "stdin arrived after") {
		t.Errorf("log %s", b)
	}
}
