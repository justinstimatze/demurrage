// hook-ledger: what Claude Code hooks cost.
//
// Two numbers per hook, read from ~/.claude/projects/**/*.jsonl:
//   - injected: tokens of hook output that entered the model's context (≈ chars/4).
//   - carried: those tokens times the assistant turns that re-read them before the next
//     compaction, billed as cache reads (about a tenth of fresh input).
//
// Then, per configured hook command, whether its script or binary names a model endpoint or
// runs `claude -p`, and the token totals of headless (`sdk-cli`) sessions on this machine.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type rec struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	Timestamp string `json:"timestamp"`
	HookInfos []struct {
		Command string `json:"command"`
		DurMs   *int64 `json:"durationMs"`
	} `json:"hookInfos"`
	Entrypoint string      `json:"entrypoint"`
	Cwd        string      `json:"cwd"`
	Attachment *attachment `json:"attachment"`
	Message    *struct {
		ID    string `json:"id"`
		Usage *usage `json:"usage"`
	} `json:"message"`
}

type attachment struct {
	Type      string          `json:"type"`
	HookEvent string          `json:"hookEvent"`
	Command   string          `json:"command"`
	Stdout    string          `json:"stdout"`
	Content   json.RawMessage `json:"content"`
	DurMs     *int64          `json:"durationMs"`
}

type usage struct {
	Input       int64 `json:"input_tokens"`
	CacheCreate int64 `json:"cache_creation_input_tokens"`
	CacheRead   int64 `json:"cache_read_input_tokens"`
	Output      int64 `json:"output_tokens"`
	CacheWrite  struct {
		M5 int64 `json:"ephemeral_5m_input_tokens"`
		H1 int64 `json:"ephemeral_1h_input_tokens"`
	} `json:"cache_creation"`
}

// Prices as multiples of the base input price; the ratios are the same for every Claude model.
const (
	readX    = 0.1
	write5mX = 1.25
	write1hX = 2.0
)

// writeX is the cache-write multiple for one reply, blended by how much went to each tier.
func (u *usage) writeX() float64 {
	if t := u.CacheWrite.M5 + u.CacheWrite.H1; t > 0 {
		return (write5mX*float64(u.CacheWrite.M5) + write1hX*float64(u.CacheWrite.H1)) / float64(t)
	}
	return write1hX
}

// missed reports a reply that wrote more cache than it read, which is what a TTL expiry or a
// changed prefix looks like: the whole context is paid for again at the write price.
func (u *usage) missed() bool { return u.CacheCreate > u.CacheRead }

type tally struct {
	fires    int
	injected int64   // tokens
	carried  int64   // tokens re-read as cache
	cost     float64 // input-token equivalents, from the usage of each reply that carried it
	rewrites int     // replies where a cache miss made it pay the write price again
}

// showLabels is set by -labels. Off by default: a label is the first 48 characters of a hook's output,
// which can carry whatever the hook injected (memory notes, prompt text), so a shared report must not print it.
var showLabels bool

var digits = regexp.MustCompile(`[0-9]+`)

// label names a hook by the start of what it says, since transcripts record only "command hook N".
func label(event, text string) string {
	if !showLabels {
		return fmt.Sprintf("%s | unnamed %04x", event, hashText(text)&0xffff)
	}
	t := strings.TrimSpace(text)
	t = strings.TrimPrefix(t, "[")
	t = strings.TrimPrefix(t, `"`)
	if i := strings.IndexAny(t, "\n:—("); i > 0 && i < 48 {
		t = t[:i]
	}
	if len(t) > 48 {
		t = t[:48]
	}
	return event + " | " + digits.ReplaceAllString(strings.TrimSpace(t), "N")
}

func injectedText(a *attachment) string { return strings.Join(injectedParts(a), "\n") }

