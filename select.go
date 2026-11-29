package main

// Per-session hook selection. `demurrage run` asks gate before it starts a hook; a disabled hook
// exits 0 with no output. State is plain JSON files in three layers (global, project, session), and the
// last matching rule wins.

import (
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// rule switches the hooks it matches off or on. Match is a hook id, or a glob on its label or on
// "Event | label".
type rule struct {
	Match  string `json:"match"`
	Action string `json:"action"` // "off" or "on"
	Until  string `json:"until,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Exact keeps a project rule to its own directory, so it doesn't reach the directories under it.
	Exact bool `json:"exact,omitempty"`
}

type ruleFile struct {
	// Dir names the directory a project file belongs to, since the file name is a hash of it.
	Dir   string `json:"dir,omitempty"`
	Rules []rule `json:"rules"`
}

type selectConfig struct {
	Protected []string `json:"protected"` // globs; a protected hook can't be switched off by `select off`
}

func selectDir() string {
	if d := os.Getenv("DEMURRAGE_SELECT_DIR"); d != "" {
		return d
	}
	home := stateHome()
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".local", "state", "demurrage", "select")
}

func selectConfigPath() string {
	if p := os.Getenv("DEMURRAGE_SELECT_CONFIG"); p != "" {
		return p
	}
	home := stateHome()
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "demurrage", "select.json")
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func sessionFile(session string) string {
	name := session
	if name == "" || unsafeName.MatchString(name) || strings.HasPrefix(name, ".") {
		name = fmt.Sprintf("%x", sha1.Sum([]byte(session)))[:16]
	}
	return filepath.Join(selectDir(), "sessions", name+".json")
}

func projectFile(cwd string) string {
	return filepath.Join(selectDir(), "projects", fmt.Sprintf("%x", sha1.Sum([]byte(cwd)))[:16]+".json")
}

func globalFile() string { return filepath.Join(selectDir(), "global.json") }

// hookID is a short stable id for a hook: its event and its command text.
func hookID(event, cmd string) string {
	return fmt.Sprintf("%x", sha1.Sum([]byte(event+"|"+cmd)))[:8]
}

// hookLabel is the readable name the report uses, without the event.
func hookLabel(event, cmd string) string {
	k := hookKey(event, cmd)
	if k == "" {
		return cmd
	}
	return strings.TrimPrefix(k, event+" | ")
}

func (r rule) matches(event, cmd string) bool {
	label := hookLabel(event, cmd)
	if r.Match == hookID(event, cmd) || r.Match == label {
		return true
	}
	for _, s := range []string{label, event + " | " + label} {
		if globMatch(r.Match, s) {
			return true
		}
	}
	return false
}

func readRules(p string) (ruleFile, error) {
	var rf ruleFile
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return rf, nil
	}
	if err != nil {
		return rf, err
	}
	if err := json.Unmarshal(b, &rf); err != nil {
		return rf, fmt.Errorf("%s: %w", p, err)
	}
	return rf, nil
}

func writeJSONAtomic(p string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(p, append(b, '\n'))
}

// writeFileAtomic writes b to p through a temp file and a rename, so a reader never sees half a file.
// The file is mode 0600 and its directory is created 0700 if missing.
func writeFileAtomic(p string, b []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}

func readConfig() (selectConfig, error) {
	var c selectConfig
	b, err := os.ReadFile(selectConfigPath())
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	return c, json.Unmarshal(b, &c)
}

func (c selectConfig) isProtected(event, cmd string) bool {
	return rule{}.matchesAny(c.Protected, event, cmd)
}

func (rule) matchesAny(globs []string, event, cmd string) bool {
	for _, g := range globs {
		if (rule{Match: g}).matches(event, cmd) {
			return true
		}
	}
	return false
}

type decision struct {
	matched bool
	off     bool
	layer   string // "global", "project" or "session"
	dir     string // the project directory, for a project rule
	rule    rule
}

// source names the rule that decided, as the log and `select list` print it.
func (d decision) source() string {
	if d.layer == "project" {
		return "project " + d.dir + ": " + d.rule.Match
	}
	return d.layer + ": " + d.rule.Match
}

// decide applies the layers in order, global then project then session. A project rule covers its
// directory and everything under it, and a deeper directory's rules apply after a shallower one's, so
// the nearest wins. An exact project rule applies only in its own directory. Within a file a later rule wins, and an expired rule is ignored. A layer that can't
// be read is reported in errs and skipped.
func decide(event, cmd, session, cwd string, now time.Time) (d decision, errs []error) {
	type layer struct{ name, dir, file string }
	layers := []layer{{"global", "", globalFile()}}
	cwd = filepath.Clean(cwd)
	if cwd != "." {
		var dirs []string
		for dir := cwd; ; dir = filepath.Dir(dir) {
			dirs = append(dirs, dir)
			if filepath.Dir(dir) == dir {
				break
			}
		}
		for i := len(dirs) - 1; i >= 0; i-- {
			layers = append(layers, layer{"project", dirs[i], projectFile(dirs[i])})
		}
	}
	if session != "" {
		layers = append(layers, layer{"session", "", sessionFile(session)})
	}
	for _, l := range layers {
		rf, err := readRules(l.file)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, r := range rf.Rules {
			if r.Until != "" {
				t, err := time.Parse(time.RFC3339, r.Until)
				if err != nil {
					errs = append(errs, fmt.Errorf("%s: rule %q: until %q isn't RFC 3339, rule ignored", l.file, r.Match, r.Until))
					continue
				}
				if !t.After(now) {
					continue
				}
			}
			if r.Exact && l.dir != cwd {
				continue
			}
			if r.matches(event, cmd) {
				d = decision{matched: true, off: r.Action == "off", layer: l.name, dir: l.dir, rule: r}
			}
		}
	}
	return d, errs
}

// gate returns whether to skip the hook, and a note for the log. A state file that can't be read never
// disables a hook.
func gate(event, cmd, session, cwd string) (skip bool, note string, stateErr string) {
	if selectDir() == "" {
		return false, "", "" // no home directory, so no rule files: every hook runs
	}
	d, errs := decide(event, cmd, session, cwd, time.Now())
	if len(errs) > 0 {
		var m []string
		for _, e := range errs {
			m = append(m, e.Error())
		}
		stateErr = strings.Join(m, "; ")
	}
	if !d.off {
		return false, "", stateErr
	}
	cfg, err := readConfig()
	if err != nil {
		// Without the protected list, an off rule can't be checked against it, so the hook runs.
		msg := selectConfigPath() + ": " + err.Error()
		if stateErr != "" {
			msg = stateErr + "; " + msg
		}
		return false, "", msg
	}
	if cfg.isProtected(event, cmd) {
		return false, "", stateErr // a protected hook always runs, even if a stray rule says off
	}
	return true, d.source(), stateErr
}

// blockingEvents are the events whose hooks can stop a tool call. `select off` refuses to switch one
// off without --force.
var blockingEvents = map[string]bool{"PreToolUse": true, "PermissionRequest": true}

// selectCmd is `demurrage select list|on|off|check`.
const selectUsage = `usage: demurrage select list|on|off|check [flags]

  list    show each hook, whether it is on or off, and the rule that decided
  off     switch hooks off for a session, a project or everywhere
  on      switch them back on
  check   report rules that are malformed or match no wrapped hook

Run demurrage select <command> -h for that command's flags.`

func selectCmd(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, selectUsage)
		return 2
	}
	if isHelp(args[0]) {
		fmt.Println(selectUsage)
		return 0
	}
	if selectDir() == "" {
		fmt.Fprintln(os.Stderr, "demurrage select: no home directory, so there is nowhere to keep rules. Set HOME or DEMURRAGE_SELECT_DIR.")
		return 1
	}
	switch args[0] {
	case "list":
		return selectList(args[1:])
	case "on", "off":
		return selectSet(args[0], args[1:])
	case "check":
		fs := newFlags("select check", "")
		if err := fs.Parse(args[1:]); err != nil {
			return flagExit(err)
		}
		if fs.NArg() > 0 {
			fmt.Fprintln(os.Stderr, "usage: demurrage select check")
			return 2
		}
		return selectCheck()
	}
	fmt.Fprintln(os.Stderr, selectUsage)
	return 2
}

