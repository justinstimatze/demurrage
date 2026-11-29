package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"encoding/json"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	"go.opentelemetry.io/otel/trace"
)

// exportCmd sends the wrapper log to an OpenTelemetry backend as one span per hook run.
// It runs outside the hook path, so exporting never adds latency to a hook.
func exportCmd(args []string) int {
	fs := newFlags("export", "[-follow D] [-since D] [-log FILE]")
	logFile := fs.String("log", logPath(), "the hook log that demurrage run writes")
	follow := fs.Duration("follow", 0, "keep running and export new lines every interval (for example 30s)")
	since := fs.Duration("since", 0, "skip runs older than this (for example 168h); 0 sends everything")
	if err := fs.Parse(args); err != nil {
		return flagExit(err)
	}
	if os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") == "" && os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") == "" {
		fmt.Fprintln(os.Stderr, "demurrage export: set OTEL_EXPORTER_OTLP_ENDPOINT (and OTEL_EXPORTER_OTLP_HEADERS if the backend needs them)")
		return 2
	}
	ctx := context.Background()
	exp, err := otlptracehttp.New(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "demurrage export:", err)
		return 1
	}
	defer exp.Shutdown(ctx)
	mexp, err := otlpmetrichttp.New(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, "demurrage export:", err)
		return 1
	}
	defer mexp.Shutdown(ctx)
	for {
		var cutoff time.Time
		if *since > 0 {
			cutoff = time.Now().Add(-*since)
		}
		n, err := exportOnce(ctx, exp, *logFile, cutoff)
		if err == nil {
			err = sendMetrics(ctx, mexp, *logFile, time.Now())
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "demurrage export:", err)
			if *follow == 0 {
				return 1
			}
		} else if n > 0 || *follow == 0 {
			fmt.Printf("exported %d hook runs\n", n)
		}
		if *follow == 0 {
			return 0
		}
		time.Sleep(*follow)
	}
}

// exportOnce exports the log lines written since the last successful export and records how far it got.
// Runs that started before cutoff are skipped but still counted as read; a zero cutoff keeps everything.
func exportOnce(ctx context.Context, exp sdktrace.SpanExporter, logFile string, cutoff time.Time) (int, error) {
	statePath := logFile + ".otlp-offset"
	f, err := os.Open(logFile)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	// The state is the byte offset plus a fingerprint of the file's first complete line. A
	// different fingerprint means the log was rotated or replaced, even if the new file is no shorter.
	head := make([]byte, 4096)
	hn, _ := f.ReadAt(head, 0)
	first := head[:hn]
	if i := bytes.IndexByte(first, '\n'); i >= 0 {
		first = first[:i]
	} else {
		first = nil // the first line is still being written
	}
	print := fmt.Sprintf("%x", sha256.Sum256(first))
	st := readState(statePath)
	if st.Print != print {
		st = exportState{Print: print}
	}
	if info, e := f.Stat(); e == nil && st.Offset > info.Size() {
		st.Offset = 0
	}
	if _, err := f.Seek(st.Offset, io.SeekStart); err != nil {
		return 0, err
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return 0, err
	}
	end := bytes.LastIndexByte(data, '\n') + 1 // leave a half-written line for the next run
	var runs []datedRun
	sc := bufio.NewScanner(bytes.NewReader(data[:end]))
	sc.Buffer(make([]byte, 0, 64*1024), 4<<20)
	for sc.Scan() {
		var r hookRun
		if json.Unmarshal(sc.Bytes(), &r) != nil || r.Skipped {
			continue // a skipped run never started, so there is nothing to send
		}
		if t, err := time.Parse(time.RFC3339Nano, r.TS); err == nil {
			runs = append(runs, datedRun{r, t})
		}
	}
	// A hook is logged when it ends, so a slow one lands after later prompts. Order by start.
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].start.Before(runs[j].start) })
	if st.Turns == nil {
		st.Turns = map[string][]time.Time{}
	}
	var stubs tracetest.SpanStubs
	for _, d := range runs {
		turn := st.assignTurn(d.r.Session, d.r.Event, d.start)
		if d.start.Before(cutoff) {
			continue
		}
		if sp, ok := spanFor(d.r, turn); ok {
			stubs = append(stubs, sp)
			st.addRun(d.r)
		}
	}
	st.prune(runs)
	for i := 0; i < len(stubs); i += 512 {
		j := min(i+512, len(stubs))
		if err := exp.ExportSpans(ctx, stubs[i:j].Snapshots()); err != nil {
			return i, err // the state stays put, so the next run resends this batch
		}
	}
	st.Offset += int64(end)
	if st.SeriesStart.IsZero() && len(st.Series) > 0 {
		st.SeriesStart = time.Now()
	}
	if err := writeState(statePath, st); err != nil {
		return len(stubs), err
	}
	return len(stubs), nil
}

type datedRun struct {
	r     hookRun
	start time.Time
}

// turnGap is how long after a turn's first UserPromptSubmit hook another one still belongs to the
// same turn. The wrapper starts a prompt's hooks together, so they begin within milliseconds.
const turnGap = 2 * time.Second

const turnsKept = 16