// injectedParts returns the texts an attachment put into context, one per hook. Claude Code delivers
// every hook's additionalContext for one event as a single list, so each part is credited on its own.
func injectedParts(a *attachment) []string {
	switch a.Type {
	case "hook_success":
		s := strings.TrimSpace(a.Stdout)
		// JSON stdout arrives separately as hook_additional_context; counting it here would double it.
		if s == "" || strings.HasPrefix(s, "{") {
			return nil
		}
		// Only these events put plain stdout into context.
		if a.HookEvent != "UserPromptSubmit" && a.HookEvent != "SessionStart" {
			return nil
		}
		return []string{s}
	case "hook_additional_context", "hook_system_message", "async_hook_response":
		var parts []string
		if json.Unmarshal(a.Content, &parts) == nil {
			out := parts[:0]
			for _, p := range parts {
				if strings.TrimSpace(p) != "" {
					out = append(out, p)
				}
			}
			return out
		}
		var s string
		if json.Unmarshal(a.Content, &s) == nil && s != "" {
			return []string{s}
		}
	}
	return nil
}

// inj is one hook injection in a transcript. Its command is known when the hook printed plain
// stdout (the hook_success record names it) and otherwise resolved at end of file by matching the
// text hash against a hook_success whose JSON stdout carried the same additionalContext.
type inj struct {
	key      string
	label    string
	hash     uint64
	tokens   int64
	carried  int64
	cost     float64
	rewrites int
	charged  bool // written to cache by its first reply
}

// stopTally counts a Stop hook's turns as sync (the turn waited, with a duration) or async.
type stopTally struct {
	sync, async int
	total, max  int64
}

type timing struct {
	fires int
	total int64
	max   int64
}

func hashText(s string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(strings.TrimSpace(s)))
	return h.Sum64()
}

var anon = regexp.MustCompile(`^command hook [0-9]+$`)

var envPrefix = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

// hookKeys caches hookKey: a log holds a few hundred distinct commands over hundreds of thousands of
// runs, and the redaction regexes dominate the report's CPU time without it.
var (
	hookKeysMu sync.Mutex
	hookKeys   = map[[2]string]string{}
)

const hookKeyCacheMax = 1 << 14

// hookKey names a hook by its event and command, with the directory dropped and secrets redacted.
func hookKey(event, cmd string) string {
	k := [2]string{event, cmd}
	hookKeysMu.Lock()
	v, ok := hookKeys[k]
	hookKeysMu.Unlock()
	if ok {
		return v
	}
	v = hookKeyUncached(event, cmd)
	hookKeysMu.Lock()
	if len(hookKeys) < hookKeyCacheMax {
		hookKeys[k] = v
	}
	hookKeysMu.Unlock()
	return v
}

func hookKeyUncached(event, cmd string) string {
	if cmd == "" || anon.MatchString(cmd) {
		return ""
	}
	// A command the wrapper installed reads "<path>/demurrage run -- '<original>'"; key on the original.
	if w, ok := splitWrapper(cmd); ok {
		cmd = w.orig
	}
	cmd = redactCmd(cmd) // a name read from a transcript was never logged, so it hasn't been redacted yet
	f := strings.Fields(cmd)
	for len(f) > 1 && envPrefix.MatchString(f[0]) {
		f = f[1:] // a leading NAME=value sets the hook's environment and doesn't name it
	}
	if !strings.HasPrefix(cmd, "plugin:") && len(f) > 0 {
		if b := filepath.Base(f[0]); b == "hook" || b == "run" {
			b = filepath.Base(filepath.Dir(filepath.Dir(f[0]))) + "/" + b // tool/bin/hook -> tool/hook
			f[0] = b
		} else {
			f[0] = b
		}
		if (f[0] == "python3" || f[0] == "env" || f[0] == "bash" || f[0] == "sh") && len(f) > 1 {
			f[1] = filepath.Base(f[1])
			f = f[1:]
		}
		cmd = strings.Join(f, " ")
	}
	return event + " | " + cmd
}

