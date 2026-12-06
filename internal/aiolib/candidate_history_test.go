package aiolib

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestCandidateHistoryStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	if _, _, err := s.GetCandidateHistory(ctx, 1, 2, 3, "hd"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty store: got %v, want ErrNotFound", err)
	}

	in := []core.Release{
		{
			ID: "a", GUID: "ga", Indexer: "geek", Name: "Show.S02E03.1080p", Size: 123, NZBURL: "https://x/a", NZBRef: "ref-a", Score: 9,
			Fallbacks: []core.Release{{ID: "a2", GUID: "ga2", Indexer: "ninja", Name: "Show.S02E03.1080p", NZBRef: "ref-a2"}},
		},
		{ID: "b", GUID: "gb", Indexer: "geek", Name: "Show.S02E03.720p", Size: 45},
	}
	if err := s.PutCandidateHistory(ctx, 1, 2, 3, "hd", in); err != nil {
		t.Fatal(err)
	}
	got, searchedAt, err := s.GetCandidateHistory(ctx, 1, 2, 3, "hd")
	if err != nil {
		t.Fatal(err)
	}
	if searchedAt != c.t.Unix() {
		t.Fatalf("searched_at = %d, want %d", searchedAt, c.t.Unix())
	}
	if len(got) != 2 || got[0].ID != "a" || got[1].ID != "b" {
		t.Fatalf("order not preserved: %+v", got)
	}
	if got[0].NZBRef != "ref-a" || got[0].NZBURL != "https://x/a" || got[0].Size != 123 || got[0].GUID != "ga" {
		t.Fatalf("release fields lost: %+v", got[0])
	}
	if len(got[0].Fallbacks) != 1 || got[0].Fallbacks[0].ID != "a2" || got[0].Fallbacks[0].NZBRef != "ref-a2" {
		t.Fatalf("fallbacks lost: %+v", got[0].Fallbacks)
	}

	// A different slot is independent.
	if _, _, err := s.GetCandidateHistory(ctx, 1, 2, 3, "uhd"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other profile: got %v, want ErrNotFound", err)
	}

	// Upsert replaces the list and the timestamp.
	c.advance(time.Hour)
	if err := s.PutCandidateHistory(ctx, 1, 2, 3, "hd", in[1:]); err != nil {
		t.Fatal(err)
	}
	got, searchedAt, err = s.GetCandidateHistory(ctx, 1, 2, 3, "hd")
	if err != nil || len(got) != 1 || got[0].ID != "b" || searchedAt != c.t.Unix() {
		t.Fatalf("upsert: %+v at %d err=%v", got, searchedAt, err)
	}

	if err := s.DeleteCandidateHistory(ctx, 1, 2, 3, "hd"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.GetCandidateHistory(ctx, 1, 2, 3, "hd"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after delete: got %v, want ErrNotFound", err)
	}
	if err := s.DeleteCandidateHistory(ctx, 1, 2, 3, "hd"); err != nil {
		t.Fatalf("deleting an absent row: %v", err)
	}
}

func TestCandidateHistoryStoreCapAndPrune(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	many := make([]core.Release, MaxStoredCandidates+5)
	for i := range many {
		many[i] = core.Release{ID: fmt.Sprintf("r%02d", i), Indexer: "geek", Name: "x"}
	}
	if err := s.PutCandidateHistory(ctx, 7, 0, 0, "hd", many); err != nil {
		t.Fatal(err)
	}
	got, _, err := s.GetCandidateHistory(ctx, 7, 0, 0, "hd")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != MaxStoredCandidates || got[0].ID != "r00" || got[len(got)-1].ID != fmt.Sprintf("r%02d", MaxStoredCandidates-1) {
		t.Fatalf("cap: got %d candidates, first %q last %q", len(got), got[0].ID, got[len(got)-1].ID)
	}

	// Prune keeps fresh rows and removes old ones.
	old := c.t.Unix()
	c.advance(40 * 24 * time.Hour)
	if err := s.PutCandidateHistory(ctx, 8, 0, 0, "hd", many[:1]); err != nil {
		t.Fatal(err)
	}
	n, err := s.PruneCandidateHistory(ctx, old+1)
	if err != nil || n != 1 {
		t.Fatalf("prune removed %d rows, err=%v; want 1", n, err)
	}
	if _, _, err := s.GetCandidateHistory(ctx, 7, 0, 0, "hd"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old row should be pruned, got %v", err)
	}
	if _, _, err := s.GetCandidateHistory(ctx, 8, 0, 0, "hd"); err != nil {
		t.Fatalf("fresh row should survive: %v", err)
	}

	// Removing a monitor removes its history.
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 8, MediaType: MediaMovie, TMDBID: 8, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteMonitor(ctx, 8); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.GetCandidateHistory(ctx, 8, 0, 0, "hd"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("history should go with its monitor, got %v", err)
	}
}

