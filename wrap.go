package main

// `demurrage run -- '<hook command>'` runs one hook under measurement and appends a line to the
// hook log. `demurrage install` rewrites settings.json so every command hook goes through it;
// `demurrage uninstall` undoes that. The log holds counts, durations, hashes and the hook's own
// command string. It never holds stdin, stdout or stderr text.

import (
	"bytes"
	"crypto/sha1"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

// firstChunkWait is how long the wrapper waits for a hook's stdin before it starts the hook.
const firstChunkWait = 250 * time.Millisecond

type hookRun struct {
	TS      string `json:"ts"`
	Event   string `json:"event,omitempty"`
	Session string `json:"session,omitempty"`
	Tool    string `json:"tool,omitempty"`
	// Mode is "async" or "sync" when the wrapper was installed with the hook's setting, and empty for
	// a wrapper from before that, where the log can't say.
	Mode     string `json:"mode,omitempty"`
	Cmd      string `json:"cmd"`
	WallMs   int64  `json:"wall_ms"`
	UserMs   int64  `json:"user_ms"`
	SysMs    int64  `json:"sys_ms"`
	MaxRSSKB int64  `json:"maxrss_kb"`
	Exit     int    `json:"exit"`
	OutBytes int    `json:"out_bytes"`
	ErrBytes int    `json:"err_bytes"`
	// CtxChars and CtxHash describe the text that reaches the model's context, hashed the way
	// the transcript reader hashes it, so a log line joins to its injection.
	CtxChars int    `json:"ctx_chars,omitempty"`
	CtxHash  string `json:"ctx_hash,omitempty"`
	// Skipped means the gate stopped the hook from starting, and Gate names the rule that did it.
	// StateErr is set when a selection file couldn't be read and the hook ran anyway.
	Skipped  bool   `json:"skipped,omitempty"`
	Gate     string `json:"gate,omitempty"`
	StateErr string `json:"state_err,omitempty"`
}

// stateHome is the home directory, or "" when there is no absolute one. Paths are never built from a
// relative home, which would put the log and the rule files under whatever directory a hook runs in.
func stateHome() string {
	home, err := os.UserHomeDir()
	if err != nil || !filepath.IsAbs(home) {
		return ""
	}
	return home
}

// logPath is "" when there is neither DEMURRAGE_LOG nor a home directory, and then nothing is logged.
func logPath() string {
	if p := os.Getenv("DEMURRAGE_LOG"); p != "" {
		return p
	}
	home := stateHome()
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "state", "demurrage", "hooks.jsonl")
}

// capped keeps the first max bytes and counts the rest.
type capped struct {
	mu  sync.Mutex
	buf []byte
	n   int
	max int
}

// snapshot returns a copy of what has been kept so far and the count of all bytes seen.
func (c *capped) snapshot() ([]byte, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf...), c.n
}

// full reports whether the kept prefix has reached its cap.
func (c *capped) full() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.buf) >= c.max
}