type wrappedHook struct {
	event, cmd string
	wrapped    bool // the settings file holds it as a demurrage wrapper
}

// settingsHooks lists the command hooks in ~/.claude/settings.json, unwrapped to their original text.
func settingsHooks(settingsPath string) ([]wrappedHook, error) {
	raw, err := os.ReadFile(settingsPath)
	if err != nil {
		return nil, err
	}
	var s struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, err
	}
	var out []wrappedHook
	seen := map[[2]string]int{}
	for ev, groups := range s.Hooks {
		for _, g := range groups {
			for _, h := range g.Hooks {
				if (h.Type != "" && h.Type != "command") || h.Command == "" {
					continue
				}
				c := h.Command
				w, wrapped := splitWrapper(c)
				if wrapped {
					c = w.orig
				}
				if i, dup := seen[[2]string{ev, c}]; dup {
					out[i].wrapped = out[i].wrapped && wrapped
					continue
				}
				seen[[2]string{ev, c}] = len(out)
				out = append(out, wrappedHook{ev, c, wrapped})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].event != out[j].event {
			return out[i].event < out[j].event
		}
		return out[i].cmd < out[j].cmd
	})
	return out, nil
}

func defaultSettings() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".claude", "settings.json")
}

func selectList(args []string) int {
	fs := newFlags("select list", "[--session ID] [--project DIR] [--settings FILE]")
	session := fs.String("session", "", "session id whose rules apply")
	project := fs.String("project", "", "project directory whose rules apply")
	settings := fs.String("settings", defaultSettings(), "settings.json to read hooks from")
	if err := fs.Parse(args); err != nil {
		return flagExit(err)
	}
	dir := ""
	if *project != "" {
		var err error
		if dir, err = filepath.Abs(*project); err != nil {
			fmt.Fprintln(os.Stderr, "demurrage select:", err)
			return 2
		}
	}
	hooks, err := settingsHooks(*settings)
	if err != nil && !(os.IsNotExist(err) && *settings == defaultSettings()) {
		fmt.Fprintln(os.Stderr, "demurrage select:", err)
		return 1
	}
	cfg, _ := readConfig()
	type row struct {
		ID        string `json:"id"`
		Event     string `json:"event"`
		Hook      string `json:"hook"`
		State     string `json:"state"`
		By        string `json:"by,omitempty"` // the rule that decided; empty when no rule matches
		Protected bool   `json:"protected"`
		Source    string `json:"source"`  // user, project-local or project
		Wrapped   bool   `json:"wrapped"` // false for a hook the gate can't reach, so a rule has no effect on it
	}
	rows := []row{}
	add := func(h wrappedHook, source string, wrapped bool) {
		d, _ := decide(h.event, h.cmd, *session, dir, time.Now())
		r := row{ID: hookID(h.event, h.cmd), Event: h.event, Hook: hookLabel(h.event, h.cmd), State: "on", Protected: cfg.isProtected(h.event, h.cmd), Source: source, Wrapped: wrapped}
		if d.matched {
			r.By = d.source()
		}
		if d.off {
			switch {
			case r.Protected:
				r.By = r.By + " (ignored: the hook is protected)"
			case !wrapped:
				r.By = r.By + " (ignored: the hook isn't wrapped)"
			default:
				r.State = "off"
			}
		}
		rows = append(rows, r)
	}
	for _, h := range hooks {
		add(h, "user", h.wrapped)
	}
	if dir != "" {
		home, _ := os.UserHomeDir()
		for _, pf := range settingsFilesFor(home, []string{dir}) {
			phs, err := settingsHooks(pf.Path)
			if err != nil {
				continue
			}
			for _, h := range phs {
				add(h, pf.Source, h.wrapped && pf.writable())
			}
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false) // print <redacted> as written, not as \u003c...
	enc.Encode(map[string]any{"hooks": rows})
	return 0
}

func selectSet(action string, args []string) int {
	synopsis := "<hook id or glob> --session ID|--project DIR [--exact]|--global [--for 1h] [--reason TEXT]"
	if action == "off" {
		synopsis += " [--force]"
	}
	fs := newFlags("select "+action, synopsis)
	session := fs.String("session", os.Getenv("CLAUDE_CODE_SESSION_ID"), "apply to this session")
	project := fs.String("project", "", "apply to this project directory and every directory under it")
	exact := fs.Bool("exact", false, "with --project: apply to that directory only, not the ones under it")
	global := fs.Bool("global", false, "apply to every session")
	forDur := fs.Duration("for", 0, "expire after this long (for example 1h)")
	reason := fs.String("reason", "", "why")
	force := new(bool)
	if action == "off" {
		force = fs.Bool("force", false, "write an off rule that matches a protected hook or a PreToolUse or PermissionRequest hook")
	}
	settings := fs.String("settings", defaultSettings(), "settings.json to check protected hooks against")
	// flags may follow the match, as in `select off X --session S`
	var match string
	rest := args
	for len(rest) > 0 {
		if err := fs.Parse(rest); err != nil {
			return flagExit(err)
		}
		rest = fs.Args()
		if len(rest) > 0 {
			if match != "" {
				fmt.Fprintln(os.Stderr, "demurrage select: one hook match per call")
				return 2
			}
			match, rest = rest[0], rest[1:]
		}
	}
	if match == "" {
		fmt.Fprintf(os.Stderr, "usage: demurrage select %s <hook id or glob> [--session ID|--project DIR [--exact]|--global] [--for 1h]\n", action)
		return 2
	}
	if *exact && (*project == "" || *global) {
		fmt.Fprintln(os.Stderr, "demurrage select: --exact works only with --project")
		return 2
	}
	var file, dir, where string
	switch {
	case *global:
		file, where = globalFile(), "every session"
	case *project != "":
		var err error
		if dir, err = filepath.Abs(*project); err != nil {
			fmt.Fprintln(os.Stderr, "demurrage select:", err)
			return 2
		}
		file, where = projectFile(dir), "sessions in "+dir+" and every directory under it"
		if *exact {
			where = "sessions in " + dir + " only, not the directories under it"
		}
	case *session != "":
		file, where = sessionFile(*session), "session "+*session
	default:
		fmt.Fprintln(os.Stderr, "demurrage select: say where it applies with --session, --project or --global")
		return 2
	}
	if action == "off" && !*force {
		cfg, err := readConfig()
		if err != nil {
			fmt.Fprintln(os.Stderr, "demurrage select:", err)
			return 1
		}
		hs, err := settingsHooks(*settings)
		if err != nil && !(os.IsNotExist(err) && *settings == defaultSettings()) {
			fmt.Fprintf(os.Stderr, "demurrage select: can't check %s for protected or blocking hooks: %v\nNothing written. Fix the file, or use --force.\n", *settings, err)
			return 1
		}
		// Project files count too. A global rule reaches every project, so it checks every one recent
		// transcripts name, which reads their heads and can take seconds. A project rule checks that
		// directory's files, and a session rule those of the directory select runs in, which inside a
		// session is the session's own.
		home, _ := os.UserHomeDir()
		var projects []projSettings
		switch {
		case *global:
			projects = projectSettings(home, defaultProjectAge)
		case dir != "":
			projects = settingsFilesFor(home, []string{dir})
		default:
			if wd, err := os.Getwd(); err == nil {
				projects = settingsFilesFor(home, []string{wd})
			}
		}
		for _, pf := range projects {
			if phs, err := settingsHooks(pf.Path); err == nil {
				hs = append(hs, phs...)
			}
		}
		var protected, blocking []string
		seen := map[string]bool{}
		matched := 0
		for _, h := range hs {
			if !(rule{Match: match}).matches(h.event, h.cmd) {
				continue
			}
			name := h.event + " | " + hookLabel(h.event, h.cmd)
			if seen[name] {
				continue
			}
			seen[name] = true
			matched++
			switch {
			case cfg.isProtected(h.event, h.cmd):
				protected = append(protected, name)
			case blockingEvents[h.event]:
				blocking = append(blocking, name)
			}
		}
		if len(protected) > 0 {
			fmt.Fprintf(os.Stderr, "demurrage select: %s matches protected hooks, which always run:\n  %s\n", match, strings.Join(protected, "\n  "))
		}
		if len(blocking) > 0 {
			fmt.Fprintf(os.Stderr, "demurrage select: %s matches hooks that can block a tool call:\n  %s\n", match, strings.Join(blocking, "\n  "))
		}
		if len(protected)+len(blocking) > 0 {
			fmt.Fprintln(os.Stderr, "Nothing written. Narrow the match, or use --force to write the rule anyway (protected hooks still run).")
			return 1
		}
		if matched == 0 {
			fmt.Fprintf(os.Stderr, "demurrage select: %s matches no hook in %s or the project files checked; writing the rule anyway. Check the name with demurrage select list.\n", match, *settings)
		}
	}
	rf, err := readRules(file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "demurrage select:", err)
		return 1
	}
	r := rule{Match: match, Action: action, Reason: *reason, Exact: *exact}
	if dir != "" {
		rf.Dir = dir
	}
	if *forDur > 0 {
		r.Until = time.Now().Add(*forDur).UTC().Format(time.RFC3339)
	}
	kept := rf.Rules[:0]
	for _, old := range rf.Rules {
		if old.Match != match {
			kept = append(kept, old) // a new rule for the same match replaces the old one
		}
	}
	rf.Rules = append(kept, r)
	if err := writeJSONAtomic(file, rf); err != nil {
		fmt.Fprintln(os.Stderr, "demurrage select:", err)
		return 1
	}
	fmt.Printf("%s %s for %s (%s)\n", action, match, where, file)
	return 0
}

