package aiolib

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestQueueWorkerDefaultConcurrencyCaps(t *testing.T) {
	s, c := newTestStore(t)
	idx := &fakeIndexer{name: "nzbgeek"}
	nzbStore, _ := newTestBlobNZBStore(t)
	capProvider := &fakeConnCapacity{}
	capProvider.conns.Store(4000)
	deps := QueueWorkerDeps{
		Store:       s,
		Indexers:    StaticIndexers(idx),
		Validator:   stubValidator{fn: func(context.Context, []byte) (Verdict, error) { return Verdict{Status: StatusComplete}, nil }},
		NZBStore:    nzbStore,
		Connections: capProvider,
	}

	w, err := NewQueueWorker(deps, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	if DefaultMaxQueueConcurrency != 24 || DefaultMaxValidationConcurrency != 16 {
		t.Fatalf("defaults = %d/%d, want 24/16", DefaultMaxQueueConcurrency, DefaultMaxValidationConcurrency)
	}
	if got := w.ValidationConcurrency(); got != DefaultMaxValidationConcurrency {
		t.Fatalf("default ValidationConcurrency() = %d, want %d", got, DefaultMaxValidationConcurrency)
	}
	if got := w.TargetConcurrency(); got != DefaultMaxQueueConcurrency {
		t.Fatalf("default TargetConcurrency() = %d, want %d", got, DefaultMaxQueueConcurrency)
	}

	// An explicit MaxConcurrency lifts the validation cap.
	wMax, err := NewQueueWorker(deps, QueueWorkerOptions{Now: c.now, MaxConcurrency: 64})
	if err != nil {
		t.Fatal(err)
	}
	if got := wMax.ValidationConcurrency(); got != 64 {
		t.Fatalf("explicit MaxConcurrency ValidationConcurrency() = %d, want 64", got)
	}

	// An explicit ValidationConcurrency is honoured up to the default max.
	wVal, err := NewQueueWorker(deps, QueueWorkerOptions{Now: c.now, ValidationConcurrency: 12})
	if err != nil {
		t.Fatal(err)
	}
	if got := wVal.ValidationConcurrency(); got != 12 {
		t.Fatalf("explicit ValidationConcurrency() = %d, want 12", got)
	}
}

func hostBusyJob(t *testing.T, s *Store, key int64) QueueItem {
	t.Helper()
	ctx := context.Background()
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: key, MediaType: MediaMovie, TMDBID: key, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	job, _, err := s.Enqueue(ctx, key, 0, 0, ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}
	return job
}

func TestQueueWorkerSearchHostBusyDefersWithoutBurningAttempt(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)
	idx := &fakeIndexer{name: "prowlarr", searchErr: fmt.Errorf("search: %w", core.ErrIndexerHostBusy)}
	job := hostBusyJob(t, s, 80)
	w, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idx),
		Validator: stubValidator{fn: func(context.Context, []byte) (Verdict, error) { return Verdict{Status: StatusComplete}, nil }},
		NZBStore:  nzbStore,
	}, QueueWorkerOptions{Now: c.now, MaxAttempts: 3})
	if err != nil {
		t.Fatal(err)
	}
	// Far more busy rounds than MaxAttempts: the job must never fail.
	for i := 0; i < 6; i++ {
		res, worked, err := w.RunOnce(ctx)
		if err != nil || !worked || res.Outcome != OutcomeDeferred {
			t.Fatalf("round %d: res=%+v worked=%v err=%v", i, res, worked, err)
		}
		got, _ := s.GetQueueItem(ctx, job.ID)
		wantNB := c.now().Add(DefaultHostBusyDeferDelay).Unix()
		if got.State != QueueQueued || got.Attempts != 0 || got.NotBefore != wantNB {
			t.Fatalf("round %d: row=%+v, want queued attempts=0 not_before=%d", i, got, wantNB)
		}
		if got.LastError != "Waiting for indexer (host busy)" {
			t.Fatalf("round %d: last_error=%q", i, got.LastError)
		}
		c.advance(DefaultHostBusyDeferDelay)
	}
}

func TestQueueWorkerFetchHostBusyDefersWithoutBurningAttempt(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)
	idx := &fakeIndexer{
		name:      "prowlarr",
		results:   []core.Release{{ID: "rel-busy", Indexer: "prowlarr", Name: "Movie.1080p", Score: 90}},
		fetchErrs: map[string]error{"rel-busy": fmt.Errorf("fetch: %w", core.ErrIndexerHostBusy)},
	}
	job := hostBusyJob(t, s, 81)
	w, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idx),
		Validator: stubValidator{fn: func(context.Context, []byte) (Verdict, error) { return Verdict{Status: StatusComplete}, nil }},
		NZBStore:  nzbStore,
	}, QueueWorkerOptions{Now: c.now, MaxAttempts: 3, HostBusyDeferDelay: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		res, worked, err := w.RunOnce(ctx)
		if err != nil || !worked || res.Outcome != OutcomeDeferred {
			t.Fatalf("round %d: res=%+v worked=%v err=%v", i, res, worked, err)
		}
		got, _ := s.GetQueueItem(ctx, job.ID)
		if got.State != QueueQueued || got.Attempts != 0 || got.NotBefore != c.now().Add(30*time.Second).Unix() {
			t.Fatalf("round %d: row=%+v", i, got)
		}
		c.advance(30 * time.Second)
	}
}

