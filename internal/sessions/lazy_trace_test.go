package sessions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestWebDAVLazySpansNestUnderServeAuthenticated(t *testing.T) {
	restore := telemetry.SetEnabledForTest(true)
	defer restore()
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	prev := otel.GetTracerProvider()
	otel.SetTracerProvider(tp)
	defer otel.SetTracerProvider(prev)
	defer func() { _ = tp.Shutdown(context.Background()) }()

	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	fx := newWebDAVLazyFixture(t, now)
	w := httptest.NewRecorder()
	fx.lazy.(frontend.AuthenticatedLazyStreams).ServeAuthenticated(w,
		httptest.NewRequest(http.MethodGet, "/webdav/Movies/movie.mkv", nil),
		"account-credential-secret", webDAVRequestFor(1))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}

	byName := map[string]sdktrace.ReadOnlySpan{}
	for _, s := range sr.Ended() {
		byName[s.Name()] = s
	}
	serve, ok := byName["lazy.serve_authenticated"]
	if !ok {
		t.Fatalf("no lazy.serve_authenticated span; got %v", spanNames(sr))
	}
	issue, ok := byName["lazy.issue_output"]
	if !ok {
		t.Fatalf("no lazy.issue_output span; got %v", spanNames(sr))
	}
	if serve.Parent().IsValid() {
		t.Errorf("lazy.serve_authenticated has parent %s; the test request carries no span", serve.Parent().SpanID())
	}
	if got, want := issue.Parent().SpanID(), serve.SpanContext().SpanID(); got != want {
		t.Errorf("lazy.issue_output parent=%s, want lazy.serve_authenticated %s", got, want)
	}
	if issue.SpanContext().TraceID() != serve.SpanContext().TraceID() {
		t.Errorf("lazy.issue_output is in a different trace from lazy.serve_authenticated")
	}
	if _, ok := byName["lazy.confirm"]; !ok {
		t.Errorf("no lazy.confirm span; got %v", spanNames(sr))
	}
}

func spanNames(sr *tracetest.SpanRecorder) []string {
	var out []string
	for _, s := range sr.Ended() {
		out = append(out, s.Name())
	}
	return out
}
