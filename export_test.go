package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetrichttp"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	collectormetrics "go.opentelemetry.io/proto/otlp/collector/metrics/v1"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// otlpSink is a fake OTLP/HTTP collector that records every span it receives.
type otlpSink struct {
	mu    sync.Mutex
	spans []*tracepb.Span
	mets  []*metricspb.Metric
	fail  bool
	srv   *httptest.Server
}

func newSink(t *testing.T) *otlpSink {
	t.Helper()
	s := &otlpSink{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.fail {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		var body io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Errorf("gzip: %v", err)
				return
			}
			body = gz
		}
		b, _ := io.ReadAll(body)
		if strings.HasSuffix(r.URL.Path, "/v1/metrics") {
			var mreq collectormetrics.ExportMetricsServiceRequest
			if err := proto.Unmarshal(b, &mreq); err != nil {
				t.Errorf("decode metrics: %v", err)
				return
			}
			for _, rm := range mreq.ResourceMetrics {
				for _, sm := range rm.ScopeMetrics {
					s.mets = append(s.mets, sm.Metrics...)
				}
			}
			w.Header().Set("Content-Type", "application/x-protobuf")
			w.WriteHeader(http.StatusOK)
			return
		}
		var req collector.ExportTraceServiceRequest
		if err := proto.Unmarshal(b, &req); err != nil {
			t.Errorf("decode: %v", err)
			return
		}
		for _, rs := range req.ResourceSpans {
			for _, ss := range rs.ScopeSpans {
				s.spans = append(s.spans, ss.Spans...)
			}
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *otlpSink) metrics() []*metricspb.Metric {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*metricspb.Metric(nil), s.mets...)
}

func (s *otlpSink) got() []*tracepb.Span {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*tracepb.Span(nil), s.spans...)
}

func attrMap(sp *tracepb.Span) map[string]string {
	m := map[string]string{}
	for _, kv := range sp.Attributes {
		m[kv.Key] = kv.Value.String()
	}
	return m
}

func writeRuns(t *testing.T, path string, runs ...hookRun) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, r := range runs {
		b, _ := json.Marshal(r)
		f.Write(append(b, '\n'))
	}
}

func run(ts, session, event, cmd string, wall int64, exit int) hookRun {
	return hookRun{TS: ts, Session: session, Event: event, Cmd: cmd, WallMs: wall, UserMs: 30, SysMs: 12, MaxRSSKB: 2048, Exit: exit, OutBytes: 10, CtxChars: 400}
}

func testExporter(t *testing.T, s *otlpSink) *otlptrace.Exporter {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", s.srv.URL)
	exp, err := otlptracehttp.New(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { exp.Shutdown(context.Background()) })
	return exp
}

func TestSpanFor(t *testing.T) {
	r := run("2026-11-28T10:00:00.5Z", "sess-1", "Stop", "/home/u/go/bin/demurrage run -- "+shQuote("python3 /a/slow_hook.py stop"), 2500, 0)
	r.Tool = "Bash"
	sp, ok := spanFor(r, time.Time{})
	if !ok {
		t.Fatal("not ok")
	}
	if sp.Name != "hook Stop | slow_hook.py stop" {
		t.Errorf("name %q", sp.Name)
	}
	if got := sp.EndTime.Sub(sp.StartTime).Milliseconds(); got != 2500 {
		t.Errorf("duration %d", got)
	}
	if !sp.SpanContext.TraceID().IsValid() || !sp.SpanContext.SpanID().IsValid() {
		t.Error("invalid ids")
	}
	got := map[string]string{}
	for _, kv := range sp.Attributes {
		got[string(kv.Key)] = kv.Value.String()
	}
	want := map[string]string{
		"claude_code.hook.event": "Stop", "claude_code.hook.name": "Stop | slow_hook.py stop",
		"process.exit.code": "0", "demurrage.cpu_ms": "42", "demurrage.maxrss_kb": "2048",
		"demurrage.out_bytes": "10", "demurrage.ctx_chars": "400", "session.id": "sess-1", "claude_code.tool.name": "Bash",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("attr %s = %q, want %q", k, got[k], v)
		}
	}
	for k, v := range got {
		if strings.Contains(v, "/a/slow_hook.py") || strings.Contains(k, "cmd") {
			t.Errorf("the full command leaked into attribute %s=%q", k, v)
		}
	}
	if sp.Status.Code != 0 {
		t.Errorf("status %v", sp.Status)
	}
}

