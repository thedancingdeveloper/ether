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
	val := stubValidator{fn: func(context.Context, []byte) (Verdict, error) {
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
