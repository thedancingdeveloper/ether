package aiolib

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// Compile-time checks for QueueWorker's interfaces and adapters.
var (
	_ ReleaseValidator           = (*Validator)(nil)
	_ ConnectionCapacityProvider = (*Validator)(nil)
	_ ConnectionCapacityProvider = (*usenet.Fetcher)(nil)
	_ NZBStore                   = (*BlobCacheNZBStore)(nil)
	_ NZBStore                   = (*DurableNZBStore)(nil)
)

// fakeIndexer is an in-memory BudgetedIndexer for queue worker tests.
type fakeIndexer struct {
	name     string
	dailyCap int

	mu          sync.Mutex
	searchCalls int
	fetchCalls  int
	lastReq     core.SearchRequest
	results     []core.Release
	searchErr   error
	nzbs        map[string][]byte
	fetchErrs   map[string]error
	searchHook  func(ctx context.Context, req core.SearchRequest) ([]core.Release, error)
}

func (f *fakeIndexer) Name() string  { return f.name }
func (f *fakeIndexer) DailyCap() int { return f.dailyCap }

func (f *fakeIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	f.mu.Lock()
	f.searchCalls++
	f.lastReq = req
	hook := f.searchHook
	rels := append([]core.Release(nil), f.results...)
	serr := f.searchErr
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, req)
	}
	if serr != nil {
		return nil, serr
	}
	return rels, nil
}

func (f *fakeIndexer) FetchNZB(_ context.Context, rel core.Release) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetchCalls++
	if err, ok := f.fetchErrs[rel.ID]; ok {
		return nil, err
	}
	data, ok := f.nzbs[rel.ID]
	if !ok {
		return nil, core.ErrNotFound
	}
	return append([]byte(nil), data...), nil
}

func (f *fakeIndexer) counts() (searches, fetches int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.searchCalls, f.fetchCalls
}

// fakeBlocklist mimics resolver_bad (ReleaseBlocklist + ReleaseBatchBlockChecker).
type fakeBlocklist struct {
	mu      sync.Mutex
	bad     map[string]string
	listErr error
}

func newFakeBlocklist() *fakeBlocklist {
	return &fakeBlocklist{bad: make(map[string]string)}
}

func (b *fakeBlocklist) ReleaseBlocked(_ context.Context, id string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.listErr != nil {
		return false, b.listErr
	}
	_, ok := b.bad[id]
	return ok, nil
}

func (b *fakeBlocklist) ReleasesBlocked(_ context.Context, ids []string) (map[string]bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.listErr != nil {
		return nil, b.listErr
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		_, out[id] = b.bad[id]
	}
	return out, nil
}

func (b *fakeBlocklist) MarkBad(_ context.Context, id, reason string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bad[id] = reason
	return nil
}

func (b *fakeBlocklist) reason(id string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	r, ok := b.bad[id]
	return r, ok
}

type stubValidator struct {
	fn func(ctx context.Context, nzbData []byte) (Verdict, error)
}

func (v stubValidator) Validate(ctx context.Context, nzbData []byte) (Verdict, error) {
	return v.fn(ctx, nzbData)
}

func newTestBlobNZBStore(t *testing.T) (*BlobCacheNZBStore, *blobcache.Namespace) {
	t.Helper()
	cache, err := blobcache.Open(t.TempDir(), blobcache.Options{SweepPeriod: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	ns := cache.Namespace("aio_library_nzb", blobcache.Quota{MaxBytes: 64 << 20})
	nzbStore, err := NewBlobCacheNZBStore(ns)
	if err != nil {
		t.Fatal(err)
	}
	return nzbStore, ns
}

func TestQueuePriorityOrder(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	// Enqueue in scrambled/reverse priority order plus a future manual job.
	recheck, _, err := s.Enqueue(ctx, 1, 1, 1, ReasonRecheck, 0)
	if err != nil {
		t.Fatal(err)
	}
	initial, _, err := s.Enqueue(ctx, 2, 1, 1, ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}
	aired, _, err := s.Enqueue(ctx, 3, 1, 1, ReasonAired, 0)
	if err != nil {
		t.Fatal(err)
	}
	decay, _, err := s.Enqueue(ctx, 4, 1, 1, ReasonDecayReplace, 0)
	if err != nil {
		t.Fatal(err)
	}
	manual, _, err := s.Enqueue(ctx, 5, 1, 1, ReasonManual, 0)
	if err != nil {
		t.Fatal(err)
	}
	futureManual, _, err := s.Enqueue(ctx, 6, 1, 1, ReasonManual, c.t.Unix()+600)
	if err != nil {
		t.Fatal(err)
	}

	wantOrder := []QueueItem{manual, decay, aired, initial, recheck}
	for i, want := range wantOrder {
		got, err := s.ClaimNextPrioritized(ctx)
		if err != nil {
			t.Fatalf("claim %d: %v", i, err)
		}
		if got.ID != want.ID || got.Reason != want.Reason {
			t.Fatalf("claim %d: got id=%d reason=%q, want id=%d reason=%q", i, got.ID, got.Reason, want.ID, want.Reason)
		}
	}

	// Future-dated manual job must not be claimed yet.
	if _, err := s.ClaimNextPrioritized(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for future job, got %v", err)
	}
	c.advance(10 * time.Minute)
	got, err := s.ClaimNextPrioritized(ctx)
	if err != nil || got.ID != futureManual.ID {
		t.Fatalf("expected future manual job after advance, got %+v %v", got, err)
	}
}

func TestQueueWorkerHappyPath(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	// Start a real in-process NNTP test server and post a valid multi-segment video.
	srv := nntptest.Start(t, nntptest.Options{})
	post, err := srv.Post(map[string][]byte{"Movie.2026.1080p.mkv": makePayload(20*256, 3)}, 256, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fetcher := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 2)}, usenet.Options{Retries: 0})
	validator, err := NewValidator(fetcher, ValidatorOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}

	nzbStore, ns := newTestBlobNZBStore(t)
	bl := newFakeBlocklist()
	idx := &fakeIndexer{
		name:     "nzbgeek",
		dailyCap: 100,
		results: []core.Release{
			{
				ID:      "rel-good-1",
				Indexer: "nzbgeek",
				Name:    "Movie.2026.1080p.WEB-DL",
				Size:    4 << 30,
				Score:   95,
			},
		},
		nzbs: map[string][]byte{
			"rel-good-1": post.NZB,
		},
	}

	if _, err := s.UpsertMonitor(ctx, Monitor{
		CatalogKey:     42,
		MediaType:      MediaMovie,
		TMDBID:         999,
		QualityProfile: "1080p",
	}); err != nil {
		t.Fatal(err)
	}
	job, _, err := s.Enqueue(ctx, 42, 0, 0, ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}

	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idx),
		Validator: validator,
		NZBStore:  nzbStore,
		Blocklist: bl,
		Targets: TargetResolverFunc(func(_ context.Context, q QueueItem, mon *Monitor) (SearchTarget, error) {
			return SearchTarget{
				Request: core.SearchRequest{
					Type:  core.TypeMovie,
					Title: "Movie",
					Year:  2026,
					IDs:   core.IDs{TMDB: mon.TMDBID},
				},
				QualityProfile: mon.QualityProfile,
			}, nil
		}),
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}

	res, worked, err := worker.RunOnce(ctx)
	if err != nil || !worked {
		t.Fatalf("RunOnce: worked=%v err=%v", worked, err)
	}
	if res.Outcome != OutcomeValidated || res.Release == nil || res.Verdict == nil {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.Verdict.Status != StatusComplete || res.CandidatesTried != 1 {
		t.Fatalf("unexpected verdict/counts: %+v", res)
	}

	// Queue item transitioned to done.
	gotJob, err := s.GetQueueItem(ctx, job.ID)
	if err != nil || gotJob.State != QueueDone || gotJob.LastError != "" {
		t.Fatalf("queue item: %+v %v", gotJob, err)
	}

	// Validated release upserted as ready.
	rel, err := s.ReadyRelease(ctx, 42, 0, 0, "1080p")
	if err != nil {
		t.Fatalf("ReadyRelease: %v", err)
	}
	if rel.ReleaseID != "rel-good-1" || rel.Indexer != "nzbgeek" || rel.SizeBytes != 4<<30 ||
		rel.Status != ReleaseReady || rel.PAR2Repairable ||
		rel.CheckedAt != c.t.Unix() || rel.NextCheckAt != c.t.Add(DefaultInitialRecheckInterval).Unix() {
		t.Fatalf("unexpected validated release: %+v", rel)
	}

	// Stored .nzb blob matches byte-for-byte.
	src, err := ns.Open(blobcache.Ref(rel.NZBBlobKey))
	if err != nil {
		t.Fatalf("open blob %q: %v", rel.NZBBlobKey, err)
	}
	defer src.Close()
	storedBytes, err := io.ReadAll(src)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(storedBytes, post.NZB) {
		t.Fatalf("stored nzb mismatch: got %d bytes, want %d", len(storedBytes), len(post.NZB))
	}

	// Budget usage tracked both search and NZB fetch (2 background calls, 0 interactive).
	u, err := s.BudgetFor(ctx, "nzbgeek")
	if err != nil || u.BackgroundCalls != 2 || u.InteractiveCalls != 0 {
		t.Fatalf("budget usage: %+v %v", u, err)
	}
}

