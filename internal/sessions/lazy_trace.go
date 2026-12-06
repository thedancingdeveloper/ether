package sessions

import (
	"context"

	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// This file holds the spans on the authenticated lazy WebDAV path. Every
// helper is a no-op unless telemetry.Enabled, so with ETHER_OTEL unset the
// path pays one check per span.

// startLazySpan opens an Interactive span. With telemetry off it returns ctx
// unchanged and a non-recording span.
func startLazySpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if !telemetry.Enabled() {
		return ctx, trace.SpanFromContext(context.Background())
	}
	return telemetry.Start(ctx, telemetry.Interactive, name, attrs...)
}

// markSpanErr records err on span with a low-cardinality kind. It does not end
// the span; callers defer span.End.
func markSpanErr(span trace.Span, err error) {
	if err == nil {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, logredact.ErrorKind(err))
}

// lazyTraced runs fn inside a span named name, a child of ctx's span, and
// records its error. fn receives the span context so nested work joins it.
func lazyTraced[T any](ctx context.Context, name string, fn func(context.Context, trace.Span) (T, error)) (T, error) {
	ctx, span := startLazySpan(ctx, name)
	defer span.End()
	v, err := fn(ctx, span)
	markSpanErr(span, err)
	return v, err
}

// waitOutcome names how a bounded wait ended, from its result and context.
func waitOutcome(satisfied bool, ctxErr error) string {
	switch {
	case satisfied:
		return "satisfied"
	case ctxErr != nil:
		return "canceled"
	default:
		return "timeout"
	}
}