func TestSpanForTraceIDsAndStatus(t *testing.T) {
	a, _ := spanFor(run("2026-11-28T10:00:00Z", "s1", "Stop", "x", 1, 0), time.Time{})
	b, _ := spanFor(run("2026-11-28T10:00:01Z", "s1", "Stop", "y", 1, 0), time.Time{})
	c, _ := spanFor(run("2026-11-28T10:00:00Z", "s2", "Stop", "x", 1, 0), time.Time{})
	if a.SpanContext.TraceID() != b.SpanContext.TraceID() {
		t.Error("one session and turn should be one trace")
	}
	turn := time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)
	if d, _ := spanFor(run("2026-11-28T10:00:00Z", "s1", "Stop", "x", 1, 0), turn); d.SpanContext.TraceID() == a.SpanContext.TraceID() {
		t.Error("a later turn shares the pre-prompt trace")
	}
	if a.SpanContext.TraceID() == c.SpanContext.TraceID() {
		t.Error("two sessions share a trace")
	}
	if a.SpanContext.SpanID() == b.SpanContext.SpanID() {
		t.Error("span ids collide")
	}
	if n, _ := spanFor(run("2026-11-28T10:00:00Z", "", "Stop", "x", 1, 0), time.Time{}); !n.SpanContext.TraceID().IsValid() {
		t.Error("a run without a session needs a valid trace id")
	}
	for exit, wantErr := range map[int]bool{0: false, 1: false, 2: false, 143: true, 137: true, 127: true} {
		sp, _ := spanFor(run("2026-11-28T10:00:00Z", "s", "Stop", "x", 1, exit), time.Time{})
		if (sp.Status.Code != 0) != wantErr {
			t.Errorf("exit %d: status %v, want error=%v", exit, sp.Status, wantErr)
		}
	}
	if _, ok := spanFor(run("not a time", "s", "Stop", "x", 1, 0), time.Time{}); ok {
		t.Error("a bad timestamp should be skipped")
	}
}

func TestExportOnceSendsOnlyNewLines(t *testing.T) {
	s := newSink(t)
	exp := testExporter(t, s)
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	writeRuns(t, log,
		run("2026-11-28T10:00:00Z", "s1", "Stop", "python3 /a/one.py", 100, 0),
		run("2026-11-28T10:00:01Z", "s1", "UserPromptSubmit", "python3 /a/two.py", 200, 0))
	ctx := context.Background()

	n, err := exportOnce(ctx, exp, log, time.Time{})
	if err != nil || n != 2 || len(s.got()) != 2 {
		t.Fatalf("first export: n=%d err=%v spans=%d", n, err, len(s.got()))
	}
	n, err = exportOnce(ctx, exp, log, time.Time{})
	if err != nil || n != 0 || len(s.got()) != 2 {
		t.Fatalf("second export resent lines: n=%d err=%v spans=%d", n, err, len(s.got()))
	}
	writeRuns(t, log, run("2026-11-28T10:00:02Z", "s2", "Stop", "python3 /a/three.py", 300, 143))
	n, err = exportOnce(ctx, exp, log, time.Time{})
	if err != nil || n != 1 || len(s.got()) != 3 {
		t.Fatalf("third export: n=%d err=%v spans=%d", n, err, len(s.got()))
	}
	last := s.got()[2]
	if last.Name != "hook Stop | three.py" || attrMap(last)["process.exit.code"] == "" {
		t.Errorf("span %q %v", last.Name, attrMap(last))
	}
	if last.Status == nil || last.Status.Code != tracepb.Status_STATUS_CODE_ERROR {
		t.Errorf("a killed hook should be an error span: %v", last.Status)
	}
}

