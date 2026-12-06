// Package telemetry wires OpenTelemetry traces and metrics into Ether.
//
// It is off by default. Set ETHER_OTEL=1 to enable it; the OTLP/HTTP endpoint
// and headers come from the standard OTEL_EXPORTER_OTLP_* variables, and the
// trace sampling ratio from OTEL_TRACES_SAMPLER_ARG (default 1.0). When it is
// off, Init installs nothing and every span is a no-op.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const (
	instrumentationName = "ether"
	envEnable           = "ETHER_OTEL"
	envSamplerArg       = "OTEL_TRACES_SAMPLER_ARG"
	maxQueueSize        = 2048
)

// Class says how a span relates to the span already in its context.
type Class int

const (
	// Interactive spans are normal children of the request that started them.
	Interactive Class = iota
	// Background spans start a new trace and link back to the parent span, so
	// long-running work does not stretch the trace of the request that spawned it.
	Background
	// Bulk spans are not recorded at all. Use them on paths too hot to trace.
	Bulk
)

func noop(context.Context) error { return nil }

var (
	enabledOnce sync.Once
	enabledOn   atomic.Bool
)

// Enabled reports whether ETHER_OTEL=1 was set when the process started. It
// reads the variable once, so callers on hot paths pay one check. Guard any
// attribute or metric work with it so nothing is computed when telemetry is off.
func Enabled() bool {
	enabledOnce.Do(func() { enabledOn.Store(os.Getenv(envEnable) == "1") })
	return enabledOn.Load()
}

// SetEnabledForTest overrides Enabled until the returned func runs. Tests in
// other packages need it because the environment is read only once.
func SetEnabledForTest(on bool) (restore func()) {
	enabledOnce.Do(func() { enabledOn.Store(os.Getenv(envEnable) == "1") })
	prev := enabledOn.Swap(on)
	return func() { enabledOn.Store(prev) }
}

// Init turns telemetry on when ETHER_OTEL=1 and returns the shutdown func to
// call at exit. With telemetry off it returns a no-op shutdown and no error.
func Init(ctx context.Context, log *slog.Logger, version string) (func(context.Context) error, error) {
	if os.Getenv(envEnable) != "1" {
		return noop, nil
	}
	ratio, err := samplerRatio(os.Getenv(envSamplerArg))
	if err != nil {
		return noop, err
	}
	res, err := resource.Merge(resource.Environment(), resource.NewSchemaless(
		attribute.String("service.name", instrumentationName),
		attribute.String("service.version", version),
	))
	if err != nil {
		return noop, fmt.Errorf("telemetry resource: %w", err)
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
		sdktrace.WithBatcher(newSpanExporter(), sdktrace.WithMaxQueueSize(maxQueueSize)),
	)
	// TODO(WI-5183): export metrics. The OTLP metric exporter would link grpc
	// as the trace one did, so until a small exporter like otlp.go exists the
	// MeterProvider records but nothing reads it.
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithResource(res))
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	if log != nil {
		log.Info("telemetry enabled", "sampler_ratio", ratio)
	}
	return func(ctx context.Context) error {
		return errors.Join(tp.Shutdown(ctx), mp.Shutdown(ctx))
	}, nil
}

// samplerRatio parses OTEL_TRACES_SAMPLER_ARG. An empty value means 1.0.
func samplerRatio(arg string) (float64, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return 1.0, nil
	}
	r, err := strconv.ParseFloat(arg, 64)
	if err != nil {
		return 0, fmt.Errorf("%s=%q: %w", envSamplerArg, arg, err)
	}
	return r, nil
}

// Tracer returns a tracer from the global provider (a no-op until Init succeeds).
func Tracer(name string) trace.Tracer {
	return otel.Tracer(name)
}

// Meter returns a meter from the global provider (a no-op until Init succeeds).
func Meter(name string) metric.Meter {
	return otel.Meter(name)
}

// Start opens a span according to class. Bulk returns ctx unchanged and a
// non-recording span.
func Start(ctx context.Context, class Class, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	switch class {
	case Bulk:
		return ctx, trace.SpanFromContext(context.Background())
	case Background:
		opts := []trace.SpanStartOption{trace.WithNewRoot(), trace.WithAttributes(attrs...)}
		if parent := trace.SpanContextFromContext(ctx); parent.IsValid() {
			opts = append(opts, trace.WithLinks(trace.Link{SpanContext: parent}))
		}
		return Tracer(instrumentationName).Start(ctx, name, opts...)
	default:
		return Tracer(instrumentationName).Start(ctx, name, trace.WithAttributes(attrs...))
	}
}
