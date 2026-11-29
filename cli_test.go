package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// cli runs the built binary in a temp HOME and returns stdout, stderr and the exit code.
func cli(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	home := t.TempDir()
	cmd := exec.Command(builtBin, args...)
	cmd.Env = append(os.Environ(), "HOME="+home, "DEMURRAGE_LOG="+filepath.Join(home, "hooks.jsonl"))
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	cmd.Run()
	return out.String(), errb.String(), cmd.ProcessState.ExitCode()
}

func TestUnknownCommandIsAUsageError(t *testing.T) {
	out, errOut, code := cli(t, "bogus")
	if code != 2 || !strings.Contains(errOut, `unknown command "bogus"`) || !strings.Contains(errOut, "usage:") || out != "" {
		t.Errorf("code %d out %q err %q", code, out, errOut)
	}
}

func TestHelpAndVersionCommands(t *testing.T) {
	for _, a := range []string{"help", "-h", "--help"} {
		if out, _, code := cli(t, a); code != 0 || !strings.Contains(out, "demurrage install") || !strings.Contains(out, "Exit codes") {
			t.Errorf("%s: code %d out %q", a, code, out)
		}
	}
	if out, _, code := cli(t, "version"); code != 0 || !strings.HasPrefix(out, "demurrage ") {
		t.Errorf("version: %d %q", code, out)
	}
}

func TestSubcommandHelpNeverRunsAHook(t *testing.T) {
	for _, a := range [][]string{{"run", "-h"}, {"run", "--help"}, {"install", "-h"}, {"uninstall", "-h"}, {"hooks", "-h"}} {
		out, errOut, code := cli(t, a...)
		if code != 0 || !strings.Contains(out+errOut, "usage") {
			t.Errorf("%v: code %d out %q err %q", a, code, out, errOut)
		}
		if strings.Contains(out+errOut, "-log demurrage") {
			t.Errorf("%v: a backtick in a flag's help became its argument name: %s", a, out+errOut)
		}
	}
	if _, errOut, code := cli(t, "run", "-x"); code != 2 || !strings.Contains(errOut, "usage") {
		t.Errorf("run with an unknown flag: %d %q", code, errOut)
	}
	if _, errOut, code := cli(t, "install", "--aply"); code != 2 || !strings.Contains(errOut, "aply") {
		t.Errorf("install with a misspelled flag must not fall back to a dry run: %d %q", code, errOut)
	}
}

func TestReportTakesFractionalDays(t *testing.T) {
	if out, errOut, code := cli(t, "-days", "0.5"); code != 0 || !strings.Contains(out, "days: 0.5,") {
		t.Errorf("code %d err %q out %.300s", code, errOut, out)
	}
}

func TestEveryHelpExitsZero(t *testing.T) {
	for _, args := range [][]string{{"select", "-h"}, {"select", "check", "-h"}, {"mcp", "-h"}, {"select", "on", "-h"}} {
		cmd := exec.Command(builtBin, args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Errorf("%v: %v %s", args, err, out)
		}
		if args[1] == "on" && strings.Contains(string(out), "-force") {
			t.Errorf("select on doesn't take --force: %s", out)
		}
		if args[1] == "check" && strings.TrimSpace(string(out)) == "ok" {
			t.Error("select check -h ran the check")
		}
	}
}

func TestHooksJSONPrintsRedactedAsWritten(t *testing.T) {
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	line := `{"ts":"` + time.Now().UTC().Format(time.RFC3339Nano) + `","event":"Stop","session":"s","cmd":"/h/x.sh --token <redacted>","wall_ms":5,"exit":0,"mode":"sync"}` + "\n"
	os.WriteFile(log, []byte(line), 0o600)
	out, err := exec.Command(builtBin, "hooks", "-log", log).Output()
	if err != nil || !strings.Contains(string(out), "<redacted>") || strings.Contains(string(out), `\u003c`) {
		t.Errorf("err %v out %s", err, out)
	}
}

func TestHooksKeepsForegroundHistoryAfterAHookTurnsAsync(t *testing.T) {
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	var b strings.Builder
	line := func(at time.Time, mode string) {
		fmt.Fprintf(&b, `{"ts":"%s","event":"Stop","session":"s","cmd":"sleep 3","wall_ms":3000,"exit":0,"mode":"%s"}`+"\n", at.UTC().Format(time.RFC3339Nano), mode)
	}
	base := time.Now().Add(-3 * time.Hour)
	for i := 0; i < 24; i++ {
		line(base.Add(time.Duration(i)*time.Minute), "sync")
	}
	for i := 0; i < 3; i++ {
		line(time.Now().Add(-time.Duration(10+i)*time.Minute), "async")
	}
	os.WriteFile(log, []byte(b.String()), 0o600)
	out, err := exec.Command(builtBin, "hooks", "-log", log).Output()
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		Hooks []struct {
			Mode     string `json:"mode"`
			HeldUpMs int64  `json:"held_up_ms"`
			Recent   struct {
				Async int `json:"async"`
			} `json:"recent"`
			Findings []struct{ Rule string } `json:"findings"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(out, &rep); err != nil || len(rep.Hooks) != 1 {
		t.Fatalf("%v %s", err, out)
	}
	h := rep.Hooks[0]
	if h.Mode != "mixed" || h.HeldUpMs < 60000 || h.Recent.Async != 3 || len(h.Findings) != 0 {
		t.Errorf("want mixed, the 72 s of sync history kept, 3 recent async runs and no slow finding: %+v", h)
	}
	if !strings.Contains(string(out), `"held_up_ms": 72000`) {
		t.Errorf("held up %d", h.HeldUpMs)
	}
}