// jsonContext returns additionalContext from a hook's JSON stdout, or "".
func jsonContext(stdout string) string {
	s := strings.TrimSpace(stdout)
	if !strings.HasPrefix(s, "{") {
		return ""
	}
	var o struct {
		H struct {
			C string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if json.Unmarshal([]byte(s), &o) != nil {
		return ""
	}
	return o.H.C
}

const usageText = `demurrage: what each Claude Code hook costs.

usage:
  demurrage [-days N] [-top N] [-log FILE] [-labels]       report from transcripts and the hook log
  demurrage hooks [-days N] [-top N] [-log FILE]           the hook log as JSON, for an agent
  demurrage install [-apply] [-user-only] [-settings FILE] wrap command hooks; a dry run without -apply
  demurrage uninstall [-apply] [-user-only] [-settings FILE]
  demurrage run [--sync|--async] -- '<command>'            run one hook and log it; install writes this
  demurrage select list|on|off|check [flags]               switch wrapped hooks off and on
  demurrage export [-follow D] [-since D] [-log FILE]      send the hook log over OTLP
  demurrage dashboard up|down                              a local Grafana with the dashboard (Docker)
  demurrage mcp                                            serve the hook_report tool over stdio
  demurrage help | version

Flags take one dash or two. Run a subcommand with -h for its flags.
Exit codes: 0 ok, 1 failed, 2 bad usage. run returns the hook's own exit code.
select check exits 1 when it finds a problem.
`

// newFlags is a subcommand's flag set, with a usage line in place of flag's "Usage of".
func newFlags(name, synopsis string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: demurrage %s %s\n", name, synopsis)
		fs.PrintDefaults()
	}
	return fs
}

// flagExit is the exit code for a flag parse error: 0 for -h, which already printed the usage, else 2.
func flagExit(err error) int {
	if err == flag.ErrHelp {
		return 0
	}
	return 2
}

func main() {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "run":
			os.Exit(runHook(os.Args[2:]))
		case "select":
			os.Exit(selectCmd(os.Args[2:]))
		case "mcp":
			os.Exit(mcpCmd(os.Args[2:]))
		case "hooks":
			os.Exit(hooksCmd(os.Args[2:]))
		case "dashboard":
			os.Exit(dashboardCmd(os.Args[2:]))
		case "export":
			os.Exit(exportCmd(os.Args[2:]))
		case "install":
			os.Exit(installCmd(os.Args[2:], false))
		case "uninstall":
			os.Exit(installCmd(os.Args[2:], true))
		case "help", "-h", "-help", "--help":
			fmt.Print(usageText)
			return
		case "version":
			fmt.Println("demurrage", buildVersion())
			return
		default:
			if !strings.HasPrefix(os.Args[1], "-") {
				fmt.Fprintf(os.Stderr, "demurrage: unknown command %q\n\n%s", os.Args[1], usageText)
				os.Exit(2)
			}
		}
	}
	days := flag.Float64("days", 7, "days of transcripts and hook log to read")
	top := flag.Int("top", 25, "rows to print per table")
	flag.BoolVar(&showLabels, "labels", false, "name unmatched injections by the first 48 characters of their text (can print private text)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	logFile := flag.String("log", logPath(), "the hook log that demurrage run writes")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, usageText+"\nReport flags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Println("demurrage", buildVersion())
		return
	}

	home, _ := os.UserHomeDir()
	root := filepath.Join(home, ".claude", "projects")
	since := time.Now().Add(-time.Duration(*days * float64(24*time.Hour)))

	logAggs, logByHash, logLines := readLog(*logFile, since)
	st, side, files, sideFiles := scanTree(root, since, logByHash)
	hooks, timings, stopPhase, headless := st.hooks, st.timings, st.stopPhase, st.headless
	allInput, injections, resolved := st.allInput, st.injections, st.resolved

	type row struct {
		k string
		t *tally
	}
	var rows []row
	var totInj, totCar int64
	var totCost float64
	for k, t := range hooks {
		rows = append(rows, row{k, t})
		totInj += t.injected
		totCar += t.carried
		totCost += t.cost
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].t.cost > rows[j].t.cost })

	fmt.Printf("# Hook context cost, %d transcripts from the last %g days\n\n", files, *days)
	fmt.Printf("injected: tokens the hook put into context. carried: those tokens times the replies that re-read\n")
	fmt.Printf("them before compaction. cost: input-token equivalents (1 = one fresh input token): the first reply\n")
	fmt.Printf("pays the cache-write price from its own usage block, later replies pay %.1fx, and a reply that\n", readX)
	fmt.Printf("wrote more cache than it read pays the write price again (rewrites). Totals: injected %s, carried %s, cost %s.\n\n", human(totInj), human(totCar), human(int64(totCost)))
	fmt.Printf("%9s %9s %9s %6s %6s %8s  %s\n", "cost", "carried", "injected", "fires", "each", "rewrites", "hook")
	for i, r := range rows {
		if i >= *top {
			break
		}
		fmt.Printf("%9s %9s %9s %6d %6d %8d  %s\n", human(int64(r.t.cost)), human(r.t.carried), human(r.t.injected), r.t.fires, r.t.injected/int64(max(r.t.fires, 1)), r.t.rewrites, r.k)
	}

	fmt.Printf("\nAll replies in the window cost %s input-token equivalents on the input side (fresh + cache writes + cache reads, output excluded); hook injections are %.1f%% of that.\n", human(int64(allInput)), 100*totCost/max(allInput, 1))
	fmt.Printf("\ninjections matched to a command: %d of %d (rows starting '?' are labelled by their text)\n", resolved, injections)

	printSide(side, st, sideFiles, files, *top)

	printLog(logAggs, logLines, *top, *logFile)

	fmt.Printf("\n# Stop hooks the turn waited on, from stop_hook_summary\n\n")
	fmt.Printf("sync: turns where the hook ran in the foreground, with its duration. async: turns where it ran in the background.\n\n")
	type srow struct {
		k string
		s *stopTally
	}
	var srs []srow
	for k, s := range stopPhase {
		srs = append(srs, srow{k, s})
	}
	sort.Slice(srs, func(i, j int) bool { return srs[i].s.total > srs[j].s.total })
	fmt.Printf("%9s %8s %8s %6s %6s  %s\n", "waited", "mean ms", "max ms", "sync", "async", "hook")
	for i, r := range srs {
		if i >= *top {
			break
		}
		fmt.Printf("%8ds %8d %8d %6d %6d  %s\n", r.s.total/1000, r.s.total/int64(max(r.s.sync, 1)), r.s.max, r.s.sync, r.s.async, r.k)
	}

	fmt.Printf("\n# Hook latency from transcript durationMs (covers plugin hooks and the days before logging)\n\n")
	fmt.Printf("Covers hooks whose record carries a duration; a Stop hook's record may hold one hook of several.\n\n")
	type trow struct {
		k string
		t *timing
	}
	var trs []trow
	for k, t := range timings {
		trs = append(trs, trow{k, t})
	}
	sort.Slice(trs, func(i, j int) bool { return trs[i].t.total > trs[j].t.total })
	fmt.Printf("%9s %8s %8s %6s  %s\n", "total", "mean ms", "max ms", "fires", "hook")
	for i, r := range trs {
		if i >= *top {
			break
		}
		fmt.Printf("%8ds %8d %8d %6d  %s\n", r.t.total/1000, r.t.total/int64(r.t.fires), r.t.max, r.t.fires, r.k)
	}

	fmt.Printf("\n# Hooks that may call a model themselves\n\n")
	scanCommands(home)

	fmt.Printf("\n# Headless (claude -p / SDK) sessions, by working directory\n\n")
	if len(headless) == 0 {
		fmt.Println("none in this window")
	}
	type hrow struct {
		cwd string
		u   *usage
	}
	var hr []hrow
	for c, u := range headless {
		hr = append(hr, hrow{c, u})
	}
	sort.Slice(hr, func(i, j int) bool { return hr[i].u.Output+hr[i].u.CacheCreate > hr[j].u.Output+hr[j].u.CacheCreate })
	for i, h := range hr {
		if i >= *top {
			break
		}
		fmt.Printf("in %s  cache-write %s  cache-read %s  out %s  %s\n", human(h.u.Input), human(h.u.CacheCreate), human(h.u.CacheRead), human(h.u.Output), h.cwd)
	}
}