func TestExportOnceLeavesAPartialLineAndSkipsGarbage(t *testing.T) {
	s := newSink(t)
	exp := testExporter(t, s)
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	writeRuns(t, log, run("2026-11-28T10:00:00Z", "s", "Stop", "python3 /a/one.py", 1, 0))
	f, _ := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("this is not json\n")
	f.WriteString(`{"ts":"2026-11-28T10:00:05Z","cmd":"half`) // a line still being written
	f.Close()

	n, err := exportOnce(context.Background(), exp, log, time.Time{})
	if err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	f, _ = os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`","wall_ms":5,"exit":0}` + "\n")
	f.Close()
	n, err = exportOnce(context.Background(), exp, log, time.Time{})
	if err != nil || n != 1 || len(s.got()) != 2 {
		t.Fatalf("the finished line was not exported: n=%d err=%v spans=%d", n, err, len(s.got()))
	}
}

func TestExportOnceRetriesAfterAFailureAndSurvivesRotation(t *testing.T) {
	s := newSink(t)
	exp := testExporter(t, s)
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	writeRuns(t, log, run("2026-11-28T10:00:00Z", "s", "Stop", "python3 /a/one.py", 1, 0))

	s.mu.Lock()
	s.fail = true
	s.mu.Unlock()
	if _, err := exportOnce(context.Background(), exp, log, time.Time{}); err == nil {
		t.Fatal("a failing collector should return an error")
	}
	if _, err := os.Stat(log + ".otlp-offset"); err == nil {
		t.Error("the offset moved although nothing was delivered")
	}
	s.mu.Lock()
	s.fail = false
	s.mu.Unlock()
	if n, err := exportOnce(context.Background(), exp, log, time.Time{}); err != nil || n != 1 {
		t.Fatalf("retry: n=%d err=%v", n, err)
	}

	os.Remove(log)
	writeRuns(t, log, run("2026-11-28T11:00:00Z", "s", "Stop", "python3 /a/new.py", 1, 0))
	if n, err := exportOnce(context.Background(), exp, log, time.Time{}); err != nil || n != 1 {
		t.Fatalf("after rotation: n=%d err=%v", n, err)
	}
}

func TestExportOnceMissingLog(t *testing.T) {
	s := newSink(t)
	exp := testExporter(t, s)
	if _, err := exportOnce(context.Background(), exp, filepath.Join(t.TempDir(), "none.jsonl"), time.Time{}); err == nil {
		t.Error("expected an error for a missing log")
	}
}

func TestExportBatchesLargeLogs(t *testing.T) {
	s := newSink(t)
	exp := testExporter(t, s)
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	var runs []hookRun
	for i := 0; i < 1300; i++ {
		runs = append(runs, run("2026-11-28T10:00:00Z", "s", "Stop", "python3 /a/b.py "+strings.Repeat("x", i%7), 1, 0))
	}
	writeRuns(t, log, runs...)
	if n, err := exportOnce(context.Background(), exp, log, time.Time{}); err != nil || n != 1300 || len(s.got()) != 1300 {
		t.Fatalf("n=%d err=%v spans=%d", n, err, len(s.got()))
	}
}