func (c *capped) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n += len(p)
	if room := c.max - len(c.buf); room > 0 {
		c.buf = append(c.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// What run keeps of a hook's streams: stdin to read the event, session and tool from, stdout to measure
// the text that reaches context. Everything still passes through in full.
const (
	stdinChunk = 32 << 10
	stdinKeep  = 64 << 10
	stdoutKeep = 256 << 10
)

// hookShell is the shell Claude Code itself would run the hook with: $SHELL when it is bash, zsh or sh,
// as its hook schema describes, else bash, else sh. The wrapper's fallback branch runs under the same
// shell, so a hook behaves the same whether or not the binary is there.
func hookShell() string {
	if s := os.Getenv("SHELL"); s != "" {
		switch filepath.Base(s) {
		case "bash", "zsh", "sh":
			if _, err := os.Stat(s); err == nil {
				return s
			}
		}
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	return "sh"
}

// runHook returns the hook's own exit code.
func runHook(args []string) int {
	mode := ""
	for len(args) > 0 && (args[0] == "--async" || args[0] == "--sync") {
		mode = strings.TrimPrefix(args[0], "--")
		args = args[1:]
	}
	const runUsage = "usage: demurrage run [--async|--sync] -- '<command>'"
	if len(args) > 0 && args[0] == "--" {
		args = args[1:]
	} else if len(args) > 0 && strings.HasPrefix(args[0], "-") {
		// Without --, a leading dash is a flag, never a command to run.
		if isHelp(args[0]) {
			fmt.Println(runUsage)
			return 0
		}
		fmt.Fprintf(os.Stderr, "demurrage run: unknown flag %s\n%s\n", args[0], runUsage)
		return 2
	}
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, runUsage)
		return 2
	}
	cmdStr := args[0]

	// A reader goroutine feeds stdin in chunks. The first chunk is waited for briefly before the hook
	// starts, because the gate needs the event, session and directory that are in it. A hook that
	// gets no stdin at all starts after the wait and is never blocked on it.
	chunks := make(chan []byte)
	go func() {
		defer close(chunks)
		if fi, err := os.Stdin.Stat(); err != nil || fi.Mode()&os.ModeCharDevice != 0 {
			return
		}
		buf := make([]byte, stdinChunk)
		for {
			n, err := os.Stdin.Read(buf)
			if n > 0 {
				chunks <- append([]byte(nil), buf[:n]...)
			}
			if err != nil {
				return
			}
		}
	}()
	var first []byte
	select {
	case c, ok := <-chunks:
		if ok {
			first = c
		}
	case <-time.After(firstChunkWait):
	}
	gEvent, gSession, gTool, gCwd := hookMetaCwd(first)
	skip, gateNote, stateErr := gate(gEvent, cmdStr, gSession, gCwd)
	if skip {
		drain := time.After(firstChunkWait) // let the writer finish so it sees no broken pipe, but never wait on one that doesn't
		for done := false; !done; {
			select {
			case _, ok := <-chunks:
				done = !ok
			case <-drain:
				done = true
			}
		}
		appendLog(hookRun{TS: time.Now().UTC().Format(time.RFC3339Nano), Event: gEvent, Session: gSession, Tool: gTool, Mode: mode,
			Cmd: redactCmd(cmdStr), Skipped: true, Gate: gateNote, StateErr: stateErr})
		return 0
	}

	cmd := exec.Command(hookShell(), "-c", cmdStr)
	cmd.Env = append(os.Environ(), fmt.Sprintf("DEMURRAGE_HOOK=%016x", hashText(cmdStr)))
	startGroup(cmd)
	cmd.WaitDelay = 2 * time.Second

	// Stdin is copied through so the hook sees the same bytes and the same EOF; the first 64 KB
	// is kept to read the event, session and tool names out of it.
	in := &capped{max: stdinKeep}
	if len(first) > 0 {
		in.Write(first)
	}
	out := &capped{max: stdoutKeep}
	errc := &capped{}
	pw, err := cmd.StdinPipe()
	if err != nil {
		fmt.Fprintln(os.Stderr, "demurrage run:", err)
		return 127
	}
	// Claude Code may close its end of the pipe early. Catching SIGPIPE turns that into a write error
	// instead of killing the wrapper, and the tee keeps capturing, so the hook's own exit code is
	// returned. Notify, unlike Ignore, isn't inherited by the hook.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	cmd.Stdout = &tee{w: os.Stdout, keep: out}
	cmd.Stderr = &tee{w: os.Stderr, keep: errc}

	start := time.Now()
	if err := cmd.Start(); err != nil {
		// The chosen shell wouldn't start; /bin/sh is the one every unix has. If that fails too, the
		// hook couldn't run unwrapped either, and 127 is what its shell would have exited with.
		if cmd.Path == "/bin/sh" {
			fmt.Fprintln(os.Stderr, "demurrage run:", err)
			return 127
		}
		retry := exec.Command("/bin/sh", "-c", cmdStr)
		retry.Env, retry.Stdin, retry.Stdout, retry.Stderr, retry.WaitDelay = cmd.Env, nil, cmd.Stdout, cmd.Stderr, cmd.WaitDelay
		startGroup(retry)
		if pw, err = retry.StdinPipe(); err == nil {
			err = retry.Start()
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "demurrage run:", err)
			return 127
		}
		cmd = retry
	}
	// The copy keeps reading after the hook stops listening, so a hook that exits without reading
	// stdin still has its event, session and tool recorded.
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		defer pw.Close()
		live := true
		if len(first) > 0 {
			if _, werr := pw.Write(first); werr != nil {
				live = false
			}
		}
		for c := range chunks {
			in.Write(c)
			if live {
				if _, werr := pw.Write(c); werr != nil {
					live = false
				}
			}
			if !live && in.full() {
				return
			}
		}
	}()
	forwardSignals(cmd)

	waitErr := cmd.Wait()
	wall := time.Since(start)
	select { // a hook that never read stdin can exit before the copy has seen it all
	case <-copied:
	case <-time.After(250 * time.Millisecond):
	}

	code := 0
	if st := cmd.ProcessState; st != nil {
		code = exitCode(st)
	} else if waitErr != nil {
		code = 127
	}

	rec := hookRun{
		TS: start.UTC().Format(time.RFC3339Nano), Mode: mode, Cmd: redactCmd(cmdStr), WallMs: wall.Milliseconds(),
		Exit: code,
	}
	inBuf, _ := in.snapshot()
	rec.Event, rec.Session, rec.Tool = hookMeta(inBuf)
	rec.StateErr = stateErr
	if len(first) == 0 && len(inBuf) > 0 {
		// The gate decided before stdin arrived, so it saw no event, session or directory.
		late := fmt.Sprintf("stdin arrived after %s, so select rules weren't applied to this run", firstChunkWait)
		if rec.StateErr != "" {
			late = rec.StateErr + "; " + late
		}
		rec.StateErr = late
	}
	if st := cmd.ProcessState; st != nil {
		rec.UserMs = st.UserTime().Milliseconds()
		rec.SysMs = st.SystemTime().Milliseconds()
		rec.MaxRSSKB = maxRSSKB(st)
	}
	// The text that reaches context, by the same rule as injectedText.
	outBuf, outN := out.snapshot()
	_, errN := errc.snapshot()
	rec.OutBytes, rec.ErrBytes = outN, errN
	s := strings.TrimSpace(string(outBuf))
	ctx := ""
	if strings.HasPrefix(s, "{") {
		ctx = jsonContext(s)
	} else if rec.Event == "UserPromptSubmit" || rec.Event == "SessionStart" {
		ctx = s
	}
	if ctx != "" {
		rec.CtxChars = len(ctx)
		rec.CtxHash = fmt.Sprintf("%016x", hashText(ctx))
	}
	appendLog(rec)
	return code
}