// historyFixture runs QueueWorker jobs for one movie slot against a single fake
// indexer whose NZB bytes decide validation: "bad" fails, anything else passes.
type historyFixture struct {
	t      *testing.T
	s      *Store
	c      *clock
	idx    *fakeIndexer
	bl     *fakeBlocklist
	worker *QueueWorker
}

func newHistoryFixture(t *testing.T, results []core.Release, nzbs map[string][]byte) *historyFixture {
	t.Helper()
	ctx := context.Background()
	s, c := newTestStore(t)
	nzbStore, _ := newTestBlobNZBStore(t)
	f := &historyFixture{
		t:  t,
		s:  s,
		c:  c,
		bl: newFakeBlocklist(),
		idx: &fakeIndexer{
			name:     "geek",
			dailyCap: 1000,
			results:  results,
			nzbs:     nzbs,
		},
	}
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 30, MediaType: MediaMovie, TMDBID: 30, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	worker, err := NewQueueWorker(QueueWorkerDeps{
		Store:    s,
		Indexers: StaticIndexers(f.idx),
		Validator: stubValidator{fn: func(_ context.Context, nzb []byte) (Verdict, error) {
			if bytes.Equal(nzb, []byte("bad")) {
				return Verdict{Status: StatusUnrepairable, Reason: "missing articles"}, nil
			}
			return Verdict{Status: StatusComplete}, nil
		}},
		NZBStore:  nzbStore,
		Blocklist: f.bl,
	}, QueueWorkerOptions{Now: c.now})
	if err != nil {
		t.Fatal(err)
	}
	f.worker = worker
	return f
}

func (f *historyFixture) run(reason string) JobResult {
	f.t.Helper()
	ctx := context.Background()
	if _, _, err := f.s.Enqueue(ctx, 30, 0, 0, reason, 0); err != nil {
		f.t.Fatal(err)
	}
	res, worked, err := f.worker.RunOnce(ctx)
	if err != nil || !worked {
		f.t.Fatalf("RunOnce(%s): worked=%v err=%v", reason, worked, err)
	}
	return res
}

func (f *historyFixture) searches() int {
	n, _ := f.idx.counts()
	return n
}

func threeReleases() ([]core.Release, map[string][]byte) {
	return []core.Release{
		{ID: "r1", Indexer: "geek", Name: "Movie.2160p", Score: 90},
		{ID: "r2", Indexer: "geek", Name: "Movie.1080p", Score: 80},
		{ID: "r3", Indexer: "geek", Name: "Movie.720p", Score: 70},
	}, map[string][]byte{
		"r1": []byte("ok1"),
		"r2": []byte("ok2"),
		"r3": []byte("ok3"),
	}
}

func TestQueueWorkerDecayReplaceUsesStoredRunnerUp(t *testing.T) {
	ctx := context.Background()
	results, nzbs := threeReleases()
	f := newHistoryFixture(t, results, nzbs)

	res := f.run(ReasonInitial)
	if res.Outcome != OutcomeValidated || res.Release.ReleaseID != "r1" {
		t.Fatalf("initial: %+v", res)
	}
	if f.searches() != 1 {
		t.Fatalf("initial searches = %d, want 1", f.searches())
	}
	stored, _, err := f.s.GetCandidateHistory(ctx, 30, 0, 0, "hd")
	if err != nil || len(stored) != 3 || stored[1].ID != "r2" {
		t.Fatalf("history after initial search: %+v err=%v", stored, err)
	}

	// The winner decays and is blocklisted, long after any search cache.
	if err := f.bl.MarkBad(ctx, "r1", "decayed"); err != nil {
		t.Fatal(err)
	}
	f.c.advance(3 * 24 * time.Hour)
	res = f.run(ReasonDecayReplace)
	if res.Outcome != OutcomeValidated || res.Release == nil || res.Release.ReleaseID != "r2" {
		t.Fatalf("decay_replace should validate r2 from history, got %+v", res)
	}
	if res.CandidatesSkippedBlocked != 1 {
		t.Fatalf("skipped blocked = %d, want 1", res.CandidatesSkippedBlocked)
	}
	if got := f.searches(); got != 1 {
		t.Fatalf("decay_replace searched indexers: %d searches, want 1", got)
	}
	row, err := f.s.GetValidatedRelease(ctx, 30, 0, 0, "hd")
	if err != nil || row.ReleaseID != "r2" || row.Status != ReleaseReady {
		t.Fatalf("validated row = %+v err=%v", row, err)
	}
}

