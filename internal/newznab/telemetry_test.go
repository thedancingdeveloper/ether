package newznab

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"github.com/braedonsaunders/ether/internal/telemetry/telemetrytest"
)

func TestRequestDurationMetricSearchOK(t *testing.T) {
	h := telemetrytest.Install(t)
	f := newFakeIndexer(t, "")
	c := New(testConfig(f.server.URL), nil, Options{})
	_, err := c.Search(context.Background(), core.SearchRequest{
		Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}, Title: "The Signal", Year: 1999,
	})
	if err != nil {
		t.Fatal(err)
	}
	p, ok := h.Find("ether.newznab.request.duration", map[string]string{"indexer": "Fake", "op": "search", "outcome": "ok"})
	if !ok || p.Value != 1 {
		t.Fatalf("search ok histogram = %+v ok=%v (points %+v)", p, ok, h.Points("ether.newznab.request.duration"))
	}
}

func TestRequestDurationMetricSearchAuthFailure(t *testing.T) {
	h := telemetrytest.Install(t)
	f := newFakeIndexer(t, "badkey")
	c := New(testConfig(f.server.URL), nil, Options{})
	if _, err := c.Search(context.Background(), core.SearchRequest{
		Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}, Title: "The Signal", Year: 1999,
	}); err == nil {
		t.Fatal("want an error from a bad key")
	}
	for _, p := range h.Points("ether.newznab.request.duration") {
		if p.Attrs["op"] != "search" || p.Attrs["outcome"] == "ok" {
			t.Fatalf("unexpected point %+v for a failed search", p)
		}
	}
	if len(h.Points("ether.newznab.request.duration")) == 0 {
		t.Fatal("failed search recorded no duration")
	}
}

func TestRequestDurationMetricNZB(t *testing.T) {
	h := telemetrytest.Install(t)
	f := newFakeIndexer(t, "")
	c := New(testConfig(f.server.URL), nil, Options{})
	rels, err := c.Search(context.Background(), core.SearchRequest{
		Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}, Title: "The Signal", Year: 1999,
	})
	if err != nil || len(rels) == 0 {
		t.Fatalf("search: %d results, err %v", len(rels), err)
	}
	if _, err := c.FetchNZB(context.Background(), rels[0]); err != nil {
		t.Fatalf("FetchNZB: %v", err)
	}
	if _, ok := h.Find("ether.newznab.request.duration", map[string]string{"indexer": "Fake", "op": "nzb", "outcome": "ok"}); !ok {
		t.Fatalf("nzb histogram missing: %+v", h.Points("ether.newznab.request.duration"))
	}
}

func TestRequestOutcomeIsBounded(t *testing.T) {
	cases := map[string]error{
		"ok":               nil,
		"timeout":          context.DeadlineExceeded,
		"canceled":         context.Canceled,
		"budget_exhausted": core.ErrBudgetExhausted,
		"host_busy":        core.ErrIndexerHostBusy,
		"paused":           ErrIndexerPaused,
		"unavailable":      core.ErrNotAvailable,
		"error":            errors.New("boom"),
	}
	for want, err := range cases {
		if got := requestOutcome(err); got != want {
			t.Errorf("requestOutcome(%v) = %q, want %q", err, got, want)
		}
	}
	// Arbitrary API codes must not become labels.
	if got := requestOutcome(&APIError{Code: 777}); got != "error" {
		t.Errorf("requestOutcome(api 777) = %q, want error", got)
	}
}

func TestRequestMetricOffRecordsNothing(t *testing.T) {
	h := telemetrytest.Install(t)
	restore := telemetry.SetEnabledForTest(false)
	t.Cleanup(restore)
	f := newFakeIndexer(t, "")
	c := New(testConfig(f.server.URL), nil, Options{})
	if _, err := c.Search(context.Background(), core.SearchRequest{
		Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}, Title: "The Signal", Year: 1999,
	}); err != nil {
		t.Fatal(err)
	}
	if n := len(h.Points("ether.newznab.request.duration")); n != 0 {
		t.Fatalf("telemetry off recorded %d points", n)
	}
}

// Dashboards query ether_newznab_request_duration_seconds by indexer, op and
// outcome; renaming the metric or changing its labels breaks them.
func TestRequestDurationMetricNameAndLabels(t *testing.T) {
	h := telemetrytest.Install(t)
	f := newFakeIndexer(t, "")
	c := New(testConfig(f.server.URL), nil, Options{})
	if _, err := c.Search(context.Background(), core.SearchRequest{
		Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}, Title: "The Signal", Year: 1999,
	}); err != nil {
		t.Fatal(err)
	}
	pts := h.Points("ether.newznab.request.duration")
	if len(pts) == 0 {
		t.Fatal("no ether.newznab.request.duration points")
	}
	for _, p := range pts {
		if len(p.Attrs) != 3 {
			t.Fatalf("label set = %v, want exactly indexer, op, outcome", p.Attrs)
		}
		for _, k := range []string{"indexer", "op", "outcome"} {
			if _, ok := p.Attrs[k]; !ok {
				t.Fatalf("label set = %v, missing %q", p.Attrs, k)
			}
		}
	}
}