func appendLog(r hookRun) {
	line, err := json.Marshal(r)
	if err != nil {
		return
	}
	p := logPath()
	if p == "" {
		return
	}
	if os.MkdirAll(filepath.Dir(p), 0o700) != nil {
		return
	}
	f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	f.Write(append(line, '\n')) // one write call: O_APPEND keeps concurrent hooks' lines whole
}

// tee passes a hook's output through and keeps a copy. Once w fails it stops writing to w and keeps
// copying, so the hook is never blocked or cut off by a reader that went away.
type tee struct {
	w    io.Writer
	keep io.Writer
	dead bool
}

func (t *tee) Write(p []byte) (int, error) {
	t.keep.Write(p)
	if !t.dead {
		if _, err := t.w.Write(p); err != nil {
			t.dead = true
		}
	}
	return len(p), nil
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// shUnquote reads s as exactly one word in the form shQuote writes: single-quoted runs joined by \'.
// Anything else, such as two words or an unquoted tail, is refused.
func shUnquote(s string) (string, bool) {
	w, rest, ok := shWord(s)
	return w, ok && rest == ""
}

// shWord reads one shQuote-form word from the front of s and returns it and what follows.
func shWord(s string) (word, rest string, ok bool) {
	var b strings.Builder
	for {
		if !strings.HasPrefix(s, "'") {
			return "", "", false
		}
		end := strings.IndexByte(s[1:], '\'')
		if end < 0 {
			return "", "", false
		}
		b.WriteString(s[1 : 1+end])
		s = s[2+end:]
		if !strings.HasPrefix(s, `\''`) {
			return b.String(), s, true
		}
		b.WriteByte('\'')
		s = s[2:]
	}
}

// rewriteHooks calls fn on every command-type hook in a parsed settings.json and returns how many it changed.
func rewriteHooks(settings map[string]any, fn func(cmd string, async bool) (string, bool)) int {
	n := 0
	hooks, _ := settings["hooks"].(map[string]any)
	for _, groups := range hooks {
		gs, _ := groups.([]any)
		for _, g := range gs {
			gm, _ := g.(map[string]any)
			hs, _ := gm["hooks"].([]any)
			for _, h := range hs {
				hm, _ := h.(map[string]any)
				if t, _ := hm["type"].(string); t != "" && t != "command" {
					continue
				}
				c, _ := hm["command"].(string)
				if c == "" {
					continue
				}
				async, _ := hm["async"].(bool)
				if nc, ok := fn(c, async); ok {
					hm["command"] = nc
					n++
				}
			}
		}
	}
	return n
}

// wrapper is a command that `demurrage install` produced, taken apart. legacy marks the form with no
// fallback for a missing binary, which install rewrites.
type wrapper struct {
	exe, mode, orig string
	legacy          bool
}

// wrapCmd is the command install writes. When the binary is gone the hook still runs as written, so
// a blocking hook keeps blocking; the shell would otherwise exit 127, which Claude Code doesn't block on.
func wrapCmd(exe, mode, orig string) string {
	return "if [ -x " + shQuote(exe) + " ]; then " + shQuote(exe) + " run --" + mode + " -- " + shQuote(orig) +
		"; else eval " + shQuote(orig) + "; fi"
}

// splitWrapper reads what wrapCmd writes, and the form without a fallback,
// "<exe>/demurrage run [--async|--sync] -- '<original>'".
// It accepts nothing looser, so a user's own command that merely resembles one is left alone.
func splitWrapper(c string) (wrapper, bool) {
	if rest, ok := strings.CutPrefix(c, "if [ -x "); ok {
		exe, rest, ok := shWord(rest)
		if !ok {
			return wrapper{}, false
		}
		for _, mode := range []string{"sync", "async"} {
			tail, ok := strings.CutPrefix(rest, " ]; then "+shQuote(exe)+" run --"+mode+" -- ")
			if !ok {
				continue
			}
			orig, after, ok := shWord(tail)
			if ok && after == "; else eval "+shQuote(orig)+"; fi" {
				return wrapper{exe: exe, mode: mode, orig: orig}, true
			}
		}
		return wrapper{}, false
	}
	for _, m := range []struct{ marker, mode string }{{" run -- ", ""}, {" run --async -- ", "async"}, {" run --sync -- ", "sync"}} {
		i := strings.Index(c, m.marker)
		if i <= 0 {
			continue
		}
		exe := c[:i]
		if strings.ContainsAny(exe, " \t\n'\"") || !strings.HasSuffix(exe, "demurrage") {
			continue
		}
		if orig, ok := shUnquote(c[i+len(m.marker):]); ok {
			return wrapper{exe: exe, mode: m.mode, orig: orig, legacy: true}, true
		}
	}
	return wrapper{}, false
}

// looksWrapped catches a command that names demurrage run but that splitWrapper can't read, such as
// one edited by hand. install leaves it alone rather than wrapping it twice.
var looksWrapped = regexp.MustCompile(`demurrage'? run --`)

// installCmd wraps (or unwraps) every command hook in the user's settings.json and in the untracked
// project settings files. Without --apply it only counts.
func installCmd(args []string, uninstall bool) int {
	name := map[bool]string{false: "install", true: "uninstall"}[uninstall]
	home, _ := os.UserHomeDir()
	fs := newFlags(name, "[-apply] [-user-only] [-settings FILE]")
	applyF := fs.Bool("apply", false, "write the files; without it, only count")
	userOnlyF := fs.Bool("user-only", false, "skip project settings files")
	pathF := fs.String("settings", filepath.Join(home, ".claude", "settings.json"), "the one settings file to change, in place of the user file and project files")
	if err := fs.Parse(args); err != nil {
		return flagExit(err)
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "demurrage %s: unexpected argument %q\n", name, fs.Arg(0))
		return 2
	}
	apply, userOnly, path, explicit := *applyF, *userOnlyF, *pathF, false
	fs.Visit(func(f *flag.Flag) { explicit = explicit || f.Name == "settings" })
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}

	// The user file must work, as it always has. A project file that can't be read is reported and skipped.
	code := 0
	if _, err := os.Stat(path); !explicit && os.IsNotExist(err) {
		fmt.Printf("%s: not found, no user hooks to wrap\n", path)
	} else {
		code = installFile(path, path+".pre-demurrage", exe, uninstall, apply)
	}
	if !explicit && !userOnly {
		for _, pf := range projectSettings(home, defaultProjectAge) {
			if !pf.writable() {
				n, err := countCommandHooks(pf.Path)
				if err != nil {
					fmt.Fprintf(os.Stderr, "%s: %v\n", pf.Path, err)
					continue
				}
				fmt.Printf("%s: %d command hooks, tracked, left alone\n", pf.Path, n)
				continue
			}
			if installFile(pf.Path, projectBackup(home, pf.Path), exe, uninstall, apply) != 0 {
				code = 1
			}
		}
	}
	if !apply && code == 0 {
		fmt.Println("dry run; pass --apply to write")
	}
	return code
}

