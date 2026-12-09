package usenet

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// STAT telemetry: one span per pool in a StatStream, and chunk-level metrics.
// There are no per-article spans or labels. Every entry point is gated on
// telemetry.Enabled.

// Values of the mode label on the STAT chunk histogram.
const (
	statModePipelined  = "pipelined"
	statModeSequential = "sequential"
)

// latencyBuckets are the explicit bounds, in seconds, for the body latency,
// pool wait and STAT chunk histograms.
var latencyBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 4, 8, 16}

type usenetInstruments struct {
	duration      metric.Float64Histogram
	poolWait      metric.Float64Histogram
	bytes         metric.Int64Counter
	transitions   metric.Int64Counter
	statStepdown  metric.Int64Counter
	statChunk     metric.Float64Histogram
	statArticles  metric.Int64Counter
	statPipeLimit metric.Int64Gauge
}

// instr holds the usenet instruments, created on first use and bound to the
// global meter provider. The create calls ignore their errors: OpenTelemetry
// hands back a no-op instrument when creation fails, so callers never check.
var instr = telemetry.NewInstruments(func(m metric.Meter) *usenetInstruments {
	i := &usenetInstruments{}
	i.duration, _ = m.Float64Histogram("ether.usenet.body.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of one provider attempt at a body fetch."),
		metric.WithExplicitBucketBoundaries(latencyBuckets...),
	)
	i.poolWait, _ = m.Float64Histogram("ether.usenet.pool.wait",
		metric.WithUnit("s"),
		metric.WithDescription("Time a body fetch waited for a pool connection."),
		metric.WithExplicitBucketBoundaries(latencyBuckets...),
	)
	i.bytes, _ = m.Int64Counter("ether.usenet.bytes",
		metric.WithUnit("By"),
		metric.WithDescription("Wire bytes read for body fetches."),
	)
	i.transitions, _ = m.Int64Counter("ether.usenet.breaker.transitions",
		metric.WithDescription("Provider breaker state transitions."),
	)
	i.statStepdown, _ = m.Int64Counter("ether.usenet.stat.stepdown",
		metric.WithDescription("Mid-batch STAT pipeline stalls that lowered a provider's pipeline limit (outcome: stepped_down, or held when the stall did not lower the limit)."),
	)
	i.statChunk, _ = m.Float64Histogram("ether.usenet.stat.chunk.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of one STAT chunk on one connection (mode: pipelined or sequential)."),
		metric.WithExplicitBucketBoundaries(latencyBuckets...),
	)
	i.statArticles, _ = m.Int64Counter("ether.usenet.stat.articles",
		metric.WithDescription("Articles answered by STAT (result: present or missing)."),
	)
	i.statPipeLimit, _ = m.Int64Gauge("ether.usenet.stat.pipeline_limit",
		metric.WithDescription("Learned STAT pipeline depth per provider."),
	)
	return i
})

// bodyInstruments returns the usenet instruments.
func bodyInstruments() *usenetInstruments { return instr.Get() }

// recordStatChunk records the duration of one STAT chunk.
func recordStatChunk(p *pool, mode string, d time.Duration) {
	if !telemetry.Enabled() {
		return
	}
	bodyInstruments().statChunk.Record(context.Background(), d.Seconds(), metric.WithAttributes(
		attribute.String("provider", telemetryProvider(p)),
		attribute.String("mode", mode),
	))
}

// recordStatArticles counts the articles one statMany call answered.
func recordStatArticles(p *pool, present, missing int) {
	if !telemetry.Enabled() {
		return
	}
	ins := bodyInstruments()
	ctx := context.Background()
	provider := attribute.String("provider", telemetryProvider(p))
	if present > 0 {
		ins.statArticles.Add(ctx, int64(present), metric.WithAttributes(provider, attribute.String("result", "present")))
	}
	if missing > 0 {
		ins.statArticles.Add(ctx, int64(missing), metric.WithAttributes(provider, attribute.String("result", "missing")))
	}
}

// recordStatPipeLimit sets the learned pipeline depth gauge for a provider.
func recordStatPipeLimit(p *pool, limit int) {
	if !telemetry.Enabled() {
		return
	}
	bodyInstruments().statPipeLimit.Record(context.Background(), int64(limit),
		metric.WithAttributes(attribute.String("provider", telemetryProvider(p))))
}

// recordStatStepdown counts a mid-batch stall. stepped is false when the stall
// did not lower the limit (too few recent stalls, or already sequential).
func recordStatStepdown(p *pool, stepped bool) {
	if !telemetry.Enabled() {
		return
	}
	outcome := "held"
	if stepped {
		outcome = "stepped_down"
	}
	bodyInstruments().statStepdown.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("provider", telemetryProvider(p)),
		attribute.String("outcome", outcome),
	))
}

// statPoolSpan is the usenet.stat.pool span: one pool's pass in a StatStream.
// It is nil when telemetry is off, and its methods accept a nil receiver.
type statPoolSpan struct {
	span trace.Span
}

// beginStatPoolSpan opens the span and returns the context the pool's work
// should run under.
func beginStatPoolSpan(ctx context.Context, p *pool, workers, ids int, chunkSize int) (context.Context, *statPoolSpan) {
	if !telemetry.Enabled() {
		return ctx, nil
	}
	prio := commandPriority(ctx)
	ctx, span := telemetry.Start(ctx, telemetry.Interactive, "usenet.stat.pool",
		attribute.String("usenet.provider", telemetryProvider(p)),
		attribute.Int("usenet.workers", workers),
		attribute.Int("usenet.pipe_limit", statDepth(prio, p.statLimiter.limit())),
		attribute.Int("usenet.chunk_size", chunkSize),
		attribute.Int("usenet.ids", ids),
		attribute.Bool("usenet.background", prio == core.PriorityPrefetch),
	)
	return ctx, &statPoolSpan{span: span}
}

// end records how many articles the pass answered and ends the span.
func (s *statPoolSpan) end(answered, missing int, err error) {
	if s == nil {
		return
	}
	s.span.SetAttributes(
		attribute.Int("usenet.answered", answered),
		attribute.Int("usenet.missing", missing),
	)
	if err != nil {
		s.span.SetStatus(codes.Error, bodyOutcome(err))
	}
	s.span.End()
}