// Strings that mean a hook can spend model tokens on its own.
var modelMarkers = []string{
	"api.anthropic.com", "claude -p", "claude --print", "anthropic-version",
	"api.openai.com", "generativelanguage.googleapis.com", "api.mistral.ai",
	"openrouter.ai", "api.groq.com", "/v1/messages", "/v1/chat/completions",
}

func scanCommands(home string) {
	raw, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if os.IsNotExist(err) {
		fmt.Println("no ~/.claude/settings.json, so no user hooks to check")
		return
	}
	if err != nil {
		fmt.Println("can't read ~/.claude/settings.json:", err)
		return
	}
	var s struct {
		Hooks map[string][]struct {
			Hooks []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if json.Unmarshal(raw, &s) != nil {
		return
	}
	seen := map[string]bool{}
	for event, groups := range s.Hooks {
		for _, g := range groups {
			for _, h := range g.Hooks {
				if h.Type == "prompt" || h.Type == "agent" {
					fmt.Printf("%-18s %-8s runs a model by design (type %s)\n", event, "MODEL", h.Type)
					continue
				}
				exe := firstExecutable(h.Command)
				if exe == "" || seen[exe] {
					continue
				}
				seen[exe] = true
				if hits := markersIn(exe); len(hits) > 0 {
					fmt.Printf("%-18s %s\n    names: %s\n", event, exe, strings.Join(hits, ", "))
				}
			}
		}
	}
	fmt.Println("\n(only ~/.claude/settings.json; plugin and project hooks are not scanned. A hit means the")
	fmt.Println("file names a model endpoint, not that every run calls it.)")
}

func firstExecutable(cmd string) string {
	if w, ok := splitWrapper(cmd); ok {
		cmd = w.orig // the hook, not the demurrage binary that wraps it
	}
	for _, f := range strings.Fields(cmd) {
		f = strings.Trim(f, `'"`)
		if strings.Contains(f, "=") || f == "env" || f == "timeout" || digits.MatchString(f) && !strings.Contains(f, "/") {
			continue
		}
		if strings.HasPrefix(f, "~/") {
			home, _ := os.UserHomeDir()
			f = filepath.Join(home, f[2:])
		}
		if !strings.Contains(f, "/") {
			p, err := exec.LookPath(f)
			if err != nil {
				return ""
			}
			f = p
		}
		if st, err := os.Stat(f); err == nil && !st.IsDir() {
			return f
		}
		return ""
	}
	return ""
}

func markersIn(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var hits []string
	for _, m := range modelMarkers {
		if bytes.Contains(b, []byte(m)) {
			hits = append(hits, m)
		}
	}
	return hits
}

func human(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 1_000:
		return fmt.Sprintf("%.0fk", float64(n)/1e3)
	}
	return fmt.Sprint(n)
}

// stats accumulates what one or more transcripts say about hook cost.
type stats struct {
	hooks      map[string]*tally
	timings    map[string]*timing
	stopPhase  map[string]*stopTally
	headless   map[string]*usage
	allInput   float64 // input-side cost of every reply, for scale
	injections int
	resolved   int
}

func newStats() *stats {
	return &stats{hooks: map[string]*tally{}, timings: map[string]*timing{}, stopPhase: map[string]*stopTally{}, headless: map[string]*usage{}}
}

// scan reads one transcript. logByHash maps the hash of injected text to the hook that wrote it.
// Records written before since are skipped, because one long-lived session's file can hold weeks of
// history. An injection made before since is not counted even where a later reply re-reads it. A
// zero since keeps every record.
func (s *stats) scan(r io.Reader, logByHash map[uint64]string, since time.Time) {
	// Injections waiting to be charged for each later assistant turn in this segment.
	var open, all []*inj
	byText := map[uint64]string{}
	// One reply is written as one line per content block, all sharing message.id;
	// charge each reply once.
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, []byte(`"hook`)) && !bytes.Contains(line, []byte(`stop_hook_summary`)) && !bytes.Contains(line, []byte(`"usage"`)) &&
			!bytes.Contains(line, []byte(`compact_boundary`)) && !bytes.Contains(line, []byte(`sdk-cli`)) {
			continue
		}
		var r rec
		if json.Unmarshal(line, &r) != nil {
			continue
		}
		if r.Subtype == "compact_boundary" {
			open = open[:0]
			continue
		}
		if !since.IsZero() {
			if t, err := time.Parse(time.RFC3339Nano, r.Timestamp); err == nil && t.Before(since) {
				continue
			}
		}
		if r.Subtype == "stop_hook_summary" {
			// Every Stop hook the harness ran for this turn. Async hooks carry no duration.
			for _, h := range r.HookInfos {
				k := hookKey("Stop", h.Command)
				if k == "" {
					k = "Stop | command hook N"
				}
				sp := s.stopPhase[k]
				if sp == nil {
					sp = &stopTally{}
					s.stopPhase[k] = sp
				}
				if h.DurMs == nil {
					sp.async++
					continue
				}
				sp.sync++
				sp.total += *h.DurMs
				sp.max = max(sp.max, *h.DurMs)
			}
			continue
		}
		if r.Attachment != nil {
			a := r.Attachment
			key := ""
			if a.Type == "hook_success" {
				key = hookKey(a.HookEvent, a.Command)
				tk := key
				if tk == "" {
					tk = a.HookEvent + " | command hook N"
				}
				if a.DurMs != nil {
					tm := s.timings[tk]
					if tm == nil {
						tm = &timing{}
						s.timings[tk] = tm
					}
					tm.fires++
					tm.total += *a.DurMs
					tm.max = max(tm.max, *a.DurMs)
				}
				if c := jsonContext(a.Stdout); c != "" && key != "" {
					byText[hashText(c)] = key
				}
			}
			for _, t := range injectedParts(a) {
				in := &inj{key: key, label: label(a.HookEvent, t), hash: hashText(t), tokens: int64(len(t) / 4)}
				all = append(all, in)
				open = append(open, in)
			}
			continue
		}
		if r.Type == "assistant" && r.Message != nil && r.Message.Usage != nil {
			if id := r.Message.ID; id != "" {
				if seen[id] {
					continue
				}
				seen[id] = true
			}
			{
				u := r.Message.Usage
				s.allInput += float64(u.Input) + float64(u.CacheCreate)*u.writeX() + float64(u.CacheRead)*readX
			}
			for _, o := range open {
				o.carried += o.tokens
				u := r.Message.Usage
				switch {
				case !o.charged:
					o.charged = true
					o.cost += float64(o.tokens) * u.writeX()
				case u.missed():
					o.rewrites++
					o.cost += float64(o.tokens) * u.writeX()
				default:
					o.cost += float64(o.tokens) * readX
				}
			}
			if r.Entrypoint == "sdk-cli" {
				u := s.headless[r.Cwd]
				if u == nil {
					u = &usage{}
					s.headless[r.Cwd] = u
				}
				u.Input += r.Message.Usage.Input
				u.CacheCreate += r.Message.Usage.CacheCreate
				u.CacheRead += r.Message.Usage.CacheRead
				u.Output += r.Message.Usage.Output
			}
		}
	}
	for _, in := range all {
		s.injections++
		k := in.key
		if k == "" {
			k = byText[in.hash]
		}
		if k == "" {
			k = logByHash[in.hash]
		}
		if k != "" {
			s.resolved++
		} else {
			k = "? " + in.label
		}
		h := s.hooks[k]
		if h == nil {
			h = &tally{}
			s.hooks[k] = h
		}
		h.fires++
		h.injected += in.tokens
		h.carried += in.carried
		h.cost += in.cost
		h.rewrites += in.rewrites
	}
}