func TestQueueWorkerRepairableReleaseAndDurableStore(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	video, par2Idx, par2Vol := loadStreamPar2Fixture(t)
	srv := nntptest.Start(t, nntptest.Options{})
	post, err := srv.Post(map[string][]byte{
		"repair.mkv":         video,
		"stream.par2":        par2Idx,
		"stream.vol0+4.par2": par2Vol,
	}, 16384, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Delete 1 payload segment so the release is repairable via PAR2.
	vidFile := postedFileByName(t, post, "repair.mkv")
	srv.Remove(vidFile.Segments[2].MessageID)

	fetcher := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 2)}, usenet.Options{Retries: 0})
	validator, err := NewValidator(fetcher, ValidatorOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}

	durable, err := blobcache.OpenDurableStore(t.TempDir(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	nzbStore, err := NewDurableNZBStore(durable, "aio_library")
	if err != nil {
		t.Fatal(err)
	}

	idx := &fakeIndexer{
		name:     "slug",
		dailyCap: 50,
		results:  []core.Release{{ID: "rel-par2", Indexer: "slug", Name: "Show.S01E01.1080p", Size: int64(len(video)), Score: 80}},
		nzbs:     map[string][]byte{"rel-par2": post.NZB},
	}

	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 7, MediaType: MediaShow, TMDBID: 77, TVDBID: 88, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Enqueue(ctx, 7, 1, 1, ReasonAired, 0); err != nil {
		t.Fatal(err)
	}

	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idx),
		Validator: validator,
		NZBStore:  nzbStore,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}

	res, worked, err := worker.RunOnce(ctx)
	if err != nil || !worked || res.Outcome != OutcomeValidated {
		t.Fatalf("RunOnce: res=%+v worked=%v err=%v", res, worked, err)
	}
	if res.Verdict.Status != StatusRepairable || !res.Release.PAR2Repairable {
		t.Fatalf("expected repairable verdict and PAR2Repairable=true, got verdict=%+v release=%+v", res.Verdict, res.Release)
	}

	// Verify durable blob can be opened back.
	src, err := durable.Open("aio_library", blobcache.Ref(res.Release.NZBBlobKey))
	if err != nil {
		t.Fatalf("open durable blob: %v", err)
	}
	defer src.Close()
	gotNZB, _ := io.ReadAll(src)
	if !bytes.Equal(gotNZB, post.NZB) {
		t.Fatalf("durable nzb mismatch")
	}
}

func TestQueueWorkerCandidateFallbackOnUnrepairableNZB(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	srv := nntptest.Start(t, nntptest.Options{})
	badPost, err := srv.Post(map[string][]byte{"broken.mkv": makePayload(10*256, 1)}, 256, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Delete an article with no PAR2 recovery -> unrepairable.
	srv.Remove(postedFileByName(t, badPost, "broken.mkv").Segments[4].MessageID)

	goodPost, err := srv.Post(map[string][]byte{"healthy.mkv": makePayload(10*256, 2)}, 256, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}

	fetcher := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 2)}, usenet.Options{Retries: 0})
	validator, err := NewValidator(fetcher, ValidatorOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}

	nzbStore, _ := newTestBlobNZBStore(t)
	bl := newFakeBlocklist()
	// Pre-block top-scored candidate so worker must skip it without fetching.
	_ = bl.MarkBad(ctx, "rel-already-bad", "previous failure")

	idx := &fakeIndexer{
		name:     "nzbgeek",
		dailyCap: 100,
		results: []core.Release{
			{ID: "rel-already-bad", Indexer: "nzbgeek", Name: "Show.S01E02.2160p", Score: 100},
			{ID: "rel-unrepairable", Indexer: "nzbgeek", Name: "Show.S01E02.1080p.BROKEN", Score: 90},
			{ID: "rel-healthy", Indexer: "nzbgeek", Name: "Show.S01E02.1080p.PROPER", Score: 80, Size: 2 << 30},
		},
		nzbs: map[string][]byte{
			"rel-already-bad":  goodPost.NZB,
			"rel-unrepairable": badPost.NZB,
			"rel-healthy":      goodPost.NZB,
		},
	}

	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 10, MediaType: MediaShow, TMDBID: 55, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Enqueue(ctx, 10, 1, 2, ReasonInitial, 0); err != nil {
		t.Fatal(err)
	}

	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idx),
		Validator: validator,
		NZBStore:  nzbStore,
		Blocklist: bl,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}

	res, worked, err := worker.RunOnce(ctx)
	if err != nil || !worked {
		t.Fatalf("RunOnce: worked=%v err=%v", worked, err)
	}
	if res.Outcome != OutcomeValidated {
		t.Fatalf("expected OutcomeValidated, got %+v", res)
	}
	if res.CandidatesSkippedBlocked != 1 {
		t.Fatalf("expected 1 skipped blocked candidate, got %d", res.CandidatesSkippedBlocked)
	}
	if res.CandidatesTried != 2 {
		t.Fatalf("expected 2 candidates tried (unrepairable + healthy), got %d", res.CandidatesTried)
	}
	if res.Release.ReleaseID != "rel-healthy" {
		t.Fatalf("expected rel-healthy stored, got %+v", res.Release)
	}

	// Unrepairable candidate must have been recorded in resolver_bad.
	if reason, ok := bl.reason("rel-unrepairable"); !ok || reason == "" {
		t.Fatalf("expected rel-unrepairable in blocklist, got ok=%v reason=%q", ok, reason)
	}
	// Pre-blocked candidate was never fetched: 1 search + 2 fetches (unrepairable + healthy).
	searches, fetches := idx.counts()
	if searches != 1 || fetches != 2 {
		t.Fatalf("expected 1 search and 2 fetches, got searches=%d fetches=%d", searches, fetches)
	}
}

func TestQueueWorkerExhaustedCandidatesMarksFailed(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	nzbStore, _ := newTestBlobNZBStore(t)
	bl := newFakeBlocklist()
	idx := &fakeIndexer{
		name:     "nzbgeek",
		dailyCap: 100,
		results: []core.Release{
			{ID: "bad-1", Indexer: "nzbgeek", Name: "Rel.1", Score: 90},
			{ID: "bad-2", Indexer: "nzbgeek", Name: "Rel.2", Score: 80},
			{ID: "bad-3", Indexer: "nzbgeek", Name: "Rel.3", Score: 70},
		},
		nzbs: map[string][]byte{
			"bad-1": []byte("<nzb/>"),
			"bad-2": []byte("<nzb/>"),
			"bad-3": []byte("<nzb/>"),
		},
	}

	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 20, MediaType: MediaMovie, TMDBID: 20, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	job, _, err := s.Enqueue(ctx, 20, 0, 0, ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}

	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:    s,
		Indexers: StaticIndexers(idx),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
			return Verdict{Status: StatusUnrepairable, Reason: "insufficient par2 recovery blocks"}, nil
		}},
		NZBStore:  nzbStore,
		Blocklist: bl,
	}, QueueWorkerOptions{
		MaxCandidates: 2,
		Now:           c.now,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, worked, err := worker.RunOnce(ctx)
	if err != nil || !worked {
		t.Fatalf("RunOnce: worked=%v err=%v", worked, err)
	}
	if res.Outcome != OutcomeFailed || res.CandidatesTried != 2 {
		t.Fatalf("expected OutcomeFailed after 2 candidates, got %+v", res)
	}

	gotJob, err := s.GetQueueItem(ctx, job.ID)
	if err != nil || gotJob.State != QueueFailed || gotJob.LastError == "" {
		t.Fatalf("expected failed queue row with reason, got %+v %v", gotJob, err)
	}
	if _, ok := bl.reason("bad-1"); !ok {
		t.Fatal("expected bad-1 in blocklist")
	}
	if _, ok := bl.reason("bad-2"); !ok {
		t.Fatal("expected bad-2 in blocklist")
	}
	if _, ok := bl.reason("bad-3"); ok {
		t.Fatal("bad-3 should not have been tried beyond MaxCandidates=2")
	}
}

