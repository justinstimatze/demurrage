//go:build !lite

package main

import (
	"context"
	"sort"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// durationBounds are the histogram bucket edges in seconds. They run from a gate that takes
// milliseconds to a Stop hook that parses a whole transcript for minutes.
var durationBounds = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120}

// series is the running total for one hook on one event. Totals are cumulative, so a backend can
// take a rate or an increase over any window, and a failed send loses nothing.
type series struct {
	Event   string   `json:"event"`
	Hook    string   `json:"hook"`
	Mode    string   `json:"mode,omitempty"`
	Count   uint64   `json:"count"`
	Sum     float64  `json:"sum_s"`
	Buckets []uint64 `json:"buckets"`
	CPU     float64  `json:"cpu_s"`
	Ctx     int64    `json:"ctx_chars"`
	Killed  int64    `json:"killed"`
}

// addRun adds one hook run to its series.
func (st *exportState) addRun(r hookRun) {
	if st.Series == nil {
		st.Series = map[string]*series{}
	}
	name := hookKey(r.Event, r.Cmd)
	key := r.Event + "\x00" + name + "\x00" + r.Mode
	s := st.Series[key]
	if s == nil {
		s = &series{Event: r.Event, Hook: name, Mode: r.Mode, Buckets: make([]uint64, len(durationBounds)+1)}
		st.Series[key] = s
	}
	sec := float64(r.WallMs) / 1000
	s.Count++
	s.Sum += sec
	s.Buckets[sort.SearchFloat64s(durationBounds, sec)]++
	s.CPU += float64(r.UserMs+r.SysMs) / 1000
	s.Ctx += int64(r.CtxChars)
	if killed(r.Exit) {
		s.Killed++
	}
}

// buildMetrics turns the running totals into one OTLP metrics payload.
func buildMetrics(st exportState, start, now time.Time) *metricdata.ResourceMetrics {
	keys := make([]string, 0, len(st.Series))
	for k := range st.Series {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var dur []metricdata.HistogramDataPoint[float64]
	var cpu []metricdata.DataPoint[float64]
	var ctxI, killI []metricdata.DataPoint[int64]
	for _, k := range keys {
		s := st.Series[k]
		attrs := attribute.NewSet(attribute.String("claude_code.hook.event", s.Event), attribute.String("claude_code.hook.name", s.Hook), attribute.String("claude_code.hook.async", asyncAttr(s.Mode)))
		sum := s.Sum
		dur = append(dur, metricdata.HistogramDataPoint[float64]{
			Attributes: attrs, StartTime: start, Time: now, Count: s.Count, Sum: sum,
			Bounds: durationBounds, BucketCounts: append([]uint64(nil), s.Buckets...),
		})
		cpu = append(cpu, metricdata.DataPoint[float64]{Attributes: attrs, StartTime: start, Time: now, Value: s.CPU})
		ctxI = append(ctxI, metricdata.DataPoint[int64]{Attributes: attrs, StartTime: start, Time: now, Value: s.Ctx})
		killI = append(killI, metricdata.DataPoint[int64]{Attributes: attrs, StartTime: start, Time: now, Value: s.Killed})
	}
	cum := metricdata.CumulativeTemporality
	return &metricdata.ResourceMetrics{
		Resource: otelResource,
		ScopeMetrics: []metricdata.ScopeMetrics{{
			Scope: instrumentation.Scope{Name: "github.com/justinstimatze/demurrage"},
			Metrics: []metricdata.Metrics{
				{Name: "demurrage.hook.duration", Description: "Wall time of each hook run", Unit: "s",
					Data: metricdata.Histogram[float64]{Temporality: cum, DataPoints: dur}},
				{Name: "demurrage.hook.cpu", Description: "User plus system CPU time of hook runs", Unit: "s",
					Data: metricdata.Sum[float64]{Temporality: cum, IsMonotonic: true, DataPoints: cpu}},
				{Name: "demurrage.hook.context", Description: "Characters hooks put into the model's context", Unit: "{character}",
					Data: metricdata.Sum[int64]{Temporality: cum, IsMonotonic: true, DataPoints: ctxI}},
				{Name: "demurrage.hook.killed", Description: "Hook runs that a timeout or interrupt ended, or the shell couldn't find", Unit: "{run}",
					Data: metricdata.Sum[int64]{Temporality: cum, IsMonotonic: true, DataPoints: killI}},
			},
		}},
	}
}

// sendMetrics reads the exporter's saved totals and sends them as of now. The totals are
// cumulative, so a send that fails is covered by the next one.
func sendMetrics(ctx context.Context, mexp sdkmetric.Exporter, logFile string, now time.Time) error {
	st := readState(logFile + ".otlp-offset")
	if len(st.Series) == 0 {
		return nil
	}
	start := st.SeriesStart
	if start.IsZero() {
		start = now
	}
	return mexp.Export(ctx, buildMetrics(st, start, now))
}

// asyncAttr is the value of the claude_code.hook.async attribute: "unknown" for a run logged by a
// wrapper installed before the flag existed.
func asyncAttr(mode string) string {
	switch mode {
	case "async":
		return "true"
	case "sync":
		return "false"
	}
	return "unknown"
}
