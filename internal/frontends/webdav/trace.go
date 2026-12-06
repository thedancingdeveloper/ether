package webdav

import (
	"context"

	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// startWebDAVSpan opens an Interactive span under ctx. With telemetry off it
// returns ctx unchanged and a non-recording span, so the defer span.End() is free.
func startWebDAVSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if !telemetry.Enabled() {
		return ctx, trace.SpanFromContext(context.Background())
	}
	return telemetry.Start(ctx, telemetry.Interactive, name, attrs...)
}

// markWebDAVErr records err on span with a low-cardinality kind. It does not end the span.
func markWebDAVErr(span trace.Span, err error) {
	if err == nil {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, logredact.ErrorKind(err))
}