func TestQueueWorkerBudgetExhaustionDeferralAndInteractiveReserve(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	nzbStore, _ := newTestBlobNZBStore(t)
	// DailyCap=10 with default 20% interactive reserve -> BackgroundLimit=8, reserve=2.
	// Each successful single-candidate job uses 2 calls (1 search + 1 NZB fetch),
	// so exactly 4 jobs fit in today's background budget.
	idx := &fakeIndexer{
		name:     "nzbgeek",
		dailyCap: 10,
		nzbs:     make(map[string][]byte),
	}
	idx.searchHook = func(_ context.Context, req core.SearchRequest) ([]core.Release, error) {
		id := fmt.Sprintf("rel-%d", req.IDs.TMDB)
		idx.mu.Lock()
		idx.nzbs[id] = []byte("<nzb>" + id + "</nzb>")
		idx.mu.Unlock()
		return []core.Release{{ID: id, Indexer: "nzbgeek", Name: "Title-" + id, Score: 90}}, nil
	}

	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:    s,
		Indexers: StaticIndexers(idx),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
			return Verdict{Status: StatusComplete}, nil
		}},
		NZBStore: nzbStore,
	}, QueueWorkerOptions{
		InteractiveReserve: 0.20,
		Now:                c.now,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Enqueue 5 jobs.
	jobs := make([]QueueItem, 5)
	for i := 0; i < 5; i++ {
		key := int64(100 + i)
		if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: key, MediaType: MediaMovie, TMDBID: key, QualityProfile: "hd"}); err != nil {
			t.Fatal(err)
		}
		q, _, err := s.Enqueue(ctx, key, 0, 0, ReasonInitial, 0)
		if err != nil {
			t.Fatal(err)
		}
		jobs[i] = q
	}

	// First 4 jobs succeed (8 background calls used).
	for i := 0; i < 4; i++ {
		res, worked, err := worker.RunOnce(ctx)
		if err != nil || !worked || res.Outcome != OutcomeValidated {
			t.Fatalf("job %d: res=%+v worked=%v err=%v", i, res, worked, err)
		}
	}

	u, err := s.BudgetFor(ctx, "nzbgeek")
	if err != nil || u.BackgroundCalls != 8 || u.InteractiveCalls != 0 {
		t.Fatalf("after 4 jobs budget=%+v err=%v", u, err)
	}

	// 5th job must be deferred without touching the 20% interactive reserve!
	res, worked, err := worker.RunOnce(ctx)
	if err != nil || !worked {
		t.Fatalf("job 5 RunOnce: worked=%v err=%v", worked, err)
	}
	if res.Outcome != OutcomeDeferred {
		t.Fatalf("expected job 5 OutcomeDeferred, got %+v", res)
	}
	wantMidnight := nextUTCMidnight(c.t).Unix()
	if res.NotBefore != wantMidnight {
		t.Fatalf("deferred not_before=%d, want next UTC midnight %d", res.NotBefore, wantMidnight)
	}

	// Verify deferred job state: queued, not_before set, attempts unchanged (0).
	deferredID := res.Job.ID
	j5, err := s.GetQueueItem(ctx, deferredID)
	if err != nil || j5.State != QueueQueued || j5.NotBefore != wantMidnight || j5.Attempts != 0 {
		t.Fatalf("unexpected deferred queue row: %+v %v", j5, err)
	}

	// Background calls stayed strictly at 8; indexer was not queried for job 5.
	u, _ = s.BudgetFor(ctx, "nzbgeek")
	if u.BackgroundCalls != 8 || u.InteractiveCalls != 0 {
		t.Fatalf("background work touched interactive reserve: %+v", u)
	}
	searches, fetches := idx.counts()
	if searches != 4 || fetches != 4 {
		t.Fatalf("expected 4 searches and 4 fetches before reset, got %d/%d", searches, fetches)
	}

	// Calling RunOnce again before midnight does not re-claim the deferred job.
	if _, worked, err := worker.RunOnce(ctx); err != nil || worked {
		t.Fatalf("expected idle queue while deferred, got worked=%v err=%v", worked, err)
	}

	// Interactive playback still has its full 20% (2-call) reserve untouched.
	for i := 0; i < 2; i++ {
		if err := s.RecordInteractive(ctx, "nzbgeek"); err != nil {
			t.Fatal(err)
		}
	}
	u, _ = s.BudgetFor(ctx, "nzbgeek")
	if u.BackgroundCalls != 8 || u.InteractiveCalls != 2 {
		t.Fatalf("interactive reserve accounting: %+v", u)
	}

	// Advance clock to next UTC midnight: budget resets and job 5 runs and succeeds!
	c.t = nextUTCMidnight(c.t)
	res, worked, err = worker.RunOnce(ctx)
	if err != nil || !worked || res.Outcome != OutcomeValidated || res.Job.ID != deferredID {
		t.Fatalf("after midnight reset: res=%+v worked=%v err=%v", res, worked, err)
	}
	u, _ = s.BudgetFor(ctx, "nzbgeek")
	if u.DayUTC != "2026-06-16" || u.BackgroundCalls != 2 || u.InteractiveCalls != 0 {
		t.Fatalf("new day budget usage: %+v", u)
	}
}

func TestQueueWorkerInteractiveUsageCapsBackgroundTotal(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	nzbStore, _ := newTestBlobNZBStore(t)
	bl := newFakeBlocklist()
	// DailyCap=10, InteractiveReserve=20% (bgLimit=8).
	// Interactive playback already spent 9 calls today, leaving only 1 call
	// before hitting DailyCap=10.
	for i := 0; i < 9; i++ {
		if err := s.RecordInteractive(ctx, "nzbgeek"); err != nil {
			t.Fatal(err)
		}
	}

	idx := &fakeIndexer{
		name:     "nzbgeek",
		dailyCap: 10,
		results:  []core.Release{{ID: "rel-cap", Indexer: "nzbgeek", Name: "Movie.2026", Score: 90}},
		nzbs:     map[string][]byte{"rel-cap": []byte("<nzb/>")},
	}

	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 50, MediaType: MediaMovie, TMDBID: 50, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Enqueue(ctx, 50, 0, 0, ReasonInitial, 0); err != nil {
		t.Fatal(err)
	}

	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:    s,
		Indexers: StaticIndexers(idx),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
			return Verdict{Status: StatusComplete}, nil
		}},
		NZBStore:  nzbStore,
		Blocklist: bl,
	}, QueueWorkerOptions{
		InteractiveReserve: 0.20,
		BudgetDeferDelay:   30 * time.Minute,
		Now:                c.now,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Search consumes call #10 (bg=1, inter=9, total=10); FetchNZB is denied
	// by total DailyCap so job is deferred and candidate is NOT poisoned in blocklist.
	res, worked, err := worker.RunOnce(ctx)
	if err != nil || !worked || res.Outcome != OutcomeDeferred {
		t.Fatalf("expected OutcomeDeferred at total cap, got res=%+v worked=%v err=%v", res, worked, err)
	}
	if res.NotBefore != c.t.Add(30*time.Minute).Unix() {
		t.Fatalf("expected custom BudgetDeferDelay, got not_before=%d", res.NotBefore)
	}
	if _, poisoned := bl.reason("rel-cap"); poisoned {
		t.Fatal("budget-deferred candidate must not be recorded in resolver_bad")
	}
	u, _ := s.BudgetFor(ctx, "nzbgeek")
	if u.BackgroundCalls+u.InteractiveCalls != 10 {
		t.Fatalf("expected total calls capped at 10, got %+v", u)
	}
}

func TestQueueWorkerMultiIndexerBudgetFallback(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	nzbStore, _ := newTestBlobNZBStore(t)

	// idx1 has exhausted its background allowance (cap=5, reserve=20% -> bgLimit=4).
	for i := 0; i < 4; i++ {
		ok, err := s.TryReserveBackgroundCapped(ctx, "idx1", 5, 0.20)
		if err != nil || !ok {
			t.Fatalf("seed idx1: %v %v", ok, err)
		}
	}

	idx1 := &fakeIndexer{
		name:     "idx1",
		dailyCap: 5,
		results:  []core.Release{{ID: "r1", Indexer: "idx1", Name: "Movie.1080p", Score: 99}},
		nzbs:     map[string][]byte{"r1": []byte("<nzb>1</nzb>")},
	}
	idx2 := &fakeIndexer{
		name:     "idx2",
		dailyCap: 10,
		results:  []core.Release{{ID: "r2", Indexer: "idx2", Name: "Movie.1080p", Score: 95}},
		nzbs:     map[string][]byte{"r2": []byte("<nzb>2</nzb>")},
	}

	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 60, MediaType: MediaMovie, TMDBID: 60, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Enqueue(ctx, 60, 0, 0, ReasonInitial, 0); err != nil {
		t.Fatal(err)
	}

	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:    s,
		Indexers: StaticIndexers(idx1, idx2),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
			return Verdict{Status: StatusComplete}, nil
		}},
		NZBStore: nzbStore,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}

	res, worked, err := worker.RunOnce(ctx)
	if err != nil || !worked || res.Outcome != OutcomeValidated {
		t.Fatalf("expected fallback to idx2 to succeed, got res=%+v worked=%v err=%v", res, worked, err)
	}
	if res.Release.Indexer != "idx2" || res.Release.ReleaseID != "r2" {
		t.Fatalf("expected release from idx2, got %+v", res.Release)
	}
	s1, f1 := idx1.counts()
	if s1 != 0 || f1 != 0 {
		t.Fatalf("exhausted idx1 should not have been called, got %d/%d", s1, f1)
	}
}

