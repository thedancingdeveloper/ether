package aiolib

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"github.com/braedonsaunders/ether/internal/telemetry/telemetrytest"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func spanByName(t *testing.T, h *telemetrytest.Harness, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	spans := h.Ended(name)
	if len(spans) == 0 {
		t.Fatalf("no %s span recorded", name)
	}
	return spans[0]
}

func childOf(child, parent sdktrace.ReadOnlySpan) bool {
	return child.Parent().SpanID() == parent.SpanContext().SpanID() &&
		child.SpanContext().TraceID() == parent.SpanContext().TraceID()
}

func newTelemetryWorker(t *testing.T, idx *fakeIndexer, v ReleaseValidator, post []byte) (*QueueWorker, *Store, QueueItem) {
	t.Helper()
	ctx := context.Background()
	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 42, MediaType: MediaMovie, TMDBID: 999, QualityProfile: "1080p"}); err != nil {
		t.Fatal(err)
	}
	job, _, err := s.Enqueue(ctx, 42, 0, 0, ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idx),
		Validator: v,
		NZBStore:  nzbStore,
		Blocklist: newFakeBlocklist(),
		Targets: TargetResolverFunc(func(_ context.Context, q QueueItem, mon *Monitor) (SearchTarget, error) {
			return SearchTarget{
				Request:        core.SearchRequest{Type: core.TypeMovie, Title: "Movie", Year: 2026, IDs: core.IDs{TMDB: mon.TMDBID}},
				QualityProfile: mon.QualityProfile,
			}, nil
		}),
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	return w, s, job
}

func TestTelemetryJobSpanTreeAndMetrics(t *testing.T) {
	h := telemetrytest.Install(t)
	srv := nntptest.Start(t, nntptest.Options{})
	post, err := srv.Post(map[string][]byte{"Movie.2026.1080p.mkv": makePayload(20*256, 3)}, 256, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fetcher := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 2)}, usenet.Options{Retries: 0})
	validator, err := NewValidator(fetcher, ValidatorOptions{})
	if err != nil {
		t.Fatal(err)
	}
	idx := &fakeIndexer{
		name: "nzbgeek", dailyCap: 100,
		results: []core.Release{{ID: "rel-good-1", Indexer: "nzbgeek", Name: "Movie.2026.1080p.WEB-DL", Size: 4 << 30, Score: 95}},
		nzbs:    map[string][]byte{"rel-good-1": post.NZB},
	}
	w, _, _ := newTelemetryWorker(t, idx, validator, post.NZB)

	unregister := w.registerGauges()
	defer unregister()

	res, worked, err := w.RunOnce(context.Background())
	if err != nil || !worked || res.Outcome != OutcomeValidated {
		t.Fatalf("RunOnce: %+v worked=%v err=%v", res, worked, err)
	}

	job := spanByName(t, h, "aiolib.job")
	search := spanByName(t, h, "aiolib.search")
	cand := spanByName(t, h, "aiolib.candidate")
	primary := spanByName(t, h, "aiolib.validate.primary")
	pool := spanByName(t, h, "usenet.stat.pool")
	if !childOf(search, job) {
		t.Error("aiolib.search is not a child of aiolib.job")
	}
	if !childOf(cand, job) {
		t.Error("aiolib.candidate is not a child of aiolib.job")
	}
	if !childOf(primary, cand) {
		t.Error("aiolib.validate.primary is not a child of aiolib.candidate")
	}
	if !childOf(pool, primary) {
		t.Error("usenet.stat.pool is not a child of aiolib.validate.primary")
	}
	if len(h.Ended("aiolib.search")) != 1 {
		t.Errorf("aiolib.search spans = %d, want one per indexer", len(h.Ended("aiolib.search")))
	}

	ja := telemetrytest.Attrs(job)
	if ja["aiolib.outcome"].AsString() != "validated" || ja["aiolib.reason"].AsString() != "validated" {
		t.Errorf("job attrs = %v", ja)
	}
	if got := telemetrytest.Attrs(search)["aiolib.indexer"].AsString(); got != "nzbgeek" {
		t.Errorf("search indexer = %q", got)
	}
	pa := telemetrytest.Attrs(primary)
	if pa["aiolib.ids"].AsInt64() < 1 || pa["aiolib.answered"].AsInt64() != pa["aiolib.ids"].AsInt64() {
		t.Errorf("primary ids/answered = %d/%d", pa["aiolib.ids"].AsInt64(), pa["aiolib.answered"].AsInt64())
	}
	if _, ok := pa["aiolib.missing"]; !ok {
		t.Error("primary span lacks aiolib.missing")
	}
	if got := pa["aiolib.early_stop_reason"].AsString(); got != "" {
		t.Errorf("early_stop_reason = %q on a clean pass", got)
	}
	if got := telemetrytest.Attrs(pool)["usenet.provider"].AsString(); got != "primary" {
		t.Errorf("pool provider = %q", got)
	}

	if p, ok := h.Find("ether.aiolib.jobs", map[string]string{"outcome": "validated", "reason": "validated"}); !ok || p.Value != 1 {
		t.Errorf("jobs counter = %+v ok=%v", p, ok)
	}
	for _, stage := range []string{"fetch", "slot_wait", "validate"} {
		if p, ok := h.Find("ether.aiolib.candidate.duration", map[string]string{"stage": stage, "outcome": "ok"}); !ok || p.Value != 1 {
			t.Errorf("candidate duration stage=%s = %+v ok=%v", stage, p, ok)
		}
	}
	// Gauges report current state on collection: the finished job is done,
	// and nothing is in flight.
	if p, ok := h.Find("ether.aiolib.queue.depth", map[string]string{"state": "done"}); !ok || p.Value != 1 {
		t.Errorf("queue depth done = %+v ok=%v", p, ok)
	}
	if p, ok := h.Find("ether.aiolib.queue.depth", map[string]string{"state": "queued"}); !ok || p.Value != 0 {
		t.Errorf("queue depth queued = %+v ok=%v (want a zero series)", p, ok)
	}
	for _, stage := range []string{"searching", "awaiting_validation", "validating"} {
		if p, ok := h.Find("ether.aiolib.stage.inflight", map[string]string{"stage": stage}); !ok || p.Value != 0 {
			t.Errorf("stage inflight %s = %+v ok=%v", stage, p, ok)
		}
	}
}

