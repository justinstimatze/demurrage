package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"
)

// Thresholds for the findings in `demurrage hooks`. They are deliberately plain, so an agent reading a
// finding can check it against the numbers beside it.
const (
	groupGapMs     = 300       // hooks starting this close together are one event instance
	recentWindow   = time.Hour // the "recent" figure
	slowMeanMs     = 2000      // a foreground hook averaging more than this holds up its event
	slowTotalMs    = 60000     // ...and has added at least this much in the window
	failRate       = 0.2       // share of runs that exit nonzero, excluding kills
	failMinRuns    = 3
	ctxPerRunChars = 2000 // characters a hook injects per run, on average
	ctxMinRuns     = 10
)

type hookReport struct {
	Event    string    `json:"event"`
	Hook     string    `json:"hook"`
	Mode     string    `json:"mode"` // async, sync, mixed, or unknown
	Runs     int       `json:"runs"`
	WallMs   wallStats `json:"wall_ms"`
	CPUMs    int64     `json:"cpu_ms"`
	CtxChars int64     `json:"ctx_chars"`
	Failed   int       `json:"failed"`
	Killed   int       `json:"killed"`
	// HeldUpMs is the time this hook added to its event's wait: across the events where it was the
	// slowest foreground hook, how much longer it took than the next slowest. Hooks in one event run
	// in parallel, so only the slowest one delays anything.
	HeldUpMs int64 `json:"held_up_ms"`
	Slowest  int   `json:"slowest_in_event"`
	// Skipped counts runs the gate stopped in the window: switched off by a selection rule.
	Skipped int `json:"skipped,omitempty"`
	// Recent covers the last hour, so a fix or a regression shows before the window average moves.
	Recent   *recentStats `json:"recent,omitempty"`
	Findings []finding    `json:"findings,omitempty"`
}

type recentStats struct {
	Hours  float64 `json:"hours"`
	Runs   int     `json:"runs"`
	MeanMs int64   `json:"mean_ms"`
	P95Ms  int64   `json:"p95_ms"`
	Async  int     `json:"async,omitempty"` // runs in the last hour that ran async
}

// eventReport is how long a whole event made the session wait: per event instance, its slowest
// foreground hook.
type eventReport struct {
	Event     string    `json:"event"`
	Instances int       `json:"instances"`
	WaitMs    wallStats `json:"wait_ms"`
}

type wallStats struct {
	Total int64 `json:"total"`
	Mean  int64 `json:"mean"`
	P95   int64 `json:"p95"`
	Max   int64 `json:"max"`
}

type finding struct {
	Rule    string `json:"rule"`
	Message string `json:"message"`
}

type hooksOut struct {
	Log      string        `json:"log"`
	Since    string        `json:"since"`
	Runs     int           `json:"runs"`
	Method   string        `json:"method"`
	Events   []eventReport `json:"events"`
	Hooks    []hookReport  `json:"hooks"`
	Findings int           `json:"findings"`
	Notes    []string      `json:"notes,omitempty"`
	// Unwrapped lists hooks in committed project settings files, which the wrapper can't measure.
	Unwrapped []unwrappedHook `json:"unwrapped"`
}

// hooksCmd prints the hook log as JSON for an agent to read: one entry per hook, sorted by the time
// it held up turns and then by total wall time, with the findings that apply to it.
func hooksCmd(args []string) int {
	fs := newFlags("hooks", "[-days N] [-top N] [-log FILE]")
	days := fs.Float64("days", 1, "days of the hook log to read")
	top := fs.Int("top", 25, "hooks to print, by time held up and then total wall time")
	logFile := fs.String("log", logPath(), "the hook log that demurrage run writes")
	if err := fs.Parse(args); err != nil {
		return flagExit(err)
	}
	out := buildHooksReport(*logFile, *days, *top)
	home, _ := os.UserHomeDir()
	out.Unwrapped = unwrappedHooks(home)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false) // print <redacted> as written, not as \u003c...
	if err := enc.Encode(out); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