// selectCheck validates every state file and lists rules that match no hook in settings.json.
func selectCheck() int {
	bad := 0
	files, _ := filepath.Glob(filepath.Join(selectDir(), "*", "*.json"))
	files = append(files, globalFile())
	hooks, _ := settingsHooks(defaultSettings())
	home, _ := os.UserHomeDir()
	for _, pf := range projectSettings(home, defaultProjectAge) {
		phs, err := settingsHooks(pf.Path)
		if err != nil {
			continue
		}
		for _, h := range phs {
			h.wrapped = h.wrapped && pf.writable()
			hooks = append(hooks, h)
		}
	}
	for _, f := range files {
		rf, err := readRules(f)
		if err != nil {
			fmt.Println("unreadable:", err)
			bad++
			continue
		}
		for _, r := range rf.Rules {
			if r.Action != "on" && r.Action != "off" {
				fmt.Printf("%s: rule %q has action %q, want on or off\n", f, r.Match, r.Action)
				bad++
			}
			if _, err := time.Parse(time.RFC3339, r.Until); r.Until != "" && err != nil {
				fmt.Printf("%s: rule %q has until %q, want an RFC 3339 time; the gate ignores it\n", f, r.Match, r.Until)
				bad++
			}
			hit, wrapped := len(hooks) == 0, false
			for _, h := range hooks {
				if r.matches(h.event, h.cmd) {
					hit = true
					wrapped = wrapped || h.wrapped
				}
			}
			if !hit {
				fmt.Printf("%s: rule %q matches no hook in settings.json\n", f, r.Match)
				bad++
			} else if len(hooks) > 0 && !wrapped {
				fmt.Printf("%s: rule %q matches only hooks that are not wrapped, so the gate never sees them\n", f, r.Match)
				bad++
			}
		}
	}
	if bad == 0 {
		fmt.Println("ok")
		return 0
	}
	return 1
}

// globMatch matches a pattern where * is any run of characters, slashes included, and ? is one
// character. A label such as "python3 /a/b.py" has slashes, which path.Match's * would refuse to cross.
func globMatch(pattern, s string) bool {
	var b strings.Builder
	b.WriteString("^")
	for _, c := range pattern {
		switch c {
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	re, err := regexp.Compile("(?s)" + b.String())
	return err == nil && re.MatchString(s)
}