func TestExportCommandEndToEnd(t *testing.T) {
	s := newSink(t)
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	writeRuns(t, log, run("2026-11-28T10:00:00Z", "s", "Stop", "python3 /a/one.py", 50, 0))

	cmd := exec.Command(builtBin, "export", "-log", log)
	cmd.Env = append(os.Environ(), "OTEL_EXPORTER_OTLP_ENDPOINT="+s.srv.URL)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "exported 1 hook runs") {
		t.Fatalf("out %q err %v", out, err)
	}
	if len(s.got()) != 1 {
		t.Errorf("spans %d", len(s.got()))
	}

	cmd = exec.Command(builtBin, "export", "-log", log)
	cmd.Env = append(filterEnv(os.Environ(), "OTEL_EXPORTER_OTLP"), "HOME="+t.TempDir())
	out, err = cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 2 || !strings.Contains(string(out), "OTEL_EXPORTER_OTLP_ENDPOINT") {
		t.Errorf("no endpoint: out %q err %v", out, err)
	}
}

func filterEnv(env []string, prefix string) []string {
	var out []string
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}

func TestSpanForWithoutEvent(t *testing.T) {
	sp, _ := spanFor(run("2026-11-28T10:00:00Z", "s", "", "python3 /a/old.py --hook", 1, 0), time.Time{})
	if sp.Name != "hook old.py --hook" {
		t.Errorf("name %q", sp.Name)
	}
}

func TestExportSinceSkipsOldRunsButAdvances(t *testing.T) {
	s := newSink(t)
	exp := testExporter(t, s)
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	writeRuns(t, log,
		run("2020-01-01T00:00:00Z", "s", "Stop", "python3 /a/old.py", 1, 0),
		run("2026-11-28T10:00:00Z", "s", "Stop", "python3 /a/new.py", 1, 0))
	cutoff := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if n, err := exportOnce(context.Background(), exp, log, cutoff); err != nil || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if sp := s.got(); len(sp) != 1 || sp[0].Name != "hook Stop | new.py" {
		t.Errorf("spans %v", sp)
	}
	if n, _ := exportOnce(context.Background(), exp, log, time.Time{}); n != 0 {
		t.Errorf("the skipped old run came back: n=%d", n)
	}
}

func traceIDs(spans []*tracepb.Span) map[string]string {
	m := map[string]string{}
	for _, sp := range spans {
		m[sp.Name] = string(sp.TraceId)
	}
	return m
}

func TestTurnsBecomeTraces(t *testing.T) {
	s := newSink(t)
	exp := testExporter(t, s)
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	// Appended in the order the hooks ended: the slow Stop hook of turn 1 lands after turn 2's prompt hooks.
	writeRuns(t, log,
		run("2026-11-28T10:00:00Z", "s", "SessionStart", "python3 /a/boot.py", 5, 0),
		run("2026-11-28T10:01:00.000Z", "s", "UserPromptSubmit", "python3 /a/p1.py", 5, 0),
		run("2026-11-28T10:01:00.800Z", "s", "UserPromptSubmit", "python3 /a/p1b.py", 5, 0),
		run("2026-11-28T10:01:20Z", "s", "PreToolUse", "python3 /a/tool1.py", 5, 0),
		run("2026-11-28T10:02:00Z", "s", "UserPromptSubmit", "python3 /a/p2.py", 5, 0),
		run("2026-11-28T10:01:30Z", "s", "Stop", "python3 /a/stop1.py", 40000, 0),
		run("2026-11-28T10:02:30Z", "s", "Stop", "python3 /a/stop2.py", 5, 0),
		run("2026-11-28T10:01:10Z", "other", "UserPromptSubmit", "python3 /a/p9.py", 5, 0))
	if n, err := exportOnce(context.Background(), exp, log, time.Time{}); err != nil || n != 8 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	ids := traceIDs(s.got())
	same := func(a, b string) {
		t.Helper()
		if ids["hook "+a] != ids["hook "+b] {
			t.Errorf("%s and %s should share a trace", a, b)
		}
	}
	differ := func(a, b string) {
		t.Helper()
		if ids["hook "+a] == ids["hook "+b] {
			t.Errorf("%s and %s should be separate traces", a, b)
		}
	}
	same("UserPromptSubmit | p1.py", "UserPromptSubmit | p1b.py")
	same("UserPromptSubmit | p1.py", "PreToolUse | tool1.py")
	same("UserPromptSubmit | p1.py", "Stop | stop1.py") // started in turn 1 although logged after turn 2's prompt
	same("UserPromptSubmit | p2.py", "Stop | stop2.py")
	differ("UserPromptSubmit | p1.py", "UserPromptSubmit | p2.py")
	differ("SessionStart | boot.py", "UserPromptSubmit | p1.py")
	if len(ids) != 8 {
		t.Errorf("distinct span names %d", len(ids))
	}
}

