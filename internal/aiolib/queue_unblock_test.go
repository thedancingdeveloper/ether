package aiolib

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
)

const unblockNZB = `<?xml version="1.0" encoding="UTF-8"?><nzb xmlns="http://www.newzbin.com/DTD/2003/nzb"><file poster="p" date="1" subject="&quot;a.mkv&quot; yEnc (1/1)"><groups><group>alt.binaries.test</group></groups><segments><segment bytes="100" number="1">a@b</segment></segments></file></nzb>`

// A real newznab client refuses an uncached NZB download made under a
// background context unless speculative grabs are allowed. The queue must
// still download its own NZBs.
func TestQueueWorkerRealNewznabDownloadsUncachedNZB(t *testing.T) {
	ctx := context.Background()
	var grabs atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("t") {
		case "caps":
			fmt.Fprint(w, `<caps/>`)
		case "get":
			grabs.Add(1)
			w.Header().Set("Content-Type", "application/x-nzb")
			fmt.Fprint(w, unblockNZB)
		default:
			fmt.Fprint(w, `<rss version="2.0"><channel><item><title>Movie.2020.1080p.WEB-DL</title><guid>g1</guid></item></channel></rss>`)
		}
	}))
	defer srv.Close()

	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mgr := newznab.NewManager(db, []config.Indexer{{ID: "nab1", Name: "Nab", URL: srv.URL, APIKey: "k", Enabled: true, DailyLimit: 100}}, newznab.Options{HTTPClient: srv.Client()})
	defer mgr.Close()

	// The queue's indexer context alone is refused by the client.
	idxs := NewznabIndexerProvider(mgr).Indexers()
	if len(idxs) != 1 {
		t.Fatalf("indexers=%d", len(idxs))
	}
	_, err = idxs[0].FetchNZB(queueIndexerContext(ctx), core.Release{ID: "x", Indexer: "Nab", IndexerID: "nab1", GUID: "g1", Name: "Movie"})
	if !errors.Is(err, core.ErrForegroundOnly) {
		t.Fatalf("background-only fetch err=%v, want ErrForegroundOnly", err)
	}

	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 1100, MediaType: MediaMovie, TMDBID: 5, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	job, _, err := s.Enqueue(ctx, 1100, 0, 0, ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}
	var validated atomic.Int32
	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:    s,
		Indexers: NewznabIndexerProvider(mgr),
		Targets: TargetResolverFunc(func(_ context.Context, _ QueueItem, _ *Monitor) (SearchTarget, error) {
			return SearchTarget{Request: core.SearchRequest{Type: core.TypeMovie, Title: "Movie", Year: 2020}, QualityProfile: "hd"}, nil
		}),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
			validated.Add(1)
			return Verdict{Status: StatusComplete}, nil
		}},
		NZBStore: nzbStore,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	if _, worked, err := worker.RunOnce(ctx); err != nil || !worked {
		t.Fatalf("RunOnce worked=%v err=%v", worked, err)
	}
	got, err := s.GetQueueItem(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != QueueDone {
		t.Fatalf("job state=%s last_error=%q, want done", got.State, got.LastError)
	}
	if grabs.Load() != 1 || validated.Load() != 1 {
		t.Fatalf("grabs=%d validated=%d, want 1 and 1", grabs.Load(), validated.Load())
	}
}