// exportState is where the exporter stopped, and the recent turn starts of each session.
type exportState struct {
	Offset int64                  `json:"offset"`
	Print  string                 `json:"print"`
	Turns  map[string][]time.Time `json:"turns,omitempty"`
	// Series holds the running metric totals; SeriesStart is when they began.
	Series      map[string]*series `json:"series,omitempty"`
	SeriesStart time.Time          `json:"series_start,omitzero"`
}

// assignTurn returns the start of the turn a run belongs to, or the zero time for a run before the
// session's first prompt. A UserPromptSubmit run more than turnGap after the turn's first one opens a new turn.
func (st *exportState) assignTurn(session, event string, start time.Time) time.Time {
	turns := st.Turns[session]
	if event == "UserPromptSubmit" && (len(turns) == 0 || start.Sub(turns[len(turns)-1]) > turnGap) {
		turns = append(turns, start)
		if len(turns) > turnsKept {
			turns = turns[len(turns)-turnsKept:]
		}
		st.Turns[session] = turns
	}
	for i := len(turns) - 1; i >= 0; i-- {
		if !turns[i].After(start) {
			return turns[i]
		}
	}
	return time.Time{}
}

// prune forgets sessions that have had no run for a week, so the state file stays small.
func (st *exportState) prune(runs []datedRun) {
	var newest time.Time
	for _, d := range runs {
		if d.start.After(newest) {
			newest = d.start
		}
	}
	for k, v := range st.Turns {
		if len(v) > 0 && newest.Sub(v[len(v)-1]) > 7*24*time.Hour {
			delete(st.Turns, k)
		}
	}
}

func readState(path string) exportState {
	var st exportState
	b, err := os.ReadFile(path)
	if err != nil {
		return st
	}
	if json.Unmarshal(b, &st) == nil {
		return st
	}
	// The earlier format was "<offset> <fingerprint>".
	if f := strings.Fields(string(b)); len(f) == 2 {
		n, _ := strconv.ParseInt(f[0], 10, 64)
		return exportState{Offset: n, Print: f[1]}
	}
	return exportState{}
}

func writeState(path string, st exportState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, b)
}

var otelResource = resource.NewWithAttributes(semconv.SchemaURL,
	semconv.ServiceName("demurrage"), semconv.ServiceVersion(buildVersion()))

// spanFor turns one log line into a span. All hooks of one turn share a trace id, so a backend
// shows a turn's hooks together; turn is the start of the turn's first prompt hook, or zero before it. The span carries the hook's name, never its full command line.
func spanFor(r hookRun, turn time.Time) (tracetest.SpanStub, bool) {
	start, err := time.Parse(time.RFC3339Nano, r.TS)
	if err != nil {
		return tracetest.SpanStub{}, false
	}
	var tid trace.TraceID
	copy(tid[:], md5Sum(r.Session, turn))
	var sid trace.SpanID
	h := sha256.Sum256([]byte(r.TS + "\x00" + r.Cmd))
	copy(sid[:], h[:8])
	name := hookKey(r.Event, r.Cmd)
	if r.Event == "" {
		name = strings.TrimPrefix(name, " | ") // older log lines lost their event name
	}
	attrs := []attribute.KeyValue{
		attribute.String("claude_code.hook.event", r.Event),
		attribute.String("claude_code.hook.name", name),
		attribute.String("claude_code.hook.async", asyncAttr(r.Mode)),
		attribute.Int("process.exit.code", r.Exit),
		attribute.Int64("demurrage.cpu_ms", r.UserMs+r.SysMs),
		attribute.Int64("demurrage.maxrss_kb", r.MaxRSSKB),
		attribute.Int("demurrage.out_bytes", r.OutBytes),
		attribute.Int("demurrage.ctx_chars", r.CtxChars),
	}
	if r.Session != "" {
		attrs = append(attrs, attribute.String("session.id", r.Session))
	}
	if r.Tool != "" {
		attrs = append(attrs, attribute.String("claude_code.tool.name", r.Tool))
	}
	stub := tracetest.SpanStub{
		Name: "hook " + name,
		SpanContext: trace.NewSpanContext(trace.SpanContextConfig{
			TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled,
		}),
		SpanKind:             trace.SpanKindInternal,
		StartTime:            start,
		EndTime:              start.Add(time.Duration(r.WallMs) * time.Millisecond),
		Attributes:           attrs,
		Resource:             otelResource,
		InstrumentationScope: instrumentationScope,
	}
	if killed(r.Exit) {
		stub.Status = sdktrace.Status{Code: codes.Error, Description: "hook killed or not found"}
	}
	return stub, true
}

// md5Sum derives a trace id from the session and the start of the turn, so one turn is one trace.
func md5Sum(session string, turn time.Time) []byte {
	if session == "" {
		session = "no-session"
	}
	key := session + "\x00"
	if !turn.IsZero() {
		key += turn.UTC().Format(time.RFC3339Nano)
	}
	h := md5.Sum([]byte(key))
	return h[:]
}

var instrumentationScope = instrumentation.Scope{Name: "github.com/justinstimatze/demurrage"}

// killed reports a hook that a timeout or interrupt ended (143, 137) or the shell couldn't find (127).
func killed(exit int) bool { return exit == 143 || exit == 137 || exit == 127 }
