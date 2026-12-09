package telemetry

import (
	"sync"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
)

// Instruments builds a package's metric instruments from the current global
// meter provider and rebuilds them if that provider is replaced (Init after
// first use, or a test installing a reader). Get is cheap: one mutex and a
// pointer comparison.
type Instruments[T any] struct {
	build func(metric.Meter) *T

	mu sync.Mutex
	mp metric.MeterProvider
	v  *T
}

// NewInstruments returns a cache that calls build with the "ether" meter.
// build should ignore instrument-creation errors: OpenTelemetry returns a
// no-op instrument when creation fails.
func NewInstruments[T any](build func(metric.Meter) *T) *Instruments[T] {
	return &Instruments[T]{build: build}
}

// Get returns the instruments bound to the current global meter provider.
func (i *Instruments[T]) Get() *T {
	mp := otel.GetMeterProvider()
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.v == nil || i.mp != mp {
		i.v = i.build(mp.Meter(instrumentationName))
		i.mp = mp
	}
	return i.v
}