func TestQueueWorkerTransientErrorRetriesWithoutPoisoningBlocklist(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	nzbStore, _ := newTestBlobNZBStore(t)
	bl := newFakeBlocklist()
	idx := &fakeIndexer{
		name:     "nzbgeek",
		dailyCap: 100,
		results:  []core.Release{{ID: "rel-flaky", Indexer: "nzbgeek", Name: "Movie.1080p", Score: 90}},
		nzbs:     map[string][]byte{"rel-flaky": []byte("<nzb/>")},
	}

	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 70, MediaType: MediaMovie, TMDBID: 70, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	job, _, err := s.Enqueue(ctx, 70, 0, 0, ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}

	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:    s,
		Indexers: StaticIndexers(idx),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
			return Verdict{}, errors.New("nntp connection reset")
		}},
		NZBStore:  nzbStore,
		Blocklist: bl,
	}, QueueWorkerOptions{
		MaxAttempts: 2,
		RetryDelay:  2 * time.Minute,
		Now:         c.now,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Attempt 1: transient error -> retried with RetryDelay, NOT blocklisted.
	res, worked, err := worker.RunOnce(ctx)
	if err != nil || !worked || res.Outcome != OutcomeRetried {
		t.Fatalf("attempt 1: res=%+v worked=%v err=%v", res, worked, err)
	}
	if _, blocked := bl.reason("rel-flaky"); blocked {
		t.Fatal("transient validator error must not add release to resolver_bad")
	}
	got, _ := s.GetQueueItem(ctx, job.ID)
	if got.State != QueueQueued || got.Attempts != 1 || got.NotBefore != c.t.Add(2*time.Minute).Unix() {
		t.Fatalf("unexpected row after attempt 1: %+v", got)
	}

	// Attempt 2: hits MaxAttempts -> terminal QueueFailed.
	c.advance(2 * time.Minute)
	res, worked, err = worker.RunOnce(ctx)
	if err != nil || !worked || res.Outcome != OutcomeFailed {
		t.Fatalf("attempt 2: res=%+v worked=%v err=%v", res, worked, err)
	}
	got, _ = s.GetQueueItem(ctx, job.ID)
	if got.State != QueueFailed || got.Attempts != 2 {
		t.Fatalf("unexpected row after attempt 2: %+v", got)
	}
}

func TestQueueWorkerRunLoopAndStaleRecovery(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)

	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 80, MediaType: MediaMovie, TMDBID: 80, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	job, _, err := s.Enqueue(ctx, 80, 0, 0, ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crashed worker leaving the job stuck in running 30 minutes ago.
	if _, err := s.ClaimNextPrioritized(ctx); err != nil {
		t.Fatal(err)
	}
	c.advance(30 * time.Minute)

	var done atomic.Bool
	idx := &fakeIndexer{
		name:     "nzbgeek",
		dailyCap: 100,
		results:  []core.Release{{ID: "rel-recovered", Indexer: "nzbgeek", Name: "Recovered.1080p", Score: 90}},
		nzbs:     map[string][]byte{"rel-recovered": []byte("<nzb/>")},
	}

	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:    s,
		Indexers: StaticIndexers(idx),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
			done.Store(true)
			return Verdict{Status: StatusComplete}, nil
		}},
		NZBStore: nzbStore,
	}, QueueWorkerOptions{
		PollInterval: 10 * time.Millisecond,
		StaleTimeout: 15 * time.Minute,
		Now:          c.now,
	})
	if err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() {
		errCh <- worker.Run(ctx)
	}()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if j, err := s.GetQueueItem(context.Background(), job.ID); err == nil && j.State == QueueDone {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()

	if runErr := <-errCh; !errors.Is(runErr, context.Canceled) {
		t.Fatalf("expected context.Canceled from Run, got %v", runErr)
	}
	if !done.Load() {
		t.Fatal("stale running job was not recovered and processed")
	}
	if _, err := s.ReadyRelease(context.Background(), 80, 0, 0, "hd"); err != nil {
		t.Fatalf("expected validated release after recovery: %v", err)
	}
}

func TestQueueWorkerBudgetStatusAndConstructorValidation(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)
	val := stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) { return Verdict{Status: StatusComplete}, nil }}
	idx := &fakeIndexer{name: "nzbgeek", dailyCap: 50}

	if _, err := NewQueueWorker(QueueWorkerDeps{Indexers: StaticIndexers(idx), Validator: val, NZBStore: nzbStore}, QueueWorkerOptions{}); err == nil {
		t.Fatal("nil store accepted")
	}
	if _, err := NewQueueWorker(QueueWorkerDeps{Store: s, Validator: val, NZBStore: nzbStore}, QueueWorkerOptions{}); err == nil {
		t.Fatal("nil indexers accepted")
	}
	if _, err := NewQueueWorker(QueueWorkerDeps{Store: s, Indexers: StaticIndexers(idx), NZBStore: nzbStore}, QueueWorkerOptions{}); err == nil {
		t.Fatal("nil validator accepted")
	}
	if _, err := NewQueueWorker(QueueWorkerDeps{Store: s, Indexers: StaticIndexers(idx), Validator: val}, QueueWorkerOptions{}); err == nil {
		t.Fatal("nil nzbStore accepted")
	}
	if NewznabIndexerProvider(nil).Indexers() != nil {
		t.Fatal("expected nil indexers from nil newznab manager")
	}

	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idx),
		Validator: val,
		NZBStore:  nzbStore,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	if got := worker.BackgroundLimitFor(50); got != 40 {
		t.Fatalf("BackgroundLimitFor(50) = %d, want 40", got)
	}
	if _, err := s.TryReserveBackgroundCapped(ctx, "nzbgeek", 50, DefaultInteractiveReserve); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordInteractive(ctx, "nzbgeek"); err != nil {
		t.Fatal(err)
	}

	statuses, err := worker.BudgetStatus(ctx)
	if err != nil || len(statuses) != 1 {
		t.Fatalf("BudgetStatus: %+v %v", statuses, err)
	}
	st := statuses[0]
	if st.Indexer != "nzbgeek" || st.DailyCap != 50 || st.BackgroundLimit != 40 ||
		st.BackgroundCalls != 1 || st.InteractiveCalls != 1 || st.BackgroundRemaining != 39 {
		t.Fatalf("unexpected budget status: %+v", st)
	}

	// An indexer with DailyCap() == 0 defaults to unlimited (0 / uncapped) and
	// allows background reservations without refusing.
	autoIdx := &fakeIndexer{name: "auto-idx", dailyCap: 0}
	if ok, err := s.TryReserveBackgroundCapped(ctx, "auto-idx", 0, DefaultInteractiveReserve); err != nil || !ok {
		t.Fatalf("TryReserveBackgroundCapped(uncapped) = %v, %v; want true, nil", ok, err)
	}
	workerAuto, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idx, autoIdx),
		Validator: val,
		NZBStore:  nzbStore,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	statuses, err = workerAuto.BudgetStatus(ctx)
	if err != nil || len(statuses) != 2 {
		t.Fatalf("BudgetStatus(auto): %+v %v", statuses, err)
	}
	if statuses[1].Indexer != "auto-idx" || statuses[1].DailyCap != 0 || statuses[1].BackgroundLimit != 0 || statuses[1].BackgroundCalls != 1 || statuses[1].BackgroundRemaining != 0 {
		t.Fatalf("unexpected uncapped budget status: %+v", statuses[1])
	}
}

type fakeConnCapacity struct {
	conns atomic.Int32
}

func (f *fakeConnCapacity) MaxConnections() int {
	return int(f.conns.Load())
}

type fakeCapacityValidator struct {
	validate func(ctx context.Context, nzbData []byte) (Verdict, error)
	conns    atomic.Int32
}

func (f *fakeCapacityValidator) Validate(ctx context.Context, nzbData []byte) (Verdict, error) {
	return f.validate(ctx, nzbData)
}

func (f *fakeCapacityValidator) MaxConnections() int {
	return int(f.conns.Load())
}

type fakePrefetchCapacity struct {
	maxConns      atomic.Int32
	prefetchConns atomic.Int32
}

func (f *fakePrefetchCapacity) MaxConnections() int {
	return int(f.maxConns.Load())
}

func (f *fakePrefetchCapacity) PrefetchConnections() int {
	return int(f.prefetchConns.Load())
}

type fakePrefetchFetcher struct {
	maxConns      atomic.Int32
	prefetchConns atomic.Int32
}

func (f *fakePrefetchFetcher) Stat(context.Context, string) (bool, error) {
	return true, nil
}

func (f *fakePrefetchFetcher) Body(context.Context, string, []string, core.Priority) ([]byte, error) {
	return nil, nil
}

func (f *fakePrefetchFetcher) MaxConnections() int {
	return int(f.maxConns.Load())
}

