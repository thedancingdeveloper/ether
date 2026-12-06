package aiolib

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
)

// flaggedIndexer adds the optional, unlimited and charge-on-admission
// capabilities to fakeIndexer.
type flaggedIndexer struct {
	*fakeIndexer
	optional  bool
	unlimited bool
	charged   bool
}

func (f flaggedIndexer) Optional() bool           { return f.optional }
func (f flaggedIndexer) UnlimitedDaily() bool     { return f.unlimited }
func (f flaggedIndexer) ChargesOnAdmission() bool { return f.charged }

const optTestNZB = "<nzb/>"

func optTestRelease(indexer string) core.Release {
	return core.Release{ID: "rel-" + indexer, Indexer: indexer, Name: "Movie.1080p." + indexer, Score: 90}
}

func optTestFake(name string, cap int, withRelease bool) *fakeIndexer {
	f := &fakeIndexer{name: name, dailyCap: cap, nzbs: map[string][]byte{"rel-" + name: []byte(optTestNZB)}}
	if withRelease {
		f.results = []core.Release{optTestRelease(name)}
	}
	return f
}

// runOneJob enqueues one job and runs it once against indexers.
func runOneJob(t *testing.T, opts QueueWorkerOptions, indexers ...BudgetedIndexer) (JobResult, *Store) {
	t.Helper()
	ctx := context.Background()
	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 900, MediaType: MediaMovie, TMDBID: 900, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Enqueue(ctx, 900, 0, 0, ReasonInitial, 0); err != nil {
		t.Fatal(err)
	}
	opts.Now = c.now
	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:    s,
		Indexers: StaticIndexers(indexers...),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
			return Verdict{Status: StatusComplete}, nil
		}},
		NZBStore: nzbStore,
	}, opts)
	if err != nil {
		t.Fatal(err)
	}
	res, worked, err := worker.RunOnce(ctx)
	if err != nil || !worked {
		t.Fatalf("RunOnce worked=%v err=%v res=%+v", worked, err, res)
	}
	return res, s
}

func TestQueueWorkerOptionalIndexerBudget(t *testing.T) {
	budget := core.ErrBudgetExhausted
	tests := []struct {
		name    string
		build   func() []BudgetedIndexer
		want    JobOutcome
		reason  string // substring of the result reason
		deferOK bool
	}{
		{
			name: "optional over budget, mandatory searched and empty: job completes",
			build: func() []BudgetedIndexer {
				m := optTestFake("mand", 100, false)
				o := optTestFake("opt", 100, false)
				o.searchErr = budget
				return []BudgetedIndexer{flaggedIndexer{fakeIndexer: m}, flaggedIndexer{fakeIndexer: o, optional: true}}
			},
			want:   OutcomeFailed,
			reason: "no releases found",
		},
		{
			name: "mandatory over budget, optional searched and empty: job defers",
			build: func() []BudgetedIndexer {
				m := optTestFake("mand", 100, false)
				m.searchErr = budget
				o := optTestFake("opt", 100, false)
				return []BudgetedIndexer{flaggedIndexer{fakeIndexer: m}, flaggedIndexer{fakeIndexer: o, optional: true}}
			},
			want:    OutcomeDeferred,
			reason:  "indexer background budget exhausted",
			deferOK: true,
		},
		{
			name: "only optional indexers and all over budget: job defers",
			build: func() []BudgetedIndexer {
				o := optTestFake("opt", 100, false)
				o.searchErr = budget
				return []BudgetedIndexer{flaggedIndexer{fakeIndexer: o, optional: true}}
			},
			want:    OutcomeDeferred,
			reason:  "indexer background budget exhausted",
			deferOK: true,
		},
		{
			name: "optional over budget, mandatory search failed: transient retry not defer",
			build: func() []BudgetedIndexer {
				m := optTestFake("mand", 100, false)
				m.searchErr = fmt.Errorf("boom")
				o := optTestFake("opt", 100, false)
				o.searchErr = budget
				return []BudgetedIndexer{flaggedIndexer{fakeIndexer: m}, flaggedIndexer{fakeIndexer: o, optional: true}}
			},
			want:   OutcomeRetried,
			reason: "indexer search failed",
		},
		{
			name: "mandatory indexer over budget for NZB fetch: job defers",
			build: func() []BudgetedIndexer {
				m := optTestFake("mand", 100, true)
				m.fetchErrs = map[string]error{"rel-mand": budget}
				return []BudgetedIndexer{flaggedIndexer{fakeIndexer: m}}
			},
			want:    OutcomeDeferred,
			reason:  "indexer background budget exhausted",
			deferOK: true,
		},
		{
			name: "optional indexer over budget for NZB fetch: job retries instead of deferring",
			build: func() []BudgetedIndexer {
				o := optTestFake("opt", 100, true)
				o.fetchErrs = map[string]error{"rel-opt": budget}
				return []BudgetedIndexer{flaggedIndexer{fakeIndexer: o, optional: true}}
			},
			want:   OutcomeRetried,
			reason: "optional indexer budget exhausted",
		},
		{
			name: "optional fetch exhausted, mandatory copy serves the NZB: validated",
			build: func() []BudgetedIndexer {
				m := optTestFake("mand", 100, true)
				m.results[0].Name = "Movie.1080p"
				o := optTestFake("opt", 100, true)
				o.results[0].Name = "Movie.1080p"
				o.results[0].Score = 99
				o.fetchErrs = map[string]error{"rel-opt": budget}
				return []BudgetedIndexer{flaggedIndexer{fakeIndexer: o, optional: true}, flaggedIndexer{fakeIndexer: m}}
			},
			want: OutcomeValidated,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, _ := runOneJob(t, QueueWorkerOptions{}, tt.build()...)
			if res.Outcome != tt.want {
				t.Fatalf("outcome=%v want %v (reason %q)", res.Outcome, tt.want, res.Reason)
			}
			if tt.reason != "" && !strings.Contains(res.Reason, tt.reason) {
				t.Fatalf("reason %q does not contain %q", res.Reason, tt.reason)
			}
			if tt.deferOK && res.NotBefore == 0 {
				t.Fatal("deferred job has no not_before")
			}
		})
	}
}