func TestTelemetryJobFailureOutcome(t *testing.T) {
	h := telemetrytest.Install(t)
	idx := &fakeIndexer{name: "nzbgeek", dailyCap: 100}
	w, _, _ := newTelemetryWorker(t, idx, stubValidator{}, nil)
	res, _, err := w.RunOnce(context.Background())
	if err != nil || res.Outcome != OutcomeFailed {
		t.Fatalf("RunOnce: %+v err=%v", res, err)
	}
	if p, ok := h.Find("ether.aiolib.jobs", map[string]string{"outcome": "failed", "reason": "no_releases"}); !ok || p.Value != 1 {
		t.Fatalf("jobs counter = %+v ok=%v (points %+v)", p, ok, h.Points("ether.aiolib.jobs"))
	}
	job := spanByName(t, h, "aiolib.job")
	if job.Status().Code.String() != "Error" {
		t.Errorf("failed job span status = %v", job.Status())
	}
}

func TestTelemetryValidatePrimaryEarlyStopReason(t *testing.T) {
	h := telemetrytest.Install(t)
	post := postSampled(t, 400)
	sf := &streamingFetcher{recordingBatchFetcher: recordingBatchFetcher{present: presentMap(post, false)}}
	v, err := NewValidator(sf, ValidatorOptions{MaxSampleArticles: DefaultMaxSampleArticles})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Validate(context.Background(), post.NZB); err != nil {
		t.Fatal(err)
	}
	a := telemetrytest.Attrs(spanByName(t, h, "aiolib.validate.primary"))
	if got := a["aiolib.early_stop_reason"].AsString(); got != par2FastFailReason {
		t.Errorf("early_stop_reason = %q, want %q", got, par2FastFailReason)
	}
	if a["aiolib.answered"].AsInt64() != minEarlyStopSample || a["aiolib.missing"].AsInt64() != minEarlyStopSample {
		t.Errorf("answered/missing = %d/%d, want %d", a["aiolib.answered"].AsInt64(), a["aiolib.missing"].AsInt64(), minEarlyStopSample)
	}
}

func TestTelemetryOffRecordsNothing(t *testing.T) {
	h := telemetrytest.Install(t)
	restore := telemetry.SetEnabledForTest(false)
	t.Cleanup(restore)
	idx := &fakeIndexer{name: "nzbgeek", dailyCap: 100}
	w, _, _ := newTelemetryWorker(t, idx, stubValidator{}, nil)
	if _, _, err := w.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(h.Spans.Ended()); n != 0 {
		t.Fatalf("telemetry off recorded %d spans", n)
	}
	if n := len(h.Points("ether.aiolib.jobs")); n != 0 {
		t.Fatalf("telemetry off recorded %d job points", n)
	}
}

func TestJobCauseLabelIsBounded(t *testing.T) {
	cases := map[string]string{
		"no indexers configured":                           "no_indexers",
		"no releases found":                                "no_releases",
		"indexer search failed: dial tcp 10.0.0.1: refuse": "search_failed",
		"candidates exhausted (last: missing articles)":    "candidates_exhausted",
		"all ranked candidates are blocklisted":            "all_blocklisted",
		"indexer background budget exhausted: x":           "budget",
		"candidate validation timed out after 2m":          "timeout",
		"some brand new failure text 12345":                "other",
		"":                                                 "none",
	}
	for in, want := range cases {
		if got := jobCauseLabel("failed", in); got != want {
			t.Errorf("jobCauseLabel(%q) = %q, want %q", in, got, want)
		}
	}
	if got := jobCauseLabel("validated", "anything"); got != "validated" {
		t.Errorf("validated cause = %q", got)
	}
	if got := jobReasonLabel("surprise"); got != "other" {
		t.Errorf("jobReasonLabel(surprise) = %q", got)
	}
}