func TestHumanizeQueueError(t *testing.T) {
	cases := []struct{ in, want string }{
		{"candidate validation timed out after 5m0s: context deadline exceeded", "Usenet check timed out after 5m (provider slow or busy)"},
		{"candidate validation timed out after 90s: x", "Usenet check timed out after 1m30s (provider slow or busy)"},
		{"candidate validation timed out", "Usenet check timed out (provider slow or busy)"},
		{"indexer search failed: " + core.ErrIndexerHostBusy.Error(), "Waiting for indexer (host busy)"},
		{"nntp: BODY: unexpected reply 430 No such article", "Release incomplete on Usenet (missing articles)"},
		{"candidates exhausted (last: article missing)", "Release incomplete on Usenet (missing articles)"},
		{"native container probe failed: bad", "Release failed media check (corrupt or unsupported)"},
		{"invalid nzb: empty", "Release failed media check (corrupt or unsupported)"},
		{"no releases found", "No releases found on indexers"},
		{"no eligible candidates after ranking", "No releases matched quality profile"},
		{"all ranked candidates are blocklisted", "All matching releases are blocklisted"},
		{"indexer background budget exhausted (nzbgeek)", "indexer background budget exhausted (nzbgeek)"},
		{"no ranked candidates from budgeted indexers", "no ranked candidates from budgeted indexers"},
		{"something unexpected", "something unexpected"},
	}
	for _, tc := range cases {
		if got := humanizeQueueError(tc.in); got != tc.want {
			t.Errorf("humanizeQueueError(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestQueueWorkerStoresHumanizedLastError(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)
	idx := &fakeIndexer{name: "nzbgeek"}
	job := hostBusyJob(t, s, 82)
	w, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idx),
		Validator: stubValidator{fn: func(context.Context, []byte) (Verdict, error) { return Verdict{}, errors.New("x") }},
		NZBStore:  nzbStore,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	res, _, err := w.RunOnce(ctx)
	if err != nil || res.Outcome != OutcomeFailed {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	got, _ := s.GetQueueItem(ctx, job.ID)
	if got.LastError != "No releases found on indexers" {
		t.Fatalf("last_error=%q", got.LastError)
	}
}

func TestStoreRequeueHostBusyFailed(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t)
	mk := func(key int64, cause string) int64 {
		t.Helper()
		job := hostBusyJob(t, s, key)
		if _, err := s.db.ExecContext(ctx, `UPDATE validation_queue SET state=?, attempts=3, not_before=99, last_error=? WHERE id=?`, QueueFailed, cause, job.ID); err != nil {
			t.Fatal(err)
		}
		return job.ID
	}
	busy := mk(90, "indexer search failed: "+core.ErrIndexerHostBusy.Error())
	timeout := mk(91, "candidate validation timed out after 5m0s: context deadline exceeded")
	human := mk(92, "Usenet check timed out after 5m (provider slow or busy)")
	humanBusy := mk(93, "Waiting for indexer (host busy)")
	other := mk(94, "no releases found")

	n, err := s.RequeueHostBusyFailed(ctx)
	if err != nil || n != 4 {
		t.Fatalf("requeued=%d err=%v, want 4", n, err)
	}
	for _, id := range []int64{busy, timeout, human, humanBusy} {
		it, _ := s.GetQueueItem(ctx, id)
		if it.State != QueueQueued || it.Attempts != 0 || it.NotBefore != 0 || it.LastError != "" {
			t.Fatalf("job %d not reset: %+v", id, it)
		}
	}
	if it, _ := s.GetQueueItem(ctx, other); it.State != QueueFailed {
		t.Fatalf("unrelated failure touched: %+v", it)
	}
	if n, err := s.RequeueHostBusyFailed(ctx); err != nil || n != 0 {
		t.Fatalf("second call requeued=%d err=%v, want 0", n, err)
	}
}

func TestQueueWorkerRecoverBacklogRequeuesHostBusyFailures(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)
	job := hostBusyJob(t, s, 95)
	if _, err := s.db.ExecContext(ctx, `UPDATE validation_queue SET state=?, attempts=3, last_error=? WHERE id=?`, QueueFailed, "indexer search failed: "+core.ErrIndexerHostBusy.Error(), job.ID); err != nil {
		t.Fatal(err)
	}
	w, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(&fakeIndexer{name: "nzbgeek"}),
		Validator: stubValidator{fn: func(context.Context, []byte) (Verdict, error) { return Verdict{Status: StatusComplete}, nil }},
		NZBStore:  nzbStore,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	w.recoverBacklogOnStartup(ctx)
	it, _ := s.GetQueueItem(ctx, job.ID)
	if it.State != QueueQueued || it.Attempts != 0 || it.LastError != "" {
		t.Fatalf("job not requeued: %+v", it)
	}
}