func TestTurnsSurviveAcrossExports(t *testing.T) {
	s := newSink(t)
	exp := testExporter(t, s)
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	writeRuns(t, log, run("2026-11-28T10:01:00Z", "s", "UserPromptSubmit", "python3 /a/p1.py", 5, 0))
	exportOnce(context.Background(), exp, log, time.Time{})
	writeRuns(t, log, run("2026-11-28T10:01:30Z", "s", "Stop", "python3 /a/stop1.py", 5, 0))
	exportOnce(context.Background(), exp, log, time.Time{})
	ids := traceIDs(s.got())
	if ids["hook UserPromptSubmit | p1.py"] != ids["hook Stop | stop1.py"] {
		t.Error("a Stop hook exported later lost its turn")
	}
}

func TestAssignTurnKeepsRecentTurnsOnly(t *testing.T) {
	st := exportState{Turns: map[string][]time.Time{}}
	base := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 40; i++ {
		st.assignTurn("s", "UserPromptSubmit", base.Add(time.Duration(i)*time.Minute))
	}
	if n := len(st.Turns["s"]); n != turnsKept {
		t.Errorf("kept %d turns", n)
	}
	st.prune([]datedRun{{start: base.Add(30 * 24 * time.Hour)}})
	if len(st.Turns) != 0 {
		t.Error("a session idle for a week should be forgotten")
	}
}

func TestStateReadsAndAnUnreadableOneStartsOver(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s")
	os.WriteFile(p, []byte(`{"offset":1234,"print":"abcdef"}`), 0o600)
	if st := readState(p); st.Offset != 1234 || st.Print != "abcdef" {
		t.Errorf("state %+v", st)
	}
	os.WriteFile(p, []byte("garbage"), 0o600)
	if st := readState(p); st.Offset != 0 {
		t.Errorf("state %+v", st)
	}
}

func TestAddRunBucketsAndTotals(t *testing.T) {
	var st exportState
	st.addRun(run("2026-11-28T10:00:00Z", "s", "Stop", "python3 /a/h.py", 20, 0))      // 0.02 s
	st.addRun(run("2026-11-28T10:00:01Z", "s", "Stop", "python3 /a/h.py", 30000, 143)) // 30 s, killed
	st.addRun(run("2026-11-28T10:00:02Z", "s", "Stop", "python3 /a/h.py", 500000, 0))  // 500 s, past the last bound
	st.addRun(run("2026-11-28T10:00:03Z", "s", "UserPromptSubmit", "python3 /a/h.py", 5, 0))
	if len(st.Series) != 2 {
		t.Fatalf("series %d, want one per event", len(st.Series))
	}
	s := st.Series["Stop\x00Stop | h.py\x00"]
	if s == nil || s.Count != 3 || s.Killed != 1 || !near(s.Sum, 530.02) || s.Ctx != 1200 || !near(s.CPU, 3*0.042) {
		t.Fatalf("series %+v", s)
	}
	var total uint64
	for _, b := range s.Buckets {
		total += b
	}
	if total != 3 || s.Buckets[1] != 1 || s.Buckets[len(durationBounds)] != 1 {
		t.Errorf("buckets %v", s.Buckets)
	}
	if s.Buckets[sortIndex(30)] != 1 {
		t.Errorf("30 s landed in the wrong bucket: %v", s.Buckets)
	}
}