func TestQueueWorkerExhaustedHistoryFallsBackToSearch(t *testing.T) {
	ctx := context.Background()
	results, nzbs := threeReleases()
	f := newHistoryFixture(t, results[:2], nzbs)

	if res := f.run(ReasonInitial); res.Outcome != OutcomeValidated || res.Release.ReleaseID != "r1" {
		t.Fatalf("initial: %+v", res)
	}

	// r1 is blocklisted and r2's NZB has been taken down, so the history is
	// spent; a fresh upload (r3) only a search can find.
	if err := f.bl.MarkBad(ctx, "r1", "decayed"); err != nil {
		t.Fatal(err)
	}
	f.idx.mu.Lock()
	delete(f.idx.nzbs, "r2")
	f.idx.results = []core.Release{results[2]}
	f.idx.mu.Unlock()

	res := f.run(ReasonDecayReplace)
	if res.Outcome != OutcomeValidated || res.Release == nil || res.Release.ReleaseID != "r3" {
		t.Fatalf("expected r3 from a fresh search, got %+v", res)
	}
	if got := f.searches(); got != 2 {
		t.Fatalf("searches = %d, want 2 (initial + fallback)", got)
	}
	if _, ok := f.bl.reason("r2"); !ok {
		t.Fatal("unavailable runner-up r2 should have been blocklisted")
	}
	stored, _, err := f.s.GetCandidateHistory(ctx, 30, 0, 0, "hd")
	if err != nil || len(stored) != 1 || stored[0].ID != "r3" {
		t.Fatalf("history should hold the fresh search, got %+v err=%v", stored, err)
	}
}

func TestQueueWorkerAllBlocklistedHistoryFallsBackToSearch(t *testing.T) {
	ctx := context.Background()
	results, nzbs := threeReleases()
	f := newHistoryFixture(t, results[:2], nzbs)

	if res := f.run(ReasonInitial); res.Outcome != OutcomeValidated {
		t.Fatalf("initial: %+v", res)
	}
	for _, id := range []string{"r1", "r2"} {
		if err := f.bl.MarkBad(ctx, id, "decayed"); err != nil {
			t.Fatal(err)
		}
	}
	f.idx.mu.Lock()
	f.idx.results = []core.Release{results[2]}
	f.idx.mu.Unlock()

	res := f.run(ReasonDecayReplace)
	if res.Outcome != OutcomeValidated || res.Release.ReleaseID != "r3" {
		t.Fatalf("expected r3 after fallback search, got %+v", res)
	}
	if got := f.searches(); got != 2 {
		t.Fatalf("searches = %d, want 2", got)
	}
}

func TestQueueWorkerManualJobIgnoresHistory(t *testing.T) {
	results, nzbs := threeReleases()
	f := newHistoryFixture(t, results, nzbs)

	if res := f.run(ReasonInitial); res.Outcome != OutcomeValidated {
		t.Fatalf("initial: %+v", res)
	}
	if res := f.run(ReasonManual); res.Outcome != OutcomeValidated {
		t.Fatalf("manual: %+v", res)
	}
	if got := f.searches(); got != 2 {
		t.Fatalf("manual job must search fresh: %d searches, want 2", got)
	}
}

func TestQueueWorkerExpiredHistoryIsNotUsed(t *testing.T) {
	ctx := context.Background()
	results, nzbs := threeReleases()
	f := newHistoryFixture(t, results, nzbs)

	if res := f.run(ReasonInitial); res.Outcome != OutcomeValidated {
		t.Fatalf("initial: %+v", res)
	}
	if err := f.bl.MarkBad(ctx, "r1", "decayed"); err != nil {
		t.Fatal(err)
	}
	f.c.advance(DefaultCandidateHistoryTTL + time.Hour)
	res := f.run(ReasonDecayReplace)
	if res.Outcome != OutcomeValidated || res.Release.ReleaseID != "r2" {
		t.Fatalf("decay_replace: %+v", res)
	}
	if got := f.searches(); got != 2 {
		t.Fatalf("expired history must trigger a search: %d searches, want 2", got)
	}
}

func TestQueueWorkerTransientHistoryFetchDoesNotSearch(t *testing.T) {
	ctx := context.Background()
	results, nzbs := threeReleases()
	f := newHistoryFixture(t, results[:2], nzbs)

	if res := f.run(ReasonInitial); res.Outcome != OutcomeValidated {
		t.Fatalf("initial: %+v", res)
	}
	if err := f.bl.MarkBad(ctx, "r1", "decayed"); err != nil {
		t.Fatal(err)
	}
	f.idx.mu.Lock()
	f.idx.fetchErrs = map[string]error{"r2": errors.New("connection reset")}
	f.idx.mu.Unlock()

	res := f.run(ReasonDecayReplace)
	if res.Outcome != OutcomeRetried {
		t.Fatalf("transient fetch error should retry the job, got %+v", res)
	}
	if got := f.searches(); got != 1 {
		t.Fatalf("a transient error must not spend a search: %d searches, want 1", got)
	}
	if _, ok := f.bl.reason("r2"); ok {
		t.Fatal("transient failure must not blocklist r2")
	}
}