// projectBackup is where install keeps a project file's original: under the state directory, named by
// a hash of its path, so nothing new appears in the project for a `git add` to pick up. A sidecar
// .path file names the original.
func projectBackup(home, path string) string {
	return filepath.Join(home, ".local", "state", "demurrage", "backups", fmt.Sprintf("%x", sha1.Sum([]byte(path)))[:16]+".json")
}

// beforeRename runs between writing the temp file and renaming it over the settings file. Tests use it
// to change the file underneath install.
var beforeRename = func() {}

// installFile rewrites one settings file and prints one line about it. A symlinked settings file is
// written through to its target, keeping its mode.
func installFile(path, bak, exe string, uninstall, apply bool) int {
	named := path // the path bak was named from, which the backup's sidecar records
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	st, err := os.Stat(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var settings map[string]any
	if err := dec.Decode(&settings); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
		return 1
	}

	n := rewriteHooks(settings, func(c string, async bool) (string, bool) {
		w, wrapped := splitWrapper(c)
		if uninstall {
			// Any demurrage binary's wrapper is undone, wherever it was installed.
			return w.orig, wrapped
		}
		mode := "sync"
		if async {
			mode = "async"
		}
		if wrapped {
			if w.mode == mode && !w.legacy {
				return "", false
			}
			return wrapCmd(w.exe, mode, w.orig), true // no fallback yet, or the hook's async setting changed
		}
		if looksWrapped.MatchString(c) {
			return "", false
		}
		return wrapCmd(exe, mode, c), true
	})
	verb := map[bool]string{false: "wrap or update", true: "unwrap"}[uninstall]
	fmt.Printf("%s: %d command hooks to %s\n", path, n, verb)
	if !apply || n == 0 {
		return 0
	}
	if !uninstall {
		if _, err := os.Stat(bak); os.IsNotExist(err) {
			err := os.MkdirAll(filepath.Dir(bak), 0o700)
			if err == nil {
				err = os.WriteFile(bak, raw, 0o600)
			}
			if err == nil && bak != path+".pre-demurrage" {
				err = os.WriteFile(strings.TrimSuffix(bak, ".json")+".path", []byte(named+"\n"), 0o600)
			}
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			fmt.Println("backup:", bak)
		}
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(settings); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := replaceFile(path, st, b.Bytes()); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
		return 1
	}
	fmt.Println("written; new sessions pick it up. keys are sorted alphabetically.")
	return 0
}