func (f *fakePrefetchFetcher) PrefetchConnections() int {
	return int(f.prefetchConns.Load())
}

func TestQueueWorker_TargetConcurrencyScaling(t *testing.T) {
	s, c := newTestStore(t)
	idx := &fakeIndexer{name: "nzbgeek", dailyCap: 0}
	nzbStore, _ := newTestBlobNZBStore(t)

	// An explicit MaxConcurrency lifts the default validation cap.
	const explicitMax = 128
	capProvider := &fakeConnCapacity{}
	var playbackActive atomic.Bool

	val := &fakeCapacityValidator{
		validate: func(context.Context, []byte) (Verdict, error) {
			return Verdict{Status: StatusComplete}, nil
		},
	}
	w, err := NewQueueWorker(QueueWorkerDeps{
		Store:          s,
		Indexers:       StaticIndexers(idx),
		Validator:      val,
		NZBStore:       nzbStore,
		Connections:    capProvider,
		PlaybackActive: playbackActive.Load,
	}, QueueWorkerOptions{Now: c.now, MaxConcurrency: explicitMax})
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		conns int32
		want  int
	}{
		{0, 1},
		{2, 1},
		{4, 1},
		{20, 5},
		{200, 50},
		{400, 100},
		{1000, explicitMax},
	}
	for _, tc := range cases {
		capProvider.conns.Store(tc.conns)
		if got := w.ValidationConcurrency(); got != tc.want {
			t.Fatalf("conns=%d: ValidationConcurrency() = %d, want %d", tc.conns, got, tc.want)
		}
		wantSearch := min(tc.want*SearchStageFactor, explicitMax)
		if got := w.TargetConcurrency(); got != wantSearch {
			t.Fatalf("conns=%d: TargetConcurrency() = %d, want %d", tc.conns, got, wantSearch)
		}
	}

	// Active playback scales each stage to a quarter instead of dropping to 1;
	// the Usenet semaphores protect the viewer per request.
	capProvider.conns.Store(400)
	playbackActive.Store(true)
	if got := w.ValidationConcurrency(); got != 25 {
		t.Fatalf("playback active: ValidationConcurrency() = %d, want 25", got)
	}
	// Search stage: min(100*2, 128) = 128, a quarter during playback.
	if got := w.TargetConcurrency(); got != 32 {
		t.Fatalf("playback active: TargetConcurrency() = %d, want 32", got)
	}
	capProvider.conns.Store(8)
	if got := w.ValidationConcurrency(); got != 1 {
		t.Fatalf("playback active, small pool: ValidationConcurrency() = %d, want 1", got)
	}
	capProvider.conns.Store(400)
	playbackActive.Store(false)
	if got := w.ValidationConcurrency(); got != 100 {
		t.Fatalf("playback inactive: ValidationConcurrency() = %d, want 100", got)
	}

	// Auto-discovery from Validator when deps.Connections is omitted.
	val.conns.Store(400)
	wAuto, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idx),
		Validator: val,
		NZBStore:  nzbStore,
	}, QueueWorkerOptions{Now: c.now, MaxConcurrency: explicitMax})
	if err != nil {
		t.Fatal(err)
	}
	if got := wAuto.ValidationConcurrency(); got != 100 {
		t.Fatalf("auto-discovered validator capacity: ValidationConcurrency() = %d, want 100", got)
	}

	// Explicit Concurrency option overrides dynamic calculation.
	wExplicit, err := NewQueueWorker(QueueWorkerDeps{
		Store:       s,
		Indexers:    StaticIndexers(idx),
		Validator:   val,
		NZBStore:    nzbStore,
		Connections: capProvider,
	}, QueueWorkerOptions{Now: c.now, Concurrency: 12})
	if err != nil {
		t.Fatal(err)
	}
	if got := wExplicit.TargetConcurrency(); got != 12 {
		t.Fatalf("explicit concurrency: TargetConcurrency() = %d, want 12", got)
	}
}

