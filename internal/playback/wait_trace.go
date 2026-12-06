package playback

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// This file holds the wait spans on the Play path. Each is a no-op unless
// telemetry.Enabled, so with ETHER_OTEL unset a wait pays one check.

// startWaitSpan opens a wait.<what> span with its budget. A budget of 0 means
// the wait has no timer of its own and ends with its context.
func startWaitSpan(ctx context.Context, name string, budget time.Duration, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if !telemetry.Enabled() {
		return ctx, trace.SpanFromContext(context.Background())
	}
	attrs = append(attrs, attribute.Int64("wait.budget_ms", budget.Milliseconds()))
	return telemetry.Start(ctx, telemetry.Interactive, name, attrs...)
}

// traceWait runs fn as a wait.<what> span and reports whether it was satisfied.
func traceWait(ctx context.Context, name string, budget time.Duration, fn func(context.Context) bool) bool {
	ctx, span := startWaitSpan(ctx, name, budget)
	defer span.End()
	ok := fn(ctx)
	outcome := "satisfied"
	switch {
	case ok:
	case ctx.Err() != nil:
		outcome = "canceled"
	default:
		outcome = "timeout"
	}
	span.SetAttributes(attribute.String("wait.outcome", outcome))
	return ok
}