func sortIndex(sec float64) int {
	for i, b := range durationBounds {
		if sec <= b {
			return i
		}
	}
	return len(durationBounds)
}

func TestMetricsExportEndToEndAndCumulative(t *testing.T) {
	s := newSink(t)
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	writeRuns(t, log,
		run("2026-11-28T10:00:00Z", "s", "Stop", "python3 /a/h.py", 2000, 0),
		run("2026-11-28T10:00:01Z", "s", "Stop", "python3 /a/h.py", 4000, 143))
	cmd := exec.Command(builtBin, "export", "-log", log)
	cmd.Env = append(os.Environ(), "OTEL_EXPORTER_OTLP_ENDPOINT="+s.srv.URL)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	byName := map[string]*metricspb.Metric{}
	for _, m := range s.metrics() {
		byName[m.Name] = m
	}
	for _, name := range []string{"demurrage.hook.duration", "demurrage.hook.cpu", "demurrage.hook.context", "demurrage.hook.killed"} {
		if byName[name] == nil {
			t.Fatalf("missing metric %s; got %v", name, byName)
		}
	}
	h := byName["demurrage.hook.duration"].GetHistogram()
	if h == nil || len(h.DataPoints) != 1 || h.DataPoints[0].Count != 2 || h.DataPoints[0].GetSum() != 6 {
		t.Fatalf("histogram %v", h)
	}
	if h.AggregationTemporality != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE {
		t.Error("totals must be cumulative")
	}
	if got := byName["demurrage.hook.killed"].GetSum().DataPoints[0].GetAsInt(); got != 1 {
		t.Errorf("killed %d", got)
	}
	got := map[string]string{}
	for _, kv := range h.DataPoints[0].Attributes {
		got[kv.Key] = kv.Value.GetStringValue()
	}
	if got["claude_code.hook.name"] != "Stop | h.py" || got["claude_code.hook.event"] != "Stop" {
		t.Errorf("attributes %v", got)
	}
}

