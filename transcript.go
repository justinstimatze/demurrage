package main

// Reading Claude Code transcripts: record types, hook names and the scan that totals hook cost.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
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

// labelMax is how much of an unmatched injection's text names it under -labels.
const labelMax = 48

// maxRecord is the longest transcript line the scan reads; a longer one is skipped.
const maxRecord = 64 << 20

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
	if i := strings.IndexAny(t, "\n:—("); i > 0 && i < labelMax {
		t = t[:i]
	}
	if len(t) > labelMax {
		t = t[:labelMax]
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
	sc.Buffer(make([]byte, 1<<20), maxRecord)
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