// scanTree scans every transcript under root modified since the cutoff. all covers every file;
// side covers only side-agent transcripts, which Claude Code writes under a "subagents" directory.
func scanTree(root string, since time.Time, logByHash map[uint64]string) (all, side *stats, files, sideFiles int) {
	all, side = newStats(), newStats()
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
			return nil
		}
		if info, e := d.Info(); e != nil || info.ModTime().Before(since) {
			return nil
		}
		f, e := os.Open(p)
		if e != nil {
			return nil
		}
		defer f.Close()
		one := newStats()
		one.scan(f, logByHash, since)
		files++
		all.merge(one)
		if isSideAgent(p) {
			sideFiles++
			side.merge(one)
		}
		return nil
	})
	return
}

func isSideAgent(path string) bool {
	return strings.Contains(filepath.ToSlash(path), "/subagents/")
}

// merge adds o's totals into s.
func (s *stats) merge(o *stats) {
	for k, t := range o.hooks {
		h := s.hooks[k]
		if h == nil {
			h = &tally{}
			s.hooks[k] = h
		}
		h.fires += t.fires
		h.injected += t.injected
		h.carried += t.carried
		h.cost += t.cost
		h.rewrites += t.rewrites
	}
	for k, t := range o.timings {
		m := s.timings[k]
		if m == nil {
			m = &timing{}
			s.timings[k] = m
		}
		m.fires += t.fires
		m.total += t.total
		m.max = max(m.max, t.max)
	}
	for k, t := range o.stopPhase {
		m := s.stopPhase[k]
		if m == nil {
			m = &stopTally{}
			s.stopPhase[k] = m
		}
		m.sync += t.sync
		m.async += t.async
		m.total += t.total
		m.max = max(m.max, t.max)
	}
	for k, u := range o.headless {
		m := s.headless[k]
		if m == nil {
			m = &usage{}
			s.headless[k] = m
		}
		m.Input += u.Input
		m.CacheCreate += u.CacheCreate
		m.CacheRead += u.CacheRead
		m.Output += u.Output
	}
	s.allInput += o.allInput
	s.injections += o.injections
	s.resolved += o.resolved
}