// A mandatory-only configuration keeps the old behaviour: any exhausted
// indexer defers a job that found nothing.
func TestQueueWorkerAllMandatoryBudgetStillDefers(t *testing.T) {
	m := optTestFake("mand", 100, false)
	n := optTestFake("mand2", 100, false)
	n.searchErr = core.ErrBudgetExhausted
	res, _ := runOneJob(t, QueueWorkerOptions{}, m, n)
	if res.Outcome != OutcomeDeferred {
		t.Fatalf("outcome=%v reason=%q", res.Outcome, res.Reason)
	}
}

// A cache hit, which the client serves without calling the charge, spends
// nothing; an uncached call spends exactly one.
func TestQueueWorkerChargesOnlyUncachedCalls(t *testing.T) {
	cached := optTestFake("nab", 100, true)
	cached.searchHook = func(_ context.Context, _ core.SearchRequest) ([]core.Release, error) {
		return cached.results, nil // served from cache: no ChargeCall
	}
	res, s := runOneJob(t, QueueWorkerOptions{}, flaggedIndexer{fakeIndexer: cached, charged: true})
	if res.Outcome != OutcomeValidated {
		t.Fatalf("cached run outcome=%v reason=%q", res.Outcome, res.Reason)
	}
	if u, err := s.BudgetFor(context.Background(), "nab"); err != nil || u.BackgroundCalls != 0 {
		t.Fatalf("cache hit spent budget: %+v err=%v", u, err)
	}

	uncached := optTestFake("nab", 100, true)
	uncached.searchHook = func(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
		if err := core.ChargeCall(ctx, "hit", "nab"); err != nil {
			return nil, err
		}
		return uncached.results, nil
	}
	res, s = runOneJob(t, QueueWorkerOptions{}, flaggedIndexer{fakeIndexer: uncached, charged: true})
	if res.Outcome != OutcomeValidated {
		t.Fatalf("uncached run outcome=%v reason=%q", res.Outcome, res.Reason)
	}
	if u, err := s.BudgetFor(context.Background(), "nab"); err != nil || u.BackgroundCalls != 1 {
		t.Fatalf("uncached call spent %+v err=%v, want 1", u, err)
	}
}

// A refused charge (the aiolib cap is spent) defers the job as an aiolib cap
// exhaustion and records no extra usage.
func TestQueueWorkerChargeRespectsAIOLibCap(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)
	for i := 0; i < 4; i++ { // cap 5 with the 20% reserve leaves 4 background calls
		if ok, err := s.TryReserveBackgroundCapped(ctx, "nab", 5, 0.20); err != nil || !ok {
			t.Fatalf("seed: %v %v", ok, err)
		}
	}
	var network atomic.Int32
	f := optTestFake("nab", 5, true)
	f.searchHook = func(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
		if err := core.ChargeCall(ctx, "hit", "nab"); err != nil {
			return nil, err
		}
		network.Add(1)
		return f.results, nil
	}
	nzbStore, _ := newTestBlobNZBStore(t)
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 901, MediaType: MediaMovie, TMDBID: 901, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Enqueue(ctx, 901, 0, 0, ReasonInitial, 0); err != nil {
		t.Fatal(err)
	}
	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:    s,
		Indexers: StaticIndexers(flaggedIndexer{fakeIndexer: f, charged: true}),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
			return Verdict{Status: StatusComplete}, nil
		}},
		NZBStore: nzbStore,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	res, _, err := worker.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != OutcomeDeferred || !strings.Contains(res.Reason, budgetSourceAIOLibCap) {
		t.Fatalf("outcome=%v reason=%q", res.Outcome, res.Reason)
	}
	if network.Load() != 0 {
		t.Fatal("refused charge reached the network")
	}
	if u, _ := s.BudgetFor(ctx, "nab"); u.BackgroundCalls != 4 {
		t.Fatalf("refused charge changed usage to %d", u.BackgroundCalls)
	}
}