func TestQueueWorker_TargetConcurrencyPrefersPrefetchCapacity(t *testing.T) {
	s, c := newTestStore(t)
	idx := &fakeIndexer{name: "nzbgeek", dailyCap: 0}
	nzbStore, _ := newTestBlobNZBStore(t)

	// Simulate multi-provider pool: 150 total MaxConnections across all tiers,
	// but only 12 PrefetchConnections on the primary tier (e.g. 50 * 0.25).
	capProvider := &fakePrefetchCapacity{}
	capProvider.maxConns.Store(150)
	capProvider.prefetchConns.Store(12)

	val := &fakeCapacityValidator{
		validate: func(context.Context, []byte) (Verdict, error) {
			return Verdict{Status: StatusComplete}, nil
		},
	}
	w, err := NewQueueWorker(QueueWorkerDeps{
		Store:       s,
		Indexers:    StaticIndexers(idx),
		Validator:   val,
		NZBStore:    nzbStore,
		Connections: capProvider,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	if got := w.ValidationConcurrency(); got != 3 {
		t.Fatalf("ValidationConcurrency() = %d, want 3 (12/4, not 150/4=37)", got)
	}

	// If primary tier has 0 usable prefetch connections, clamp safely to 1
	// rather than falling back to total MaxConnections().
	capProvider.prefetchConns.Store(0)
	if got := w.ValidationConcurrency(); got != 1 {
		t.Fatalf("prefetchConns=0: ValidationConcurrency() = %d, want 1", got)
	}

	// Auto-discovery through real *Validator wrapping a PrefetchCapacityProvider fetcher.
	pf := &fakePrefetchFetcher{}
	pf.maxConns.Store(150)
	pf.prefetchConns.Store(16)
	realVal, err := NewValidator(pf, ValidatorOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	wAuto, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idx),
		Validator: realVal,
		NZBStore:  nzbStore,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	if got := wAuto.ValidationConcurrency(); got != 4 {
		t.Fatalf("auto-discovered Validator ValidationConcurrency() = %d, want 4", got)
	}
}

func TestQueueWorker_ParallelRunThroughputAndBackpressure(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	const totalJobs = 24
	const targetWorkers = 8
	const connCount = targetWorkers * DefaultConnectionsPerWorker // 32 -> 8 workers

	idx := &fakeIndexer{
		name:     "nzbgeek",
		dailyCap: 0,
		searchHook: func(_ context.Context, req core.SearchRequest) ([]core.Release, error) {
			id := fmt.Sprintf("rel-%d", req.IDs.TMDB)
			return []core.Release{{
				ID:       id,
				Name:     fmt.Sprintf("Movie.%d.1080p", req.IDs.TMDB),
				Protocol: core.ProtocolUsenet,
				Size:     1 << 30,
				Score:    100,
			}}, nil
		},
		nzbs: map[string][]byte{},
	}
	jobIDs := make([]int64, 0, totalJobs)
	for i := 1; i <= totalJobs; i++ {
		mon, err := s.UpsertMonitor(ctx, Monitor{
			CatalogKey:     int64(1000 + i),
			MediaType:      MediaMovie,
			TMDBID:         int64(1000 + i),
			QualityProfile: "1080p",
		})
		if err != nil {
			t.Fatal(err)
		}
		idx.nzbs[fmt.Sprintf("rel-%d", mon.TMDBID)] = []byte("<nzb/>")
		job, _, err := s.Enqueue(ctx, mon.CatalogKey, 0, 0, ReasonInitial, 0)
		if err != nil {
			t.Fatal(err)
		}
		jobIDs = append(jobIDs, job.ID)
	}

	var (
		inFlight atomic.Int32
		peak     atomic.Int32
		done     atomic.Int32
	)
	allDone := make(chan struct{})
	val := &fakeCapacityValidator{
		validate: func(vctx context.Context, _ []byte) (Verdict, error) {
			cur := inFlight.Add(1)
			for {
				prev := peak.Load()
				if cur <= prev || peak.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)

			select {
			case <-vctx.Done():
				return Verdict{Err: vctx.Err()}, vctx.Err()
			case <-time.After(25 * time.Millisecond):
			}
			if done.Add(1) == totalJobs {
				close(allDone)
			}
			return Verdict{Status: StatusComplete, TotalArticles: 10, CheckedArticles: 10}, nil
		},
	}
	val.conns.Store(connCount)

	nzbStore, _ := newTestBlobNZBStore(t)
	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idx),
		Validator: val,
		NZBStore:  nzbStore,
	}, QueueWorkerOptions{
		Now:          c.now,
		PollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	runErr := make(chan error, 1)
	go func() {
		runErr <- worker.Run(runCtx)
	}()

	select {
	case <-allDone:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for %d parallel jobs (completed %d)", totalJobs, done.Load())
	}

	// Wait briefly for Ack/UpsertValidatedRelease of all jobs, then stop.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		allAcked := true
		for _, jid := range jobIDs {
			j, err := s.GetQueueItem(ctx, jid)
			if err != nil || j.State != QueueDone {
				allAcked = false
				break
			}
		}
		if allAcked {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-runErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run() error = %v, want context.Canceled", err)
	}

	gotPeak := int(peak.Load())
	if gotPeak < 4 {
		t.Fatalf("expected parallel execution (peak >= 4), got peak=%d", gotPeak)
	}
	if gotPeak > targetWorkers {
		t.Fatalf("backpressure violated: peak=%d exceeded targetWorkers=%d", gotPeak, targetWorkers)
	}
	for _, jid := range jobIDs {
		j, err := s.GetQueueItem(ctx, jid)
		if err != nil {
			t.Fatal(err)
		}
		if j.State != QueueDone {
			t.Fatalf("job %d state = %s, want %s", jid, j.State, QueueDone)
		}
	}
}

func TestQueueWorker_PlaybackThrottlesParallelRun(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	const totalJobs = 6
	idx := &fakeIndexer{
		name:     "nzbgeek",
		dailyCap: 0,
		searchHook: func(_ context.Context, req core.SearchRequest) ([]core.Release, error) {
			return []core.Release{{
				ID:       fmt.Sprintf("rel-%d", req.IDs.TMDB),
				Name:     fmt.Sprintf("Movie.%d.1080p", req.IDs.TMDB),
				Protocol: core.ProtocolUsenet,
				Size:     1 << 30,
				Score:    100,
			}}, nil
		},
		nzbs: map[string][]byte{},
	}
	for i := 1; i <= totalJobs; i++ {
		mon, err := s.UpsertMonitor(ctx, Monitor{
			CatalogKey:     int64(2000 + i),
			MediaType:      MediaMovie,
			TMDBID:         int64(2000 + i),
			QualityProfile: "1080p",
		})
		if err != nil {
			t.Fatal(err)
		}
		idx.nzbs[fmt.Sprintf("rel-%d", mon.TMDBID)] = []byte("<nzb/>")
		if _, _, err := s.Enqueue(ctx, mon.CatalogKey, 0, 0, ReasonInitial, 0); err != nil {
			t.Fatal(err)
		}
	}

	var (
		inFlight atomic.Int32
		peak     atomic.Int32
		done     atomic.Int32
	)
	allDone := make(chan struct{})
	val := &fakeCapacityValidator{
		validate: func(vctx context.Context, _ []byte) (Verdict, error) {
			cur := inFlight.Add(1)
			for {
				prev := peak.Load()
				if cur <= prev || peak.CompareAndSwap(prev, cur) {
					break
				}
			}
			defer inFlight.Add(-1)
			time.Sleep(15 * time.Millisecond)
			if done.Add(1) == totalJobs {
				close(allDone)
			}
			return Verdict{Status: StatusComplete}, nil
		},
	}
	// 16 conns -> 4 validation slots; playback scales them to max(1, 4/4) = 1.
	val.conns.Store(16)

	nzbStore, _ := newTestBlobNZBStore(t)
	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:          s,
		Indexers:       StaticIndexers(idx),
		Validator:      val,
		NZBStore:       nzbStore,
		PlaybackActive: func() bool { return true },
	}, QueueWorkerOptions{
		Now:          c.now,
		PollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	runErr := make(chan error, 1)
	go func() {
		runErr <- worker.Run(runCtx)
	}()

	select {
	case <-allDone:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for playback-throttled jobs")
	}
	cancel()
	<-runErr

	if gotPeak := int(peak.Load()); gotPeak != 1 {
		t.Fatalf("expected playback-throttled peak=1, got %d", gotPeak)
	}
}

func TestQueueNewestFirstOrderingMoviesAndEpisodes(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t)

	// 1. Movies with explicit sort_date (e.g. 2015, 2026, 2021, pre-1970, unknown).
	m2015, _, err := s.EnqueueWithSortDate(ctx, 101, 0, 0, ReasonInitial, 0, time.Date(2015, 5, 1, 0, 0, 0, 0, time.UTC).Unix())
	if err != nil {
		t.Fatal(err)
	}
	mUnknown, _, err := s.EnqueueWithSortDate(ctx, 102, 0, 0, ReasonInitial, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	m2026, _, err := s.EnqueueWithSortDate(ctx, 103, 0, 0, ReasonInitial, 0, time.Date(2026, 3, 15, 0, 0, 0, 0, time.UTC).Unix())
	if err != nil {
		t.Fatal(err)
	}
	m1968, _, err := s.EnqueueWithSortDate(ctx, 104, 0, 0, ReasonInitial, 0, time.Date(1968, 4, 2, 0, 0, 0, 0, time.UTC).Unix())
	if err != nil {
		t.Fatal(err)
	}
	m2021, _, err := s.EnqueueWithSortDate(ctx, 105, 0, 0, ReasonInitial, 0, time.Date(2021, 10, 22, 0, 0, 0, 0, time.UTC).Unix())
	if err != nil {
		t.Fatal(err)
	}
	// Manual job on an older movie must still beat initial backfill.
	mManualOld, _, err := s.EnqueueWithSortDate(ctx, 106, 0, 0, ReasonManual, 0, time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).Unix())
	if err != nil {
		t.Fatal(err)
	}

	wantMovieOrder := []int64{mManualOld.ID, m2026.ID, m2021.ID, m2015.ID, m1968.ID, mUnknown.ID}
	for i, wantID := range wantMovieOrder {
		got, err := s.ClaimNextPrioritized(ctx)
		if err != nil {
			t.Fatalf("movie claim %d: %v", i, err)
		}
		if got.ID != wantID {
			t.Fatalf("movie claim %d: got id=%d (key=%d sort=%d), want id=%d", i, got.ID, got.CatalogKey, got.SortDate, wantID)
		}
		if err := s.Ack(ctx, got.ID); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Episodes with air_date in library_episode_monitors and fallback season/episode/id DESC.
	if err := s.SetEpisodeMonitors(ctx, []EpisodeMonitor{
		{CatalogKey: 200, Season: 1, Episode: 1, Monitored: true, AirDate: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).Unix()},
		{CatalogKey: 200, Season: 3, Episode: 2, Monitored: true, AirDate: time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC).Unix()},
		{CatalogKey: 200, Season: 2, Episode: 4, Monitored: true, AirDate: time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC).Unix()},
		// Unknown air_date (0): should fall back to season DESC, episode DESC, id DESC.
		{CatalogKey: 201, Season: 1, Episode: 1, Monitored: true, AirDate: 0},
		{CatalogKey: 201, Season: 5, Episode: 10, Monitored: true, AirDate: 0},
		{CatalogKey: 201, Season: 5, Episode: 2, Monitored: true, AirDate: 0},
		{CatalogKey: 201, Season: 2, Episode: 5, Monitored: true, AirDate: 0},
	}); err != nil {
		t.Fatal(err)
	}
	ep1, _, _ := s.Enqueue(ctx, 200, 1, 1, ReasonInitial, 0)
	ep2, _, _ := s.Enqueue(ctx, 200, 3, 2, ReasonInitial, 0)
	ep3, _, _ := s.Enqueue(ctx, 200, 2, 4, ReasonInitial, 0)
	fb1, _, _ := s.Enqueue(ctx, 201, 1, 1, ReasonInitial, 0)
	fb2, _, _ := s.Enqueue(ctx, 201, 5, 2, ReasonInitial, 0)
	fb3, _, _ := s.Enqueue(ctx, 201, 2, 5, ReasonInitial, 0)
	fb4, _, _ := s.Enqueue(ctx, 201, 5, 10, ReasonInitial, 0)

	wantEpOrder := []int64{ep2.ID, ep3.ID, ep1.ID, fb4.ID, fb2.ID, fb3.ID, fb1.ID}
	for i, wantID := range wantEpOrder {
		got, err := s.ClaimNextPrioritized(ctx)
		if err != nil {
			t.Fatalf("episode claim %d: %v", i, err)
		}
		if got.ID != wantID {
			t.Fatalf("episode claim %d: got id=%d (key=%d S%02dE%02d), want id=%d", i, got.ID, got.CatalogKey, got.Season, got.Episode, wantID)
		}
		if err := s.Ack(ctx, got.ID); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Verify catalog_titles integration when catalog_titles table exists.
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE catalog_titles (
		key INTEGER PRIMARY KEY,
		type TEXT NOT NULL,
		show_key INTEGER NOT NULL DEFAULT 0,
		season INTEGER NOT NULL DEFAULT 0,
		episode INTEGER NOT NULL DEFAULT 0,
		year INTEGER NOT NULL DEFAULT 0,
		released_ts INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,year,released_ts) VALUES
		(301,'movie',2010,0),
		(302,'movie',2026,?)`, time.Date(2026, 7, 4, 0, 0, 0, 0, time.UTC).Unix()); err != nil {
		t.Fatal(err)
	}
	catOld, _, err := s.Enqueue(ctx, 301, 0, 0, ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}
	catNew, _, err := s.Enqueue(ctx, 302, 0, 0, ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}
	got1, err := s.ClaimNextPrioritized(ctx)
	if err != nil || got1.ID != catNew.ID {
		t.Fatalf("catalog_titles claim 1: got %+v err=%v, want id=%d", got1, err, catNew.ID)
	}
	_ = s.Ack(ctx, got1.ID)
	got2, err := s.ClaimNextPrioritized(ctx)
	if err != nil || got2.ID != catOld.ID {
		t.Fatalf("catalog_titles claim 2: got %+v err=%v, want id=%d", got2, err, catOld.ID)
	}
}

func TestQueueParallelCrossLibraryMovieAndTV(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	// Enqueue 12 TV episodes (2026) BEFORE 4 movies (2015). Without
	// cross-library balancing, all 12 TV episodes would drain before any movie.
	if _, err := s.UpsertMonitor(ctx, Monitor{
		CatalogKey:     5000,
		MediaType:      MediaShow,
		TMDBID:         5000,
		QualityProfile: "hd",
	}); err != nil {
		t.Fatal(err)
	}
	var epMonitors []EpisodeMonitor
	for ep := 1; ep <= 12; ep++ {
		epMonitors = append(epMonitors, EpisodeMonitor{
			CatalogKey: 5000,
			Season:     1,
			Episode:    ep,
			Monitored:  true,
			AirDate:    time.Date(2026, 5, ep, 0, 0, 0, 0, time.UTC).Unix(),
		})
	}
	if err := s.SetEpisodeMonitors(ctx, epMonitors); err != nil {
		t.Fatal(err)
	}
	for ep := 1; ep <= 12; ep++ {
		if _, _, err := s.Enqueue(ctx, 5000, 1, ep, ReasonInitial, 0); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 4; i++ {
		key := int64(6000 + i)
		if _, err := s.UpsertMonitor(ctx, Monitor{
			CatalogKey:     key,
			MediaType:      MediaMovie,
			TMDBID:         key,
			QualityProfile: "hd",
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.EnqueueWithSortDate(ctx, key, 0, 0, ReasonInitial, 0, time.Date(2015, 1, 1+i, 0, 0, 0, 0, time.UTC).Unix()); err != nil {
			t.Fatal(err)
		}
	}

	// Claim 4 concurrent jobs (simulating 4 workers) without Acking: must
	// balance 2 movies and 2 shows.
	var claimed []QueueItem
	movies, shows := 0, 0
	for i := 0; i < 4; i++ {
		job, err := s.ClaimNextPrioritized(ctx)
		if err != nil {
			t.Fatalf("concurrent claim %d: %v", i, err)
		}
		claimed = append(claimed, job)
		if job.CatalogKey >= 6000 {
			movies++
		} else {
			shows++
		}
	}
	if movies != 2 || shows != 2 {
		t.Fatalf("expected 2 movies and 2 shows in first 4 concurrent claims, got movies=%d shows=%d", movies, shows)
	}

	// Return all 4 jobs to queued via Ack/Re-enqueue? Easier: test QueueWorker.Run
	// directly with a fresh store so we verify real concurrent worker execution.
	for _, j := range claimed {
		_ = s.Ack(ctx, j.ID)
	}
	// Drain remaining 2 movies and 10 shows to ensure all workers stay busy when
	// only shows remain.
	remMovies, remShows := 0, 0
	for {
		j, err := s.ClaimNextPrioritized(ctx)
		if errors.Is(err, ErrNotFound) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if j.CatalogKey >= 6000 {
			remMovies++
		} else {
			remShows++
		}
		_ = s.Ack(ctx, j.ID)
	}
	if remMovies != 2 || remShows != 10 {
		t.Fatalf("expected remaining 2 movies and 10 shows, got movies=%d shows=%d", remMovies, remShows)
	}

	// Part 2: Concurrent QueueWorker.Run with 20 TV episodes (queued first, 2026)
	// and 4 Movies (queued after, 2015) and 4 workers.
	s2, c2 := newTestStore(t)
	_ = c
	if _, err := s2.UpsertMonitor(ctx, Monitor{
		CatalogKey:     7000,
		MediaType:      MediaShow,
		TMDBID:         7000,
		QualityProfile: "hd",
	}); err != nil {
		t.Fatal(err)
	}
	var epMon2 []EpisodeMonitor
	for ep := 1; ep <= 20; ep++ {
		epMon2 = append(epMon2, EpisodeMonitor{
			CatalogKey: 7000,
			Season:     1,
			Episode:    ep,
			Monitored:  true,
			AirDate:    time.Date(2026, 6, ep, 0, 0, 0, 0, time.UTC).Unix(),
		})
	}
	if err := s2.SetEpisodeMonitors(ctx, epMon2); err != nil {
		t.Fatal(err)
	}
	for ep := 1; ep <= 20; ep++ {
		if _, _, err := s2.Enqueue(ctx, 7000, 1, ep, ReasonInitial, 0); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 4; i++ {
		key := int64(8000 + i)
		if _, err := s2.UpsertMonitor(ctx, Monitor{
			CatalogKey:     key,
			MediaType:      MediaMovie,
			TMDBID:         key,
			QualityProfile: "hd",
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s2.EnqueueWithSortDate(ctx, key, 0, 0, ReasonInitial, 0, time.Date(2015, 2, 1+i, 0, 0, 0, 0, time.UTC).Unix()); err != nil {
			t.Fatal(err)
		}
	}

	var mu sync.Mutex
	var startOrder []int64
	const totalJobs = 24
	var done atomic.Int32
	allDone := make(chan struct{})

	idx := &fakeIndexer{
		name:     "nzbgeek",
		dailyCap: 0,
		searchHook: func(_ context.Context, req core.SearchRequest) ([]core.Release, error) {
			mu.Lock()
			startOrder = append(startOrder, req.IDs.TMDB)
			mu.Unlock()
			return []core.Release{{
				ID:       fmt.Sprintf("rel-%d-%d-%d", req.IDs.TMDB, req.Season, req.Episode),
				Name:     fmt.Sprintf("Title.%d.S%02dE%02d.1080p", req.IDs.TMDB, req.Season, req.Episode),
				Protocol: core.ProtocolUsenet,
				Size:     1 << 30,
				Score:    100,
			}}, nil
		},
		nzbs: map[string][]byte{},
	}
	for ep := 1; ep <= 20; ep++ {
		idx.nzbs[fmt.Sprintf("rel-%d-%d-%d", 7000, 1, ep)] = []byte("<nzb/>")
	}
	for i := 0; i < 4; i++ {
		idx.nzbs[fmt.Sprintf("rel-%d-%d-%d", 8000+i, 0, 0)] = []byte("<nzb/>")
	}

	val := &fakeCapacityValidator{
		validate: func(_ context.Context, _ []byte) (Verdict, error) {
			time.Sleep(15 * time.Millisecond)
			if done.Add(1) == totalJobs {
				close(allDone)
			}
			return Verdict{Status: StatusComplete}, nil
		},
	}
	val.conns.Store(400)

	nzbStore, _ := newTestBlobNZBStore(t)
	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s2,
		Indexers:  StaticIndexers(idx),
		Validator: val,
		NZBStore:  nzbStore,
	}, QueueWorkerOptions{
		Now:          c2.now,
		PollInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	runCtx, cancel := context.WithCancel(ctx)
	runErr := make(chan error, 1)
	go func() {
		runErr <- worker.Run(runCtx)
	}()

	select {
	case <-allDone:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("timed out waiting for parallel movie+tv jobs")
	}
	cancel()
	<-runErr

	mu.Lock()
	defer mu.Unlock()
	if len(startOrder) != totalJobs {
		t.Fatalf("expected %d started jobs, got %d", totalJobs, len(startOrder))
	}
	// At least one movie (TMDBID >= 8000) must start within the first 4 jobs
	// rather than being starved behind all 20 TV episodes.
	movieInFirst4 := false
	for _, id := range startOrder[:4] {
		if id >= 8000 {
			movieInFirst4 = true
			break
		}
	}
	if !movieInFirst4 {
		t.Fatalf("movies starved behind TV episodes; first 8 started TMDB IDs: %v", startOrder[:8])
	}
}

type capturedLogRecord struct {
	Level   slog.Level
	Message string
	Attrs   map[string]string
}

type captureLogHandler struct {
	mu      *sync.Mutex
	records *[]capturedLogRecord
}

func (h *captureLogHandler) Enabled(_ context.Context, lvl slog.Level) bool {
	return lvl >= slog.LevelWarn
}

func (h *captureLogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]string)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.String()
		return true
	})
	h.mu.Lock()
	*h.records = append(*h.records, capturedLogRecord{
		Level:   r.Level,
		Message: r.Message,
		Attrs:   attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *captureLogHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureLogHandler) WithGroup(_ string) slog.Handler      { return h }

func TestQueueWorkerBudgetDeferralWarnLogAndActionableLastError(t *testing.T) {
	s, c := newTestStore(t)
	ctx := context.Background()

	var logMu sync.Mutex
	var logs []capturedLogRecord
	logger := slog.New(&captureLogHandler{mu: &logMu, records: &logs})

	// 1. aiolib daily cap exhaustion: dailyCap=1 -> BackgroundLimit(1, 0.20) = 0?
	// Use dailyCap=5 -> BackgroundLimit(5, 0.20) = 4; pre-spend 4 background calls.
	idxCap := &fakeIndexer{name: "nzbgeek", dailyCap: 5}
	for i := 0; i < 4; i++ {
		ok, err := s.TryReserveBackgroundCapped(ctx, "nzbgeek", 5, 0.20)
		if err != nil || !ok {
			t.Fatalf("pre-spend %d: %v %v", i, ok, err)
		}
	}
	nzbStore, _ := newTestBlobNZBStore(t)
	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idxCap),
		Validator: &stubValidator{},
		NZBStore:  nzbStore,
		Targets: TargetResolverFunc(func(_ context.Context, job QueueItem, _ *Monitor) (SearchTarget, error) {
			return SearchTarget{Request: core.SearchRequest{Type: core.TypeMovie, Title: "Test"}}, nil
		}),
	}, QueueWorkerOptions{
		Now:    c.now,
		Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}

	j1, _, _ := s.Enqueue(ctx, 901, 0, 0, ReasonInitial, 0)
	res1, worked, err := worker.RunOnce(ctx)
	if err != nil || !worked || res1.Outcome != OutcomeDeferred {
		t.Fatalf("RunOnce 1 = %+v, %v, %v; want worked OutcomeDeferred", res1, worked, err)
	}
	got1, _ := s.GetQueueItem(ctx, j1.ID)
	if !strings.Contains(got1.LastError, "nzbgeek") || !strings.Contains(got1.LastError, "aiolib daily cap") {
		t.Fatalf("j1 LastError = %q, want indexer name and aiolib daily cap", got1.LastError)
	}
	if len(logs) != 1 || logs[0].Level != slog.LevelWarn || logs[0].Attrs["indexer"] != "nzbgeek" || logs[0].Attrs["budget_source"] != "aiolib daily cap" {
		t.Fatalf("unexpected Warn logs after 1st deferral: %+v", logs)
	}

	// Second deferral 1 minute later on same indexer/source must be rate-limited.
	c.t = c.t.Add(1 * time.Minute)
	_, _, _ = s.Enqueue(ctx, 902, 0, 0, ReasonInitial, 0)
	res2, worked, err := worker.RunOnce(ctx)
	if err != nil || !worked || res2.Outcome != OutcomeDeferred {
		t.Fatalf("RunOnce 2 = %+v, %v, %v; want worked OutcomeDeferred", res2, worked, err)
	}
	if len(logs) != 1 {
		t.Fatalf("expected Warn log to be rate-limited (len=1), got %d: %+v", len(logs), logs)
	}

	// Advance past 5m rate-limit window -> Warn log fires again.
	c.t = c.t.Add(5 * time.Minute)
	_, _, _ = s.Enqueue(ctx, 903, 0, 0, ReasonInitial, 0)
	res3, worked, err := worker.RunOnce(ctx)
	if err != nil || !worked || res3.Outcome != OutcomeDeferred {
		t.Fatalf("RunOnce 3 = %+v, %v, %v; want worked OutcomeDeferred", res3, worked, err)
	}
	if len(logs) != 2 {
		t.Fatalf("expected 2nd Warn log after interval, got %d: %+v", len(logs), logs)
	}

	// 2. newznab speculative_share / discovery share exhaustion.
	idxSpec := &fakeIndexer{
		name:      "drunkenslug",
		dailyCap:  100,
		searchErr: fmt.Errorf("indexer %q background hit share: %w: %w", "drunkenslug", newznab.ErrSpeculativeShare, core.ErrBudgetExhausted),
	}
	workerSpec, err := NewQueueWorker(QueueWorkerDeps{
		Store:     s,
		Indexers:  StaticIndexers(idxSpec),
		Validator: &stubValidator{},
		NZBStore:  nzbStore,
		Targets: TargetResolverFunc(func(_ context.Context, job QueueItem, _ *Monitor) (SearchTarget, error) {
			return SearchTarget{Request: core.SearchRequest{Type: core.TypeMovie, Title: "Test"}}, nil
		}),
	}, QueueWorkerOptions{
		Now:    c.now,
		Logger: logger,
	})
	if err != nil {
		t.Fatal(err)
	}
	j4, _, _ := s.Enqueue(ctx, 904, 0, 0, ReasonInitial, 0)
	res4, worked, err := workerSpec.RunOnce(ctx)
	if err != nil || !worked || res4.Outcome != OutcomeDeferred {
		t.Fatalf("RunOnce 4 = %+v, %v, %v; want worked OutcomeDeferred", res4, worked, err)
	}
	got4, _ := s.GetQueueItem(ctx, j4.ID)
	if !strings.Contains(got4.LastError, "drunkenslug") || !strings.Contains(got4.LastError, "speculative_share") {
		t.Fatalf("j4 LastError = %q, want drunkenslug and speculative_share", got4.LastError)
	}
	if len(logs) != 3 || logs[2].Attrs["indexer"] != "drunkenslug" || !strings.Contains(logs[2].Attrs["budget_source"], "speculative_share") {
		t.Fatalf("unexpected Warn log for speculative_share: %+v", logs)
	}
}

func TestClaimNextPrioritizedScaleWithCatalog(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t)

	// Simulate a production-sized catalog_titles table (without a composite
	// episode lookup index) alongside thousands of queued validation jobs.
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE catalog_titles (
		key INTEGER PRIMARY KEY,
		type TEXT NOT NULL,
		show_key INTEGER NOT NULL DEFAULT 0,
		season INTEGER NOT NULL DEFAULT 0,
		episode INTEGER NOT NULL DEFAULT 0,
		year INTEGER NOT NULL DEFAULT 0,
		released_ts INTEGER NOT NULL DEFAULT 0
	)`); err != nil {
		t.Fatal(err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := s.unix()
	// 500 movies + 5,500 episodes in validation_queue, plus 20,000 catalog_titles.
	for i := 0; i < 20000; i++ {
		if i < 500 {
			key := int64(100000 + i)
			relTS := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Unix() + int64(i)*86400
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,year,released_ts) VALUES(?,'movie',2020,?)`, key, relTS); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO library_monitors(catalog_key,media_type,tmdb_id,monitor_mode,added_at,updated_at) VALUES(?,'movie',?,'all',?,?)`, key, key, now, now); err != nil {
				t.Fatal(err)
			}
			// Insert with sort_date=0 to also verify one-time movie backfill.
			if _, err := tx.ExecContext(ctx, `INSERT INTO validation_queue(catalog_key,season,episode,reason,state,not_before,created_at,updated_at,sort_date) VALUES(?,0,0,'initial','queued',0,?,?,0)`, key, now, now); err != nil {
				t.Fatal(err)
			}
		} else {
			showKey := int64(200000 + (i % 200))
			season := (i / 200) + 1
			ep := (i % 25) + 1
			if _, err := tx.ExecContext(ctx, `INSERT INTO catalog_titles(key,type,show_key,season,episode,year,released_ts) VALUES(?,'episode',?,?,?,2024,1700000000)`, int64(300000+i), showKey, season, ep); err != nil {
				t.Fatal(err)
			}
		}
	}
	for showIdx := 0; showIdx < 200; showIdx++ {
		showKey := int64(200000 + showIdx)
		if _, err := tx.ExecContext(ctx, `INSERT INTO library_monitors(catalog_key,media_type,tmdb_id,monitor_mode,added_at,updated_at) VALUES(?,'show',?,'all',?,?)`, showKey, showKey, now, now); err != nil {
			t.Fatal(err)
		}
		for ep := 1; ep <= 25; ep++ {
			airTS := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC).Unix() + int64(showIdx*25+ep)*3600
			if _, err := tx.ExecContext(ctx, `INSERT INTO validation_queue(catalog_key,season,episode,reason,state,not_before,created_at,updated_at,sort_date) VALUES(?,1,?,'initial','queued',0,?,?,?)`, showKey, ep, now, now, airTS); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// First claim triggers one-time backfill; measure 10 consecutive claims.
	start := time.Now()
	for i := 0; i < 10; i++ {
		got, err := s.ClaimNextPrioritized(ctx)
		if err != nil {
			t.Fatalf("claim %d: %v", i, err)
		}
		if i == 0 && got.CatalogKey != 100499 {
			t.Fatalf("first claimed movie = %d, want newest backfilled movie 100499", got.CatalogKey)
		}
		if err := s.Ack(ctx, got.ID); err != nil {
			t.Fatal(err)
		}
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("10 ClaimNextPrioritized calls took %v, expected < 2s", elapsed)
	}
	t.Logf("10 ClaimNextPrioritized calls with 5,500 queued rows + 20,000 catalog_titles took %v", elapsed)
}