// replaceFile writes b over path through a temp file in the same directory, with the mode st had. If
// the file changed since st was taken, as when Claude Code saved it meanwhile, it writes nothing.
func replaceFile(path string, st os.FileInfo, b []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".demurrage-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(st.Mode().Perm()); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	beforeRename()
	now, err := os.Stat(path)
	if err != nil {
		return err
	}
	if now.Size() != st.Size() || !now.ModTime().Equal(st.ModTime()) {
		return fmt.Errorf("changed while install was reading it; nothing written, run install again")
	}
	return os.Rename(tmp.Name(), path)
}

// The redaction patterns below cover the common ways a secret ends up in a command line. The token
// prefixes are a short list taken from gitleaks' rules (github.com/gitleaks/gitleaks, MIT). Redaction
// is best-effort: a secret in any other shape is logged as written.
var (
	// envAssign is NAME=value, with the value bare or quoted, ending before ; & | or ).
	envAssign = regexp.MustCompile(`(^|[\s'";&|(])([A-Za-z_][A-Za-z0-9_]*)=("[^"]*"|'[^']*'|[^\s'";&|)]+)`)

	// secretFlag is a flag with a name segment that says it carries a secret, and its value: `--token abc`,
	// `--api-key=abc`, `-password 'a b'`, `--pw x`.
	secretFlag = regexp.MustCompile(`(?i)(^|[\s'"])(--?(?:[a-z0-9]+[-_])*(?:token|key|apikey|secret|password|passwd|passphrase|pass|pwd|pw|credentials?|auth)s?(?:[-_][a-z0-9]+)*)(=|\s+)('[^']*'|"[^"]*"|[^\s'"]+)`)

	// authHeader is an Authorization header of any scheme; the whole value goes.
	authHeader = regexp.MustCompile(`(?i)\b((?:proxy-)?authorization\s*:\s*)[^'"\n]+`)

	// keyHeader is an API-key, token or cookie header.
	keyHeader = regexp.MustCompile(`(?i)(^|[\s'"])((?:x-api-key|api-key|[a-z0-9-]*-token|cookie)\s*:\s*)[^'"\n]+`)

	// bearer is a bearer credential outside a header.
	bearer = regexp.MustCompile(`(?i)(bearer\s+)[^\s'"]+`)

	// urlUserinfo is the user:password@ part of a URL.
	urlUserinfo = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.-]*://)[^/\s@'"]+@`)

	// queryParam is a URL query parameter whose name says it carries a secret: `?api_key=abc`, `&sig=abc`.
	queryParam = regexp.MustCompile(`(?i)([?&](?:[a-z0-9]+[-_])*(?:token|key|apikey|secret|password|pass|pwd|auth|sig|signature)(?:[-_][a-z0-9]+)*=)[^&\s'"#]+`)
	// mysqlPass is the MySQL family's -pSECRET, attached to the flag. Only after one of those programs,
	// since -p means a port or "parents" elsewhere.
	mysqlPass = regexp.MustCompile(`(\b(?:mysql|mysqldump|mysqladmin|mariadb|mariadb-dump)\b[^;&|]*?\s-p)([^\s'"]+)`)
	// userFlag is curl-style -u user:password or --user user:password; the user name stays.
	userFlag = regexp.MustCompile(`(^|[\s'"])(-u|--user)(=|\s+)([^\s'":]+):[^\s'"]+`)

	// tokenShape is a well-known token prefix anywhere in the command.
	tokenShape = regexp.MustCompile(`\b(?:sk-ant-[A-Za-z0-9_-]{8,}|sk-[A-Za-z0-9_-]{16,}|gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}|glpat-[A-Za-z0-9_-]{20,}|xox[abprs]-[A-Za-z0-9-]{10,}|AKIA[0-9A-Z]{16})`)
)

