package usenet

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"github.com/braedonsaunders/ether/internal/yenc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// This file holds the body-fetch span and metrics. Every entry point is gated
// on telemetry.Enabled, so with ETHER_OTEL unset a body fetch pays one check.

// bodySpan is one provider attempt of a body fetch. It is nil when telemetry
// is off, and its methods accept a nil receiver.
type bodySpan struct {
	span trace.Span
}

// beginBodySpan opens a usenet.body span for one provider attempt and returns
// the context the attempt should run under, so nested work joins the span.
func beginBodySpan(ctx context.Context, p *pool, prio core.Priority) (context.Context, *bodySpan) {
	if !telemetry.Enabled() {
		return ctx, nil
	}
	class := telemetry.Interactive
	if prio == core.PriorityPrefetch || core.IsBackgroundCheck(ctx) {
		class = telemetry.Background
	}
	ctx, span := telemetry.Start(ctx, class, "usenet.body",
		attribute.String("usenet.provider", providerLabel(p.cfg)),
		attribute.Int("usenet.prio", int(prio)),
	)
	return ctx, &bodySpan{span: span}
}

// end sets the outcome attributes, ends the span and records the body metrics.
func (b *bodySpan) end(p *pool, prio core.Priority, part *yenc.Part, wire int64, poolWait, d time.Duration, hedged *atomic.Bool, err error) {
	if b == nil {
		return
	}
	provider := providerLabel(p.cfg)
	outcome := bodyOutcome(err)
	decoded := 0
	if part != nil {
		decoded = len(part.Data)
	}
	isHedged := hedged != nil && hedged.Load()
	b.span.SetAttributes(
		attribute.Int64("usenet.wire_bytes", wire),
		attribute.Int("usenet.decoded_bytes", decoded),
		attribute.Int64("usenet.pool_wait_ms", poolWait.Milliseconds()),
		attribute.Bool("usenet.hedged", isHedged),
		attribute.String("usenet.outcome", outcome),
	)
	if outcome != "ok" {
		b.span.SetStatus(codes.Error, outcome)
	}
	b.span.End()

	ins := bodyInstruments()
	ctx := context.Background()
	attrs := metric.WithAttributes(attribute.String("provider", provider), attribute.Int("prio", int(prio)))
	ins.duration.Record(ctx, d.Seconds(), metric.WithAttributes(
		attribute.String("provider", provider),
		attribute.Int("prio", int(prio)),
		attribute.String("outcome", outcome),
	))
	ins.poolWait.Record(ctx, poolWait.Seconds(), attrs)
	ins.bytes.Add(ctx, wire, attrs)
}

// latencyBuckets are the explicit bounds, in seconds, for the body latency
// and pool wait histograms.
var latencyBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 4, 8, 16}

type usenetInstruments struct {
	duration    metric.Float64Histogram
	poolWait    metric.Float64Histogram
	bytes       metric.Int64Counter
	transitions metric.Int64Counter
}

var (
	instrOnce sync.Once
	instr     usenetInstruments
)

// bodyInstruments creates the usenet instruments once, on first use. The
// create calls ignore their errors: OpenTelemetry hands back a no-op
// instrument when creation fails, so the fetch path never has to check.
func bodyInstruments() *usenetInstruments {
	instrOnce.Do(func() {
		m := telemetry.Meter("ether")
		instr.duration, _ = m.Float64Histogram("ether.usenet.body.duration",
			metric.WithUnit("s"),
			metric.WithDescription("Duration of one provider attempt at a body fetch."),
			metric.WithExplicitBucketBoundaries(latencyBuckets...),
		)
		instr.poolWait, _ = m.Float64Histogram("ether.usenet.pool.wait",
			metric.WithUnit("s"),
			metric.WithDescription("Time a body fetch waited for a pool connection."),
			metric.WithExplicitBucketBoundaries(latencyBuckets...),
		)
		instr.bytes, _ = m.Int64Counter("ether.usenet.bytes",
			metric.WithUnit("By"),
			metric.WithDescription("Wire bytes read for body fetches."),
		)
		instr.transitions, _ = m.Int64Counter("ether.usenet.breaker.transitions",
			metric.WithDescription("Provider breaker state transitions."),
		)
	})
	return &instr
}

// recordBreakerTransition counts one provider breaker state change. Callers
// check telemetry.Enabled first.
func recordBreakerTransition(provider, state string) {
	bodyInstruments().transitions.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("provider", provider),
		attribute.String("state", state),
	))
}

// noteHedgeStarted adds a hedge.started event, naming the hedge's target
// provider, to the span carried by ctx. Callers check telemetry.Enabled first.
func noteHedgeStarted(ctx context.Context, race *hedgeRace) {
	race.mu.Lock()
	target := race.target
	race.mu.Unlock()
	if target == nil {
		return
	}
	trace.SpanFromContext(ctx).AddEvent("hedge.started", trace.WithAttributes(
		attribute.String("usenet.provider", providerLabel(target.cfg)),
	))
}