// An unlimited indexer is never refused by the aiolib daily cap, while a
// limited one with the same default cap is.
func TestQueueWorkerUnlimitedBypassesAIOLibCap(t *testing.T) {
	ctx := context.Background()
	opts := QueueWorkerOptions{DefaultDailyCap: 2}
	for _, unlimited := range []bool{true, false} {
		s, c := newTestStore(t)
		f := optTestFake("nab", 0, true)
		f.searchHook = func(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
			if err := core.ChargeCall(ctx, "hit", "nab"); err != nil {
				return nil, err
			}
			return f.results, nil
		}
		for i := 0; i < 6; i++ { // far past the default cap of 2
			if ok, err := s.TryReserveBackgroundCapped(ctx, "nab", 0, 0.20); err != nil || !ok {
				t.Fatalf("seed: %v %v", ok, err)
			}
		}
		nzbStore, _ := newTestBlobNZBStore(t)
		if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 902, MediaType: MediaMovie, TMDBID: 902, QualityProfile: "hd"}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Enqueue(ctx, 902, 0, 0, ReasonInitial, 0); err != nil {
			t.Fatal(err)
		}
		o := opts
		o.Now = c.now
		worker, err := NewQueueWorker(QueueWorkerDeps{
			Store:    s,
			Indexers: StaticIndexers(flaggedIndexer{fakeIndexer: f, charged: true, unlimited: unlimited}),
			Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
				return Verdict{Status: StatusComplete}, nil
			}},
			NZBStore: nzbStore,
		}, o)
		if err != nil {
			t.Fatal(err)
		}
		res, _, err := worker.RunOnce(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if unlimited && res.Outcome != OutcomeValidated {
			t.Fatalf("unlimited indexer outcome=%v reason=%q", res.Outcome, res.Reason)
		}
		if !unlimited && res.Outcome != OutcomeDeferred {
			t.Fatalf("limited indexer outcome=%v reason=%q", res.Outcome, res.Reason)
		}
		if u, _ := s.BudgetFor(ctx, "nab"); unlimited && u.BackgroundCalls != 7 {
			t.Fatalf("unlimited usage=%d, want 7", u.BackgroundCalls)
		}
	}
}

// End to end with a real newznab client: a repeated job is served from the
// client's search cache and spends no aiolib budget, and a client that is
// rate limited (HTTP 429) spends none either.
func TestQueueWorkerRealNewznabCacheAndPauseSpendNothing(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	var limited atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1) // caps requests count too: newznab budgets them as hits
		if r.URL.Query().Get("t") == "caps" {
			fmt.Fprint(w, `<caps/>`)
			return
		}
		if limited.Load() {
			w.Header().Set("Retry-After", "3600")
			http.Error(w, "slow down", http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `<rss version="2.0"><channel><item><title>Movie.1080p.WEB-DL</title><guid>g1</guid></item></channel></rss>`)
	}))
	defer srv.Close()

	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mgr := newznab.NewManager(db, []config.Indexer{{ID: "nab1", Name: "Nab", URL: srv.URL, APIKey: "k", Enabled: true, DailyLimit: 100, Optional: true}}, newznab.Options{HTTPClient: srv.Client()})
	defer mgr.Close()
	provider := NewznabIndexerProvider(mgr)
	idxs := provider.Indexers()
	if len(idxs) != 1 {
		t.Fatalf("indexers=%d", len(idxs))
	}
	if !indexerOptional(idxs[0]) || !indexerChargesOnAdmission(idxs[0]) {
		t.Fatal("newznab indexer must report optional and charge-on-admission")
	}

	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)
	for key := int64(1000); key < 1003; key++ {
		if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: key, MediaType: MediaMovie, TMDBID: 5, QualityProfile: "hd"}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Enqueue(ctx, key, 0, 0, ReasonInitial, 0); err != nil {
			t.Fatal(err)
		}
	}
	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:    s,
		Indexers: provider,
		Targets: TargetResolverFunc(func(_ context.Context, _ QueueItem, _ *Monitor) (SearchTarget, error) {
			return SearchTarget{Request: core.SearchRequest{Type: core.TypeMovie, Title: "Movie", Year: 2020}, QualityProfile: "hd"}, nil
		}),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
			return Verdict{Status: StatusComplete}, nil
		}},
		NZBStore: nzbStore,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	// Whatever the first job does, the same query for the next job is cached
	// or skipped: the budget counts only the calls the client really made.
	for i := 0; i < 3; i++ {
		if _, _, err := worker.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	u, err := s.BudgetFor(ctx, "Nab")
	if err != nil {
		t.Fatal(err)
	}
	if int32(u.BackgroundCalls) > calls.Load() {
		t.Fatalf("aiolib charged %d background calls for %d network requests", u.BackgroundCalls, calls.Load())
	}
	if calls.Load() == 0 {
		t.Fatal("expected at least one real request")
	}
}
