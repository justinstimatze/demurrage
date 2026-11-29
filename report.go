package main

// The text report printed by `demurrage` with no subcommand.

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// reportCmd prints the text report: hook context cost from transcripts, then the hook log,
// Stop-hook waits, latency, model-calling hooks and headless sessions.
func reportCmd() int {
	days := flag.Float64("days", 7, "days of transcripts and hook log to read")
	top := flag.Int("top", 25, "rows to print per table")
	flag.BoolVar(&showLabels, "labels", false, fmt.Sprintf("name unmatched injections by the first %d characters of their text (can print private text)", labelMax))
	showVersion := flag.Bool("version", false, "print the version and exit")
	logFile := flag.String("log", logPath(), "the hook log that demurrage run writes")
	flag.Usage = func() {
		fmt.Fprint(os.Stderr, usageText+"\nReport flags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Println("demurrage", buildVersion())
		return 0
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
	return 0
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
