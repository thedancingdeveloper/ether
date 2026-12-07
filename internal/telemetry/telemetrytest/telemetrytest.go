// Package telemetrytest installs in-memory OpenTelemetry providers so tests
// can assert on the spans and metrics a code path records.
package telemetrytest

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// Harness holds the recorders installed by Install.
type Harness struct {
	t      *testing.T
	Spans  *tracetest.SpanRecorder
	reader *sdkmetric.ManualReader
}

// Install turns telemetry on, replaces the global tracer and meter providers
// with in-memory ones, and restores everything when the test ends.
func Install(t *testing.T) *Harness {
	t.Helper()
	restoreEnabled := telemetry.SetEnabledForTest(true)
	prevTP, prevMP := otel.GetTracerProvider(), otel.GetMeterProvider()
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	reader := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetMeterProvider(prevMP)
		_ = tp.Shutdown(context.Background())
		_ = mp.Shutdown(context.Background())
		restoreEnabled()
	})
	return &Harness{t: t, Spans: sr, reader: reader}
}

// Ended returns the ended spans with the given name.
func (h *Harness) Ended(name string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range h.Spans.Ended() {
		if s.Name() == name {
			out = append(out, s)
		}
	}
	return out
}

// Attrs returns a span's attributes by key.
func Attrs(s sdktrace.ReadOnlySpan) map[string]attribute.Value {
	m := map[string]attribute.Value{}
	for _, kv := range s.Attributes() {
		m[string(kv.Key)] = kv.Value
	}
	return m
}

// Point is one metric data point flattened for assertions: Value is the
// counter or gauge value, or the sample count of a histogram.
type Point struct {
	Attrs map[string]string
	Value float64
}

// Points collects the metric and returns its data points. It returns nil when
// the metric has recorded nothing.
func (h *Harness) Points(name string) []Point {
	h.t.Helper()
	var rm metricdata.ResourceMetrics
	if err := h.reader.Collect(context.Background(), &rm); err != nil {
		h.t.Fatalf("collect metrics: %v", err)
	}
	var out []Point
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range d.DataPoints {
					out = append(out, Point{flat(dp.Attributes), float64(dp.Value)})
				}
			case metricdata.Gauge[int64]:
				for _, dp := range d.DataPoints {
					out = append(out, Point{flat(dp.Attributes), float64(dp.Value)})
				}
			case metricdata.Histogram[float64]:
				for _, dp := range d.DataPoints {
					out = append(out, Point{flat(dp.Attributes), float64(dp.Count)})
				}
			}
		}
	}
	return out
}

// Find returns the point whose attributes include every pair in want, and
// whether there was one.
func (h *Harness) Find(name string, want map[string]string) (Point, bool) {
	h.t.Helper()
	for _, p := range h.Points(name) {
		match := true
		for k, v := range want {
			if p.Attrs[k] != v {
				match = false
				break
			}
		}
		if match {
			return p, true
		}
	}
	return Point{}, false
}

func flat(set attribute.Set) map[string]string {
	m := map[string]string{}
	for _, kv := range set.ToSlice() {
		m[string(kv.Key)] = kv.Value.Emit()
	}
	return m
}