// buildHooksReport reads the last `days` days of the hook log into the report both `demurrage hooks`
// and the MCP tool return.
func buildHooksReport(logFile string, days float64, top int) hooksOut {
	since := time.Now().Add(-time.Duration(days * float64(24*time.Hour)))
	aggs, _, n := readLog(logFile, since)
	out := hooksOut{Log: logFile, Since: since.UTC().Format(time.RFC3339), Runs: n, Hooks: []hookReport{}, Events: []eventReport{}, Unwrapped: []unwrappedHook{},
		Method: fmt.Sprintf("hooks of one event are taken to be one instance when they start within %d ms of each other in the same session, and an instance waits for its slowest foreground hook", groupGapMs)}
	cp := criticalPaths(logFile, since, time.Now().Add(-recentWindow))
	out.Events = cp.events
	unknown := 0
	for key, a := range aggs {
		if a.runs == 0 { // only skipped runs: the hook never started in this window
			ev := ""
			if i := indexByte(key, '|'); i > 1 {
				ev = key[:i-1]
			}
			out.Hooks = append(out.Hooks, hookReport{Event: ev, Hook: key, Mode: "unknown", Skipped: a.skipped})
			continue
		}
		sort.Slice(a.wall, func(i, j int) bool { return a.wall[i] < a.wall[j] })
		var total int64
		for _, w := range a.wall {
			total += w
		}
		r := hookReport{Hook: key, Mode: a.mode, Runs: a.runs, CPUMs: a.cpuMs, CtxChars: a.ctxChrs, Failed: a.fail, Killed: a.killed, Skipped: a.skipped,
			WallMs: wallStats{Total: total, Mean: total / int64(a.runs), P95: a.wall[min(a.runs-1, a.runs*95/100)], Max: a.wall[a.runs-1]}}
		if i := indexByte(key, '|'); i > 1 {
			r.Event = key[:i-1]
		}
		r.HeldUpMs, r.Slowest, r.Recent = cp.held[key], cp.slowest[key], cp.recent[key]
		if r.Mode == "" {
			r.Mode = "unknown"
			unknown++
		}
		r.Findings = findingsFor(r)
		out.Findings += len(r.Findings)
		out.Hooks = append(out.Hooks, r)
	}
	sort.Slice(out.Hooks, func(i, j int) bool {
		return out.Hooks[i].HeldUpMs > out.Hooks[j].HeldUpMs || out.Hooks[i].HeldUpMs == out.Hooks[j].HeldUpMs && out.Hooks[i].WallMs.Total > out.Hooks[j].WallMs.Total
	})
	if len(out.Hooks) > top {
		out.Hooks = out.Hooks[:top]
	}
	if n == 0 {
		out.Notes = append(out.Notes, "no runs in this window; `demurrage install --apply` starts the log")
	}
	if unknown > 0 {
		out.Notes = append(out.Notes, fmt.Sprintf("%d hooks have mode unknown: they were wrapped before the wrapper recorded async, so run `demurrage install --apply` again and a foreground hook can be told from an async one", unknown))
	}
	return out
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

func findingsFor(r hookReport) []finding {
	var fs []finding
	mean := r.WallMs.Mean
	fixed := false
	if r.Recent != nil && r.Recent.Runs >= 3 {
		mean = r.Recent.MeanMs                  // judge by the last hour, so a hook that was fixed stops being reported
		fixed = r.Recent.Async == r.Recent.Runs // made async: every recent run left the turn alone
	}
	if r.Mode != "async" && !fixed && mean > slowMeanMs && r.HeldUpMs >= slowTotalMs {
		fs = append(fs, finding{"slow-foreground", fmt.Sprintf("averages %d ms (window %d ms over %d runs) and held up %s by %d s; async would take it off the turn if nothing waits on its output", mean, r.WallMs.Mean, r.Runs, r.Event, r.HeldUpMs/1000)})
	}
	if r.Killed > 0 {
		fs = append(fs, finding{"killed", fmt.Sprintf("%d of %d runs were killed by a timeout or interrupt (exit 143 or 137)", r.Killed, r.Runs)})
	}
	if r.Failed >= failMinRuns && float64(r.Failed)/float64(r.Runs) >= failRate {
		fs = append(fs, finding{"failing", fmt.Sprintf("%d of %d runs exited nonzero, which includes deliberate blocks", r.Failed, r.Runs)})
	}
	if r.Runs >= ctxMinRuns && r.CtxChars/int64(r.Runs) >= ctxPerRunChars {
		fs = append(fs, finding{"context-heavy", fmt.Sprintf("injects %d characters per run on average, re-read on later turns", r.CtxChars/int64(r.Runs))})
	}
	return fs
}

type criticalPath struct {
	events  []eventReport
	held    map[string]int64
	slowest map[string]int
	recent  map[string]*recentStats
}

type runRef struct {
	key, group string
	start      int64 // ms since the epoch
	wall       int64
	async      bool
	unknown    bool // logged by an older wrapper that recorded no mode
}

// criticalPaths reads the log a second time to work out, per event instance, which foreground hook
// the session waited for. recentSince bounds the "recent" figure.
func criticalPaths(path string, since, recentSince time.Time) criticalPath {
	cp := criticalPath{events: []eventReport{}, held: map[string]int64{}, slowest: map[string]int{}, recent: map[string]*recentStats{}}
	f, err := os.Open(path)
	if err != nil {
		return cp
	}
	defer f.Close()
	var refs []runRef
	asyncKeys := map[string]bool{} // a hook seen async is async in its runs logged without a mode too
	recentWalls := map[string][]int64{}
	recentAsync := map[string]int{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var r hookRun
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, r.TS)
		if err != nil || t.Before(since) {
			continue
		}
		ev := r.Event
		if ev == "" {
			ev = "(no event)"
		}
		key := hookKey(ev, r.Cmd)
		if key == "" {
			key = ev + " | " + r.Cmd
		}
		if r.Mode == "async" {
			asyncKeys[key] = true
		}
		if r.Skipped {
			continue
		}
		refs = append(refs, runRef{key: key, group: r.Session + "\x00" + ev + "\x00" + r.Tool, start: t.UnixMilli(), wall: r.WallMs, async: r.Mode == "async", unknown: r.Mode == ""})
		if !t.Before(recentSince) {
			recentWalls[key] = append(recentWalls[key], r.WallMs)
			if r.Mode == "async" {
				recentAsync[key]++
			}
		}
	}
	for k, w := range recentWalls {
		sort.Slice(w, func(i, j int) bool { return w[i] < w[j] })
		var tot int64
		for _, x := range w {
			tot += x
		}
		cp.recent[k] = &recentStats{Hours: recentWindow.Hours(), Runs: len(w), MeanMs: tot / int64(len(w)), P95Ms: w[min(len(w)-1, len(w)*95/100)], Async: recentAsync[k]}
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].group != refs[j].group {
			return refs[i].group < refs[j].group
		}
		return refs[i].start < refs[j].start
	})
	waits := map[string][]int64{}
	for i := 0; i < len(refs); {
		j := i + 1
		for j < len(refs) && refs[j].group == refs[i].group && refs[j].start-refs[i].start <= groupGapMs {
			j++
		}
		var top, second int64 = -1, 0
		topKey := ""
		for _, r := range refs[i:j] {
			if r.async || r.unknown && asyncKeys[r.key] {
				continue
			}
			switch {
			case r.wall > top:
				second, top, topKey = max(top, 0), r.wall, r.key
			case r.wall > second:
				second = r.wall
			}
		}
		if topKey != "" {
			cp.held[topKey] += top - second
			cp.slowest[topKey]++
			ev := refs[i].key[:max(indexByte(refs[i].key, '|')-1, 0)]
			waits[ev] = append(waits[ev], top)
		}
		i = j
	}
	for ev, w := range waits {
		sort.Slice(w, func(i, j int) bool { return w[i] < w[j] })
		var tot int64
		for _, x := range w {
			tot += x
		}
		cp.events = append(cp.events, eventReport{Event: ev, Instances: len(w), WaitMs: wallStats{Total: tot, Mean: tot / int64(len(w)), P95: w[min(len(w)-1, len(w)*95/100)], Max: w[len(w)-1]}})
	}
	sort.Slice(cp.events, func(i, j int) bool { return cp.events[i].WaitMs.Total > cp.events[j].WaitMs.Total })
	return cp
}