func TestSendMetricsWithoutSeriesSendsNothing(t *testing.T) {
	s := newSink(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", s.srv.URL)
	mexp, err := otlpmetrichttp.New(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer mexp.Shutdown(context.Background())
	if err := sendMetrics(context.Background(), mexp, filepath.Join(t.TempDir(), "hooks.jsonl"), time.Now()); err != nil || len(s.metrics()) != 0 {
		t.Errorf("err %v, metrics %d", err, len(s.metrics()))
	}
}

// fakeDocker puts a `docker` on PATH that records its arguments; `inspect` fails unless told the container exists.
func fakeDocker(t *testing.T, exists bool) (path, calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	inspect := "exit 1"
	if exists {
		inspect = "exit 0"
	}
	script := "#!/bin/sh\necho \"$@\" >> " + calls + "\nif [ \"$1\" = inspect ]; then " + inspect + "; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, calls
}

func fakeGrafana(t *testing.T) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var posts []string
	pw := "admin" // Grafana's default until dashboard up changes it
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.URL.Path != "/api/health" {
			if u, p, _ := r.BasicAuth(); u != "admin" || p != pw {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		}
		switch {
		case r.URL.Path == "/api/health":
			w.Write([]byte(`{"database":"ok"}`))
		case r.URL.Path == "/api/user":
		case r.URL.Path == "/api/user/password" && r.Method == http.MethodPut:
			var b struct{ NewPassword string }
			json.NewDecoder(r.Body).Decode(&b)
			pw = b.NewPassword
		case r.URL.Path == "/api/dashboards/db" && r.Method == http.MethodPost:
			b, _ := io.ReadAll(r.Body)
			user, pass, _ := r.BasicAuth()
			posts = append(posts, user+":"+pass+" "+string(b))
			w.Write([]byte(`{"status":"success"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &posts
}

func TestDashboardUpStartsAnExistingContainerExportsAndImports(t *testing.T) {
	sink := newSink(t)
	graf, posts := fakeGrafana(t)
	bin, calls := fakeDocker(t, true)
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	writeRuns(t, log, run(time.Now().UTC().Format(time.RFC3339Nano), "s", "Stop", "python3 /a/one.py", 50, 0))

	home := t.TempDir()
	cmd := exec.Command(builtBin, "dashboard", "up")
	cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"), "DEMURRAGE_GRAFANA="+graf.URL,
		"OTEL_EXPORTER_OTLP_ENDPOINT="+sink.srv.URL, "DEMURRAGE_LOG="+log)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "/d/demurrage-hooks") {
		t.Fatalf("out %q err %v", out, err)
	}
	got, _ := os.ReadFile(calls)
	if !strings.Contains(string(got), "start demurrage-lgtm") || strings.Contains(string(got), "run -d") {
		t.Errorf("docker calls:\n%s", got)
	}
	if len(sink.got()) != 1 || len(sink.metrics()) == 0 {
		t.Errorf("spans %d metrics %d", len(sink.got()), len(sink.metrics()))
	}
	stored, err := os.ReadFile(filepath.Join(home, ".config", "demurrage", "grafana-admin"))
	if err != nil {
		t.Fatal(err)
	}
	if len(*posts) != 1 || !strings.HasPrefix((*posts)[0], "admin:"+strings.TrimSpace(string(stored))+" ") || !strings.Contains((*posts)[0], `"uid":"demurrage-hooks"`) || !strings.Contains((*posts)[0], `"overwrite":true`) {
		t.Errorf("dashboard posts: %v", *posts)
	}
}

func TestDashboardUpCreatesTheContainerWhenMissing(t *testing.T) {
	sink := newSink(t)
	graf, _ := fakeGrafana(t)
	bin, calls := fakeDocker(t, false)
	log := filepath.Join(t.TempDir(), "hooks.jsonl")
	writeRuns(t, log, run(time.Now().UTC().Format(time.RFC3339Nano), "s", "Stop", "python3 /a/one.py", 50, 0))
	cmd := exec.Command(builtBin, "dashboard")
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "PATH="+bin+":"+os.Getenv("PATH"), "DEMURRAGE_GRAFANA="+graf.URL,
		"OTEL_EXPORTER_OTLP_ENDPOINT="+sink.srv.URL, "DEMURRAGE_LOG="+log)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got, _ := os.ReadFile(calls)
	for _, want := range []string{"run -d --name demurrage-lgtm", "--memory 1500m", "-v demurrage-lgtm:/data", "-e GF_SECURITY_ADMIN_PASSWORD=", "127.0.0.1:3000:3000", lgtmImage} {
		if !strings.Contains(string(got), want) {
			t.Errorf("docker run is missing %q:\n%s", want, got)
		}
	}
}

func TestDashboardDownAndUsage(t *testing.T) {
	bin, calls := fakeDocker(t, true)
	env := append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	cmd := exec.Command(builtBin, "dashboard", "down")
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "stopped") {
		t.Fatalf("%v: %s", err, out)
	}
	if got, _ := os.ReadFile(calls); !strings.Contains(string(got), "stop demurrage-lgtm") {
		t.Errorf("docker calls:\n%s", got)
	}
	cmd = exec.Command(builtBin, "dashboard", "sideways")
	cmd.Env = env
	if err := cmd.Run(); err == nil || err.(*exec.ExitError).ExitCode() != 2 {
		t.Errorf("a bad action should exit 2: %v", err)
	}
}

func TestDashboardUpWithoutDockerFails(t *testing.T) {
	cmd := exec.Command(builtBin, "dashboard", "up")
	cmd.Env = append(filterEnv(os.Environ(), "PATH"), "PATH="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "docker isn't on PATH") {
		t.Errorf("out %q err %v", out, err)
	}
}
