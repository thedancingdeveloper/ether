package newznab

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Request telemetry: one histogram of caller-visible request durations per
// indexer, operation and outcome. Labels are bounded: indexer names come from
// configuration, and op and outcome are small enums. Every entry point is
// gated on telemetry.Enabled.

// Values of the op label.
const (
	opSearch = "search"
	opRescue = "rescue"
	opNZB    = "nzb"
)

var requestBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 4, 8, 16, 32, 64}

type newznabInstruments struct {
	duration metric.Float64Histogram
}

var instr = telemetry.NewInstruments(func(m metric.Meter) *newznabInstruments {
	i := &newznabInstruments{}
	i.duration, _ = m.Float64Histogram("ether.newznab.request.duration",
		metric.WithUnit("s"),
		metric.WithDescription("Duration of one search or NZB request to an indexer, as the caller saw it (cache hits included)."),
		metric.WithExplicitBucketBoundaries(requestBuckets...),
	)
	return i
})

// observeRequest starts timing a request and returns the func that records
// it. With telemetry off the returned func does nothing.
func (c *Client) observeRequest(op string) func(err error) {
	if !telemetry.Enabled() {
		return func(error) {}
	}
	started := time.Now()
	return func(err error) {
		instr.Get().duration.Record(context.Background(), time.Since(started).Seconds(), metric.WithAttributes(
			attribute.String("indexer", c.Name()),
			attribute.String("op", op),
			attribute.String("outcome", requestOutcome(err)),
		))
	}
}

// requestOutcome maps an error to a bounded outcome label.
func requestOutcome(err error) string {
	if err == nil {
		return "ok"
	}
	switch kind := classifyIndexerError(err); kind {
	case "budget_exhausted", "host_busy", "paused", "timeout", "canceled",
		"auth_failed", "rate_limited", "upstream_error":
		return kind
	}
	if errors.Is(err, core.ErrNotAvailable) {
		return "unavailable"
	}
	return "error"
}

// Search implements core.Indexer.
func (c *Client) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	done := c.observeRequest(opSearch)
	rels, err := c.searchImpl(ctx, req)
	done(err)
	return rels, err
}

// SearchRescue runs broader keyword, alias, OriginalTitle, miniseries and
// season-pack queries when the primary Search results had no playable
// candidate. Results are cached under a separate rescue key and respect the
// indexer's daily budget and rate-limit state.
func (c *Client) SearchRescue(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	done := c.observeRequest(opRescue)
	rels, err := c.searchRescueImpl(ctx, req)
	done(err)
	return rels, err
}