// printSide reports what hooks cost inside side agents, as a share of the whole.
func printSide(side, all *stats, sideFiles, files, top int) {
	fmt.Printf("\n# Side agents (transcripts under subagents/)\n\n")
	if sideFiles == 0 {
		fmt.Println("none in this window")
		return
	}
	var cost, allCost float64
	for _, t := range side.hooks {
		cost += t.cost
	}
	for _, t := range all.hooks {
		allCost += t.cost
	}
	fmt.Printf("%d of %d transcripts. Their replies are %.1f%% of all input-side spend. Hook injections inside them cost %s, which is %.1f%% of what they spend and %.1f%% of all hook cost.\n\n",
		sideFiles, files, 100*side.allInput/max(all.allInput, 1), human(int64(cost)), 100*cost/max(side.allInput, 1), 100*cost/max(allCost, 1))
	type row struct {
		k string
		t *tally
	}
	var rows []row
	for k, t := range side.hooks {
		rows = append(rows, row{k, t})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].t.cost > rows[j].t.cost })
	fmt.Printf("%9s %9s %6s  %s\n", "cost", "injected", "fires", "hook")
	for i, r := range rows {
		if i >= top {
			break
		}
		fmt.Printf("%9s %9s %6d  %s\n", human(int64(r.t.cost)), human(r.t.injected), r.t.fires, r.k)
	}
}
