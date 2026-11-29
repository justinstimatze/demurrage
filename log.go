package main

// Reads the hook log that `demurrage run` writes (see wrap.go).

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

type logAgg struct {
	mode    string // "async", "sync", "mixed", or "" when the log can't say
	runs    int
	skipped int
	wall    []int64 // ms per run
	cpuMs   int64
	fail    int // nonzero exit other than a kill
	killed  int // exit 143 or 137: a timeout or an interrupt
	outB    int64
	ctxChrs int64
}

// readLog aggregates log lines at or after since, by hook key, and returns a map from the hash of
// each line's context text to its hook key, for naming transcript injections.
func readLog(path string, since time.Time) (map[string]*logAgg, map[uint64]string, int) {
	aggs := map[string]*logAgg{}
	byHash := map[uint64]string{}
	f, err := os.Open(path)
	if err != nil {
		return aggs, byHash, 0
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var r hookRun
		if json.Unmarshal(sc.Bytes(), &r) != nil {
			continue
		}
		if t, err := time.Parse(time.RFC3339Nano, r.TS); err != nil || t.Before(since) {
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
		a := aggs[key]
		if a == nil {
			a = &logAgg{}
			aggs[key] = a
		}
		if r.Skipped {
			a.skipped++ // the gate stopped it: it cost nothing and isn't a run
			continue
		}
		n++
		a.runs++
		switch {
		case r.Mode == "" || a.mode == r.Mode:
		case a.mode == "":
			a.mode = r.Mode
		default:
			a.mode = "mixed"
		}
		a.wall = append(a.wall, r.WallMs)
		a.cpuMs += r.UserMs + r.SysMs
		a.outB += int64(r.OutBytes)
		a.ctxChrs += int64(r.CtxChars)
		switch r.Exit {
		case 0:
		case 143, 137:
			a.killed++
		default:
			a.fail++
		}
		if r.CtxHash != "" {
			if h, err := strconv.ParseUint(r.CtxHash, 16, 64); err == nil {
				byHash[h] = key
			}
		}
	}
	return aggs, byHash, n
}

func printLog(aggs map[string]*logAgg, lines, top int, path string) {
	fmt.Printf("\n# Hook runs from the wrapper log (%s)\n\n", path)
	if lines == 0 {
		fmt.Println("no lines in this window; run `demurrage install --apply` to start logging")
		return
	}
	fmt.Printf("%d runs. wall is measured by the wrapper around the whole hook, so async and Stop hooks are covered.\n", lines)
	fmt.Printf("killed = exit 143/137 (timeout or interrupt); fail = any other nonzero exit, which includes deliberate blocks.\n\n")
	type row struct {
		k     string
		a     *logAgg
		total int64
	}
	var rows []row
	var off []string
	for k, a := range aggs {
		if len(a.wall) == 0 {
			// Every run in the window was skipped by `select`, so there is no timing to show.
			off = append(off, fmt.Sprintf("%s (%d skipped)", k, a.skipped))
			continue
		}
		var t int64
		for _, w := range a.wall {
			t += w
		}
		sort.Slice(a.wall, func(i, j int) bool { return a.wall[i] < a.wall[j] })
		rows = append(rows, row{k, a, t})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].total > rows[j].total })
	fmt.Printf("%8s %7s %8s %8s %8s %7s %5s %6s  %s\n", "total", "runs", "mean ms", "p95 ms", "max ms", "cpu s", "fail", "killed", "hook")
	for i, r := range rows {
		if i >= top {
			break
		}
		n := len(r.a.wall)
		fmt.Printf("%7ds %7d %8d %8d %8d %7d %5d %6d  %s\n", r.total/1000, n, r.total/int64(n),
			r.a.wall[min(n-1, n*95/100)], r.a.wall[n-1], r.a.cpuMs/1000, r.a.fail, r.a.killed, r.k)
	}
	if len(off) > 0 {
		sort.Strings(off)
		fmt.Printf("\nswitched off by select for the whole window: %s\n", strings.Join(off, ", "))
	}
}
