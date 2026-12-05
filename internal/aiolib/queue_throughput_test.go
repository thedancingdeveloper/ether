package aiolib

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Indexer searches for one job run concurrently: each search blocks until
// every indexer has started, which deadlocks (times out) if run in sequence.
// Candidates still merge in configured indexer order, and the searches are
// tagged as background indexer work.
func TestProcessJobSearchesIndexersConcurrently(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)
	mon, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 7, MediaType: MediaMovie, TMDBID: 7, QualityProfile: "1080p"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Enqueue(ctx, mon.CatalogKey, 0, 0, ReasonInitial, 0); err != nil {
		t.Fatal(err)
	}

	const n = 3
	var started sync.WaitGroup
	started.Add(n)
	allStarted := make(chan struct{})
	go func() { started.Wait(); close(allStarted) }()
	var untagged atomic.Int32
	indexers := make([]BudgetedIndexer, n)
	fakes := make([]*fakeIndexer, n)
	for i := range n {
		name := fmt.Sprintf("idx-%d", i)
		f := &fakeIndexer{name: name, nzbs: map[string][]byte{}}
		f.searchHook = func(sctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
			if !core.IsBackgroundAnalysis(sctx) || core.IndexerPurpose(sctx) == core.IndexerPurposeWarmup {
				untagged.Add(1)
			}
			started.Done()
			select {
			case <-allStarted:
			case <-time.After(2 * time.Second):
				return nil, errors.New("searches ran sequentially")
			}
			return []core.Release{{ID: "rel-" + name, Name: "Movie.7." + name, Protocol: core.ProtocolUsenet, Size: 1 << 30, Score: 100}}, nil
		}
		f.nzbs["rel-"+name] = []byte("<nzb/>")
		fakes[i], indexers[i] = f, f
	}
	var order []string
	ranker := CandidateRankerFunc(func(_ context.Context, _ SearchTarget, rels []core.Release) ([]core.Release, error) {
		for _, r := range rels {
			order = append(order, r.Indexer)
		}
		return rels, nil
	})
	nzbStore, _ := newTestBlobNZBStore(t)
	val := &fakeCapacityValidator{validate: func(context.Context, []byte) (Verdict, error) {
		return Verdict{Status: StatusComplete}, nil
	}}
	w, err := NewQueueWorker(QueueWorkerDeps{
		Store: s, Indexers: StaticIndexers(indexers...), Validator: val, NZBStore: nzbStore, Ranker: ranker,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	res, worked, err := w.RunOnce(ctx)
	if err != nil || !worked {
		t.Fatalf("RunOnce: worked=%v err=%v", worked, err)
	}
	if res.Outcome != OutcomeValidated {
		t.Fatalf("outcome = %q (%s), want validated", res.Outcome, res.Reason)
	}
	if want := []string{"idx-0", "idx-1", "idx-2"}; fmt.Sprint(order) != fmt.Sprint(want) {
		t.Fatalf("merge order = %v, want %v", order, want)
	}
	if got := untagged.Load(); got != 0 {
		t.Fatalf("%d queue searches were not tagged as background indexer work", got)
	}
	for _, f := range fakes {
		if f.searchCalls != 1 {
			t.Fatalf("%s searched %d times, want 1", f.name, f.searchCalls)
		}
	}
}

// Validate + Probe run in their own Usenet pool: with ten search-stage
// workers and one validation slot, only one validation runs at a time, while
// the other jobs finish searching and wait with their NZBs (visible in
// StageStats) instead of holding search workers idle on Usenet.
func TestQueueWorkerValidationPoolDecoupledFromSearch(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)
	const totalJobs = 6
	var searches atomic.Int32
	idx := &fakeIndexer{
		name: "nzbgeek",
		searchHook: func(_ context.Context, req core.SearchRequest) ([]core.Release, error) {
			searches.Add(1)
			id := fmt.Sprintf("rel-%d", req.IDs.TMDB)
			return []core.Release{{ID: id, Name: "Movie." + id, Protocol: core.ProtocolUsenet, Size: 1 << 30, Score: 100}}, nil
		},
		nzbs: map[string][]byte{},
	}
	for i := 1; i <= totalJobs; i++ {
		mon, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: int64(500 + i), MediaType: MediaMovie, TMDBID: int64(500 + i), QualityProfile: "1080p"})
		if err != nil {
			t.Fatal(err)
		}
		idx.nzbs[fmt.Sprintf("rel-%d", mon.TMDBID)] = []byte("<nzb/>")
		if _, _, err := s.Enqueue(ctx, mon.CatalogKey, 0, 0, ReasonInitial, 0); err != nil {
			t.Fatal(err)
		}
	}

	var (
		inFlight, peak, done atomic.Int32
		w                    *QueueWorker
		sawWaiting           atomic.Bool
	)
	gate := make(chan struct{})
	allDone := make(chan struct{})
	val := &fakeCapacityValidator{validate: func(vctx context.Context, _ []byte) (Verdict, error) {
		cur := inFlight.Add(1)
		defer inFlight.Add(-1)
		for prev := peak.Load(); cur > prev && !peak.CompareAndSwap(prev, cur); prev = peak.Load() {
		}
		select {
		case <-gate:
		case <-vctx.Done():
			return Verdict{}, vctx.Err()
		}
		if done.Add(1) == totalJobs {
			close(allDone)
		}
		return Verdict{Status: StatusComplete}, nil
	}}
	nzbStore, _ := newTestBlobNZBStore(t)
	w, err := NewQueueWorker(QueueWorkerDeps{
		Store: s, Indexers: StaticIndexers(idx), Validator: val, NZBStore: nzbStore,
	}, QueueWorkerOptions{Now: c.now, Concurrency: 10, ValidationConcurrency: 1, PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	runErr := make(chan error, 1)
	go func() { runErr <- w.Run(runCtx) }()

	deadline := time.After(5 * time.Second)
	for !sawWaiting.Load() {
		st := w.StageStats()
		if st.Validating == 1 && st.AwaitingValidation == totalJobs-1 && searches.Load() == totalJobs {
			sawWaiting.Store(true)
			break
		}
		select {
		case <-deadline:
			t.Fatalf("jobs never queued for validation: %+v searches=%d", w.StageStats(), searches.Load())
		case <-time.After(5 * time.Millisecond):
		}
	}
	close(gate)
	select {
	case <-allDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for validations")
	}
	cancel()
	<-runErr
	if got := peak.Load(); got != 1 {
		t.Fatalf("validation peak = %d, want 1", got)
	}
	if st := w.StageStats(); st.InFlight != 0 || st.Validating != 0 || st.AwaitingValidation != 0 {
		t.Fatalf("stage stats after shutdown = %+v, want empty", st)
	}
}

func TestStagePoolFollowsLimitAndCancels(t *testing.T) {
	var limit atomic.Int32
	limit.Store(1)
	p := newStagePool(func() int { return int(limit.Load()) })
	rel1, err := p.acquire(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// A waiter cancels cleanly and leaves no accounting behind.
	cctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if _, err := p.acquire(cctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("acquire over limit = %v, want deadline exceeded", err)
	}
	if inUse, waiting := p.stats(); inUse != 1 || waiting != 0 {
		t.Fatalf("stats = %d/%d, want 1/0", inUse, waiting)
	}
	// Raising the limit admits a waiter without any release.
	got := make(chan func(), 1)
	go func() {
		r, err := p.acquire(t.Context())
		if err == nil {
			got <- r
		}
	}()
	time.Sleep(20 * time.Millisecond)
	limit.Store(2)
	select {
	case r := <-got:
		r()
		r() // idempotent
	case <-time.After(2 * time.Second):
		t.Fatal("waiter not admitted after limit grew")
	}
	rel1()
	if inUse, waiting := p.stats(); inUse != 0 || waiting != 0 {
		t.Fatalf("stats after release = %d/%d, want 0/0", inUse, waiting)
	}
}