// redactCmd blanks secrets in a command before it is logged or named in a report. A hook written as
// `API_TOKEN=abc123 ./hook` would otherwise put the secret in the log.
func redactCmd(c string) string {
	c = authHeader.ReplaceAllString(c, "${1}<redacted>")
	c = keyHeader.ReplaceAllString(c, "${1}${2}<redacted>")
	c = urlUserinfo.ReplaceAllString(c, "${1}<redacted>@")
	c = userFlag.ReplaceAllString(c, "${1}${2}${3}${4}:<redacted>")
	c = queryParam.ReplaceAllString(c, "${1}<redacted>")
	c = mysqlPass.ReplaceAllString(c, "${1}<redacted>")
	c = envAssign.ReplaceAllString(c, "${1}${2}=<redacted>")
	c = secretFlag.ReplaceAllString(c, "${1}${2}${3}<redacted>")
	c = bearer.ReplaceAllString(c, "${1}<redacted>")
	return tokenShape.ReplaceAllString(c, "<redacted>")
}

// hookMeta reads the event, session and tool names from the top-level keys of a hook's stdin. The
// payload may be cut off at the capture limit (a PostToolUse payload carries the whole tool output),
// so it walks keys in order and keeps what it read before the cut.
func hookMeta(b []byte) (event, session, tool string) {
	event, session, tool, _ = hookMetaCwd(b)
	return
}

// hookMetaCwd is hookMeta plus the working directory the hook ran in.
func hookMetaCwd(b []byte) (event, session, tool, cwd string) {
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return
	}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return
		}
		var v json.RawMessage
		if dec.Decode(&v) != nil {
			return
		}
		var str string
		switch kt {
		case "hook_event_name":
			json.Unmarshal(v, &str)
			event = str
		case "session_id":
			json.Unmarshal(v, &str)
			session = str
		case "tool_name":
			json.Unmarshal(v, &str)
			tool = str
		case "cwd":
			json.Unmarshal(v, &str)
			cwd = str
		}
	}
	return
}
