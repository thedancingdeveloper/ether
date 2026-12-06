package playback

import (
	"context"

	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// This file holds the spans of the prepare flight. Each helper is a no-op
// unless telemetry.Enabled, so with ETHER_OTEL unset a step pays one check.

// startPlaybackSpan opens an Interactive span under ctx. With telemetry off it
// returns ctx unchanged and a non-recording span.
func startPlaybackSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if !telemetry.Enabled() {
		return ctx, trace.SpanFromContext(context.Background())
	}
	return telemetry.Start(ctx, telemetry.Interactive, name, attrs...)
}

// startFlightSpan opens the playback.prepare span of a new flight. The flight
// outlives the request that created it, so its span is a child of parent (the
// creating request's span context) while flightCtx keeps its own cancellation.
func startFlightSpan(flightCtx context.Context, parent trace.SpanContext, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if !telemetry.Enabled() {
		return flightCtx, trace.SpanFromContext(context.Background())
	}
	return telemetry.Start(trace.ContextWithRemoteSpanContext(flightCtx, parent), telemetry.Interactive, "playback.prepare", attrs...)
}

// endPlaybackSpan records err on span with a low-cardinality kind and ends it.
func endPlaybackSpan(span trace.Span, err error) {
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, logredact.ErrorKind(err))
	}
	span.End()
}
