package usenet

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
// on telemetry.Enabled, so with telemetry off a body fetch pays one check.

// priorityLabel names a command priority for metric labels.
func priorityLabel(prio core.Priority) string {
	switch prio {
	case core.PriorityLive:
		return "live"
	case core.PriorityReadahead:
		return "readahead"
	case core.PriorityPrefetch:
		return "prefetch"
	}
	return "other"
}

// bodySpan is one provider attempt of a body fetch. It is nil when telemetry
// is off, and its methods accept a nil receiver.
type bodySpan struct {
	span     trace.Span
	provider string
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
	provider := telemetryProvider(p)
	ctx, span := telemetry.Start(ctx, class, "usenet.body",
		attribute.String("usenet.provider", provider),
		attribute.Int("usenet.prio", int(prio)),
	)
	return ctx, &bodySpan{span: span, provider: provider}
}

// end sets the outcome attributes, ends the span and records the body metrics.
func (b *bodySpan) end(p *pool, prio core.Priority, part *yenc.Part, wire int64, poolWait, d time.Duration, hedged *atomic.Bool, err error) {
	if b == nil {
		return
	}
	provider := b.provider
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
	attrs := metric.WithAttributes(
		attribute.String("provider", provider),
		attribute.Int("prio", int(prio)),
		attribute.String("priority", priorityLabel(prio)),
	)
	ins.duration.Record(ctx, d.Seconds(), metric.WithAttributes(
		attribute.String("provider", provider),
		attribute.Int("prio", int(prio)),
		attribute.String("outcome", outcome),
	))
	ins.poolWait.Record(ctx, poolWait.Seconds(), attrs)
	ins.bytes.Add(ctx, wire, attrs)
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
		attribute.String("usenet.provider", telemetryProvider(target)),
	))
}

// Derive a stable label without exporting operator-provided names or hosts.
func telemetryProvider(p *pool) string {
	sum := sha256.Sum256([]byte(cmp.Or(p.cfg.ID, p.cfg.Host)))
	return hex.EncodeToString(sum[:8])
}