func TestStoreRequeueForegroundOnlyFailed(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t)
	mk := func(key int64) int64 {
		t.Helper()
		if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: key, MediaType: MediaMovie, TMDBID: key, QualityProfile: "hd"}); err != nil {
			t.Fatal(err)
		}
		it, _, err := s.Enqueue(ctx, key, 0, 0, ReasonInitial, 0)
		if err != nil {
			t.Fatal(err)
		}
		return it.ID
	}
	failWith := func(id int64, cause string) {
		t.Helper()
		if _, err := s.db.ExecContext(ctx, `UPDATE validation_queue SET state=?, attempts=3, not_before=99, last_error=? WHERE id=?`, QueueFailed, cause, id); err != nil {
			t.Fatal(err)
		}
	}
	broken := mk(1)
	failWith(broken, "all candidates failed: "+core.ErrForegroundOnly.Error())
	other := mk(2)
	failWith(other, "no candidate succeeded")
	queued := mk(3)

	n, err := s.RequeueForegroundOnlyFailed(ctx)
	if err != nil || n != 1 {
		t.Fatalf("requeued=%d err=%v, want 1", n, err)
	}
	it, _ := s.GetQueueItem(ctx, broken)
	if it.State != QueueQueued || it.Attempts != 0 || it.NotBefore != 0 || it.LastError != "" {
		t.Fatalf("broken job not reset: %+v", it)
	}
	if it, _ := s.GetQueueItem(ctx, other); it.State != QueueFailed {
		t.Fatalf("unrelated failure touched: %+v", it)
	}
	if it, _ := s.GetQueueItem(ctx, queued); it.State != QueueQueued {
		t.Fatalf("queued job touched: %+v", it)
	}
	if n, err := s.RequeueForegroundOnlyFailed(ctx); err != nil || n != 0 {
		t.Fatalf("second call requeued=%d err=%v, want 0", n, err)
	}
}

// Run recovers a backlog stranded by the foreground-only bug and by a budget
// deferral recorded before the owner removed the indexer's limit.
func TestQueueWorkerRunRecoversStrandedBacklogOnStartup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)

	mk := func(key int64) int64 {
		t.Helper()
		if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: key, MediaType: MediaMovie, TMDBID: key, QualityProfile: "hd"}); err != nil {
			t.Fatal(err)
		}
		it, _, err := s.Enqueue(ctx, key, 0, 0, ReasonInitial, 0)
		if err != nil {
			t.Fatal(err)
		}
		return it.ID
	}
	failed := mk(10)
	if _, err := s.db.ExecContext(ctx, `UPDATE validation_queue SET state=?, attempts=3, last_error=? WHERE id=?`, QueueFailed, core.ErrForegroundOnly.Error(), failed); err != nil {
		t.Fatal(err)
	}
	deferred := mk(11)
	until := c.now().Add(12 * time.Hour).Unix()
	if _, err := s.db.ExecContext(ctx, `UPDATE validation_queue SET not_before=?, last_error='indexer budget exhausted' WHERE id=?`, until, deferred); err != nil {
		t.Fatal(err)
	}

	idx := flaggedIndexer{fakeIndexer: optTestFake("unl", 10, true), unlimited: true}
	var validated atomic.Int32
	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:    s,
		Indexers: StaticIndexers(idx),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
			validated.Add(1)
			return Verdict{Status: StatusComplete}, nil
		}},
		NZBStore: nzbStore,
	}, QueueWorkerOptions{PollInterval: 10 * time.Millisecond, Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	errCh := make(chan error, 1)
	go func() { errCh <- worker.Run(ctx) }()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		a, _ := s.GetQueueItem(context.Background(), failed)
		b, _ := s.GetQueueItem(context.Background(), deferred)
		if a.State == QueueDone && b.State == QueueDone {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-errCh
	for _, id := range []int64{failed, deferred} {
		if it, _ := s.GetQueueItem(context.Background(), id); it.State != QueueDone {
			t.Fatalf("job %d state=%s last_error=%q, want done", id, it.State, it.LastError)
		}
	}
}

// Budget-deferred jobs stay deferred at startup when every indexer is
// mandatory, capped and out of background budget.
func TestQueueWorkerRunKeepsBudgetDeferralWithoutBudget(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 20, MediaType: MediaMovie, TMDBID: 20, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	it, _, err := s.Enqueue(ctx, 20, 0, 0, ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}
	until := c.now().Add(12 * time.Hour).Unix()
	if _, err := s.db.ExecContext(ctx, `UPDATE validation_queue SET not_before=?, last_error='indexer budget exhausted' WHERE id=?`, until, it.ID); err != nil {
		t.Fatal(err)
	}
	idx := optTestFake("capped", 10, true)
	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:    s,
		Indexers: StaticIndexers(idx),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
			return Verdict{Status: StatusComplete}, nil
		}},
		NZBStore: nzbStore,
	}, QueueWorkerOptions{PollInterval: 10 * time.Millisecond, Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	// Spend the whole day's background allowance.
	for {
		ok, err := s.TryReserveBackgroundCapped(ctx, "capped", 10, worker.opts.InteractiveReserve)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
	}
	if worker.anyIndexerHasBackgroundBudget(ctx) {
		t.Fatal("capped indexer with no background budget reported as having budget")
	}
	worker.recoverBacklogOnStartup(ctx)
	got, _ := s.GetQueueItem(ctx, it.ID)
	if got.NotBefore != until || got.LastError == "" {
		t.Fatalf("job released without budget: %+v", got)
	}
}

