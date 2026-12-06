package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/telemetry"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// A prepare flight runs on its own context, but its playback.prepare span
// must still hang off the request that created the flight, so one trace
// shows the request, the flight and its steps.
func TestPrepareFlightSpanJoinsCreatorTrace(t *testing.T) {
	restore := telemetry.SetEnabledForTest(true)
	defer restore()
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer otel.SetTracerProvider(prev)
	defer func() { _ = tp.Shutdown(context.Background()) }()

	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"})
	reqCtx, request := tp.Tracer("test").Start(context.Background(), "test.request")
	if _, err := h.m.Prepare(reqCtx, owner, movieKey, defaultCaps("web")); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	request.End()

	byName := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range sr.Ended() {
		byName[s.Name()] = s
	}
	flight, ok := byName["playback.prepare"]
	if !ok {
		t.Fatalf("no playback.prepare span; got %v", spanNames(sr))
	}
	if got, want := flight.Parent().SpanID(), request.SpanContext().SpanID(); got != want {
		t.Errorf("playback.prepare parent=%s, want the request span %s", got, want)
	}
	if flight.SpanContext().TraceID() != request.SpanContext().TraceID() {
		t.Errorf("playback.prepare is in trace %s, request is in %s", flight.SpanContext().TraceID(), request.SpanContext().TraceID())
	}
	step, ok := byName["failover.open_initial"]
	if !ok {
		t.Fatalf("no failover.open_initial span; got %v", spanNames(sr))
	}
	if got, want := step.Parent().SpanID(), flight.SpanContext().SpanID(); got != want {
		t.Errorf("failover.open_initial parent=%s, want playback.prepare %s", got, want)
	}
	if step.SpanContext().TraceID() != request.SpanContext().TraceID() {
		t.Errorf("failover.open_initial is in a different trace from the request")
	}
	if flight.Status().Code == codes.Error {
		t.Errorf("playback.prepare ended with error status %q", flight.Status().Description)
	}
}

func spanNames(sr *tracetest.SpanRecorder) []string {
	var out []string
	for _, s := range sr.Ended() {
		out = append(out, s.Name())
	}
	return out
}