func TestQueueWorkerCandidateTimeoutIsTransient(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)
	idx := optTestFake("nab", 100, true)

	newWorker := func(v ReleaseValidator, p ReleaseProber) *QueueWorker {
		t.Helper()
		w, err := NewQueueWorker(QueueWorkerDeps{Store: s, Indexers: StaticIndexers(idx), Validator: v, NZBStore: nzbStore, Prober: p},
			QueueWorkerOptions{CandidateTimeout: 30 * time.Millisecond, Now: c.now})
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	rel := optTestRelease("nab")
	job := QueueItem{ID: 1}
	hang := func(ctx context.Context) error { <-ctx.Done(); return errors.New("i/o timeout") }

	// Validate stalls.
	w := newWorker(stubValidator{fn: func(ctx context.Context, _ []byte) (Verdict, error) { return Verdict{}, hang(ctx) }}, nil)
	start := time.Now()
	_, _, out, err := w.validateCandidate(ctx, job, rel, rel, []byte("<nzb/>"))
	if out != candidateTransient || err == nil {
		t.Fatalf("validate stall: outcome=%v err=%v, want transient", out, err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("stall was not bounded: %s", time.Since(start))
	}

	// Probe stalls.
	prober := ReleaseProberFunc(func(ctx context.Context, _ core.Release, _ []byte, _ Verdict) (ProbeResult, error) {
		return ProbeResult{}, hang(ctx)
	})
	w = newWorker(stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
		return Verdict{Status: StatusComplete}, nil
	}}, prober)
	_, _, out, err = w.validateCandidate(ctx, job, rel, rel, []byte("<nzb/>"))
	if out != candidateTransient || err == nil {
		t.Fatalf("probe stall: outcome=%v err=%v, want transient", out, err)
	}

	// Parent cancellation is still a cancellation, not a timeout.
	pctx, cancel := context.WithCancel(ctx)
	w = newWorker(stubValidator{fn: func(ctx context.Context, _ []byte) (Verdict, error) {
		cancel()
		return Verdict{}, hang(ctx)
	}}, nil)
	_, _, out, err = w.validateCandidate(pctx, job, rel, rel, []byte("<nzb/>"))
	if out != candidateCanceled || !errors.Is(err, context.Canceled) {
		t.Fatalf("parent cancel: outcome=%v err=%v, want canceled", out, err)
	}

	// Default applies when unset.
	w, err = NewQueueWorker(QueueWorkerDeps{Store: s, Indexers: StaticIndexers(idx), NZBStore: nzbStore,
		Validator: stubValidator{fn: func(context.Context, []byte) (Verdict, error) { return Verdict{}, nil }}}, QueueWorkerOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if w.opts.CandidateTimeout != 5*time.Minute {
		t.Fatalf("default CandidateTimeout=%s", w.opts.CandidateTimeout)
	}
}
