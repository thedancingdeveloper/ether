package aiolib

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time          { return c.t }
func (c *clock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newTestStore(t *testing.T) (*Store, *clock) {
	t.Helper()
	c := &clock{t: time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)}
	s, err := NewStore(store.OpenTest(t), c.now)
	if err != nil {
		t.Fatal(err)
	}
	return s, c
}

func TestMonitorCRUD(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	got, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 10, MediaType: MediaShow, TMDBID: 100, TVDBID: 7, QualityProfile: "hd"})
	if err != nil {
		t.Fatal(err)
	}
	if got.MonitorMode != ModeLatestSeason || got.TVDBID != 7 || got.AddedAt != c.t.Unix() {
		t.Fatalf("unexpected monitor %+v", got)
	}
	mov, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 11, MediaType: MediaMovie, TMDBID: 200, QualityProfile: "4k"})
	if err != nil || mov.MonitorMode != ModeAll {
		t.Fatalf("movie default mode: %+v %v", mov, err)
	}

	c.advance(time.Hour)
	got, err = s.UpsertMonitor(ctx, Monitor{CatalogKey: 10, MediaType: MediaShow, TMDBID: 100, MonitorMode: ModePilot, MonitorSpecials: true, QualityProfile: "hd"})
	if err != nil {
		t.Fatal(err)
	}
	if got.MonitorMode != ModePilot || !got.MonitorSpecials || got.AddedAt != c.t.Add(-time.Hour).Unix() || got.UpdatedAt != c.t.Unix() {
		t.Fatalf("update did not preserve added_at / apply fields: %+v", got)
	}

	shows, err := s.ListMonitors(ctx, MonitorFilter{MediaType: MediaShow})
	if err != nil || len(shows) != 1 || shows[0].CatalogKey != 10 {
		t.Fatalf("list shows: %+v %v", shows, err)
	}
	all, _ := s.ListMonitors(ctx, MonitorFilter{})
	if len(all) != 2 {
		t.Fatalf("list all: %d", len(all))
	}
	byProfile, _ := s.ListMonitors(ctx, MonitorFilter{QualityProfile: "4k"})
	if len(byProfile) != 1 || byProfile[0].CatalogKey != 11 {
		t.Fatalf("list by profile: %+v", byProfile)
	}

	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 12, MediaType: "book"}); err == nil {
		t.Fatal("invalid media type accepted")
	}
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 12, MediaType: MediaShow, MonitorMode: "bogus"}); err == nil {
		t.Fatal("invalid mode accepted")
	}

	// Delete cascades to dependents.
	if err := s.SetEpisodeMonitors(ctx, []EpisodeMonitor{{CatalogKey: 10, Season: 1, Episode: 1, Monitored: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertValidatedRelease(ctx, sampleRelease(10, 1, 1, "hd")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Enqueue(ctx, 10, 1, 1, ReasonInitial, 0); err != nil {
		t.Fatal(err)
	}
	ok, err := s.DeleteMonitor(ctx, 10)
	if err != nil || !ok {
		t.Fatalf("delete: %v %v", ok, err)
	}
	if _, err := s.GetMonitor(ctx, 10); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
	if eps, _ := s.ListEpisodeMonitors(ctx, 10, false); len(eps) != 0 {
		t.Fatal("episode monitors survived delete")
	}
	if rel, _ := s.ListValidatedReleases(ctx, 10); len(rel) != 0 {
		t.Fatal("releases survived delete")
	}
	if q, _ := s.ListQueue(ctx, ""); len(q) != 0 {
		t.Fatal("queue items survived delete")
	}
	if ok, _ := s.DeleteMonitor(ctx, 10); ok {
		t.Fatal("second delete reported existing")
	}
}

// fixture: season 0 special, S1 (aired long ago), S2 (aired recently, one
// already has a file), S3 (partly unaired).
func fixtureEpisodes(now int64) []EpisodeInfo {
	day := int64(24 * 3600)
	return []EpisodeInfo{
		{Season: 3, Episode: 2, AirDate: now + 30*day},
		{Season: 1, Episode: 1, AirDate: now - 800*day, HasFile: true},
		{Season: 1, Episode: 2, AirDate: now - 790*day},
		{Season: 0, Episode: 1, AirDate: now - 500*day, HasFile: true},
		{Season: 2, Episode: 1, AirDate: now - 400*day, HasFile: true},
		{Season: 2, Episode: 2, AirDate: now - 10*day},
		{Season: 3, Episode: 1, AirDate: now - 2*day},
		{Season: 3, Episode: 3}, // undated
	}
}

func monitoredSet(eps []EpisodeMonitor) map[[2]int]bool {
	out := map[[2]int]bool{}
	for _, e := range eps {
		if e.Monitored {
			out[[2]int{e.Season, e.Episode}] = true
		}
	}
	return out
}

func TestExpandMonitorModes(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC).Unix()
	eps := fixtureEpisodes(now)
	type key = [2]int
	cases := []struct {
		mode      string
		specials  bool
		want      []key
		wantCount int
	}{
		{ModeAll, false, []key{{1, 1}, {1, 2}, {2, 1}, {2, 2}, {3, 1}, {3, 2}, {3, 3}}, 0},
		{ModeAll, true, []key{{0, 1}, {1, 1}, {1, 2}, {2, 1}, {2, 2}, {3, 1}, {3, 2}, {3, 3}}, 0},
		{ModeNone, true, nil, 0},
		{ModeLatestSeason, false, []key{{3, 1}, {3, 2}, {3, 3}}, 0},
		{ModeLatestSeason, true, []key{{0, 1}, {3, 1}, {3, 2}, {3, 3}}, 0},
		{ModeFirstSeason, false, []key{{1, 1}, {1, 2}}, 0},
		{ModePilot, false, []key{{1, 1}}, 0},
		{ModePilot, true, []key{{0, 1}, {1, 1}}, 0},
		{ModeFuture, false, []key{{3, 2}, {3, 3}}, 0},
		{ModeMissing, false, []key{{1, 2}, {2, 2}, {3, 1}}, 0},
		{ModeMissing, true, []key{{1, 2}, {2, 2}, {3, 1}}, 0}, // special already has a file
		{ModeExisting, false, []key{{1, 1}, {2, 1}}, 0},
		{ModeExisting, true, []key{{0, 1}, {1, 1}, {2, 1}}, 0},
		{ModeRecent, false, []key{{2, 2}, {3, 1}, {3, 2}, {3, 3}}, 0},
	}
	for _, tc := range cases {
		got, err := ExpandMonitorMode(1, tc.mode, tc.specials, eps, now)
		if err != nil {
			t.Fatalf("%s: %v", tc.mode, err)
		}
		if len(got) != len(eps) {
			t.Fatalf("%s: expected one row per episode, got %d", tc.mode, len(got))
		}
		for i := 1; i < len(got); i++ {
			a, b := got[i-1], got[i]
			if a.Season > b.Season || (a.Season == b.Season && a.Episode >= b.Episode) {
				t.Fatalf("%s: output not sorted", tc.mode)
			}
		}
		set := monitoredSet(got)
		if len(set) != len(tc.want) {
			t.Errorf("%s specials=%v: got %v want %v", tc.mode, tc.specials, set, tc.want)
			continue
		}
		for _, k := range tc.want {
			if !set[k] {
				t.Errorf("%s specials=%v: missing %v in %v", tc.mode, tc.specials, k, set)
			}
		}
	}
	if _, err := ExpandMonitorMode(1, "bogus", false, eps, now); err == nil {
		t.Fatal("unknown mode accepted")
	}
	if got, err := ExpandMonitorMode(1, ModeAll, false, nil, now); err != nil || len(got) != 0 {
		t.Fatalf("empty input: %v %v", got, err)
	}
}

func TestApplyMonitorModeReplacesEpisodes(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)
	if _, err := s.ApplyMonitorMode(ctx, 5, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing monitor: %v", err)
	}
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 5, MediaType: MediaShow, TMDBID: 1}); err != nil {
		t.Fatal(err)
	}
	eps := fixtureEpisodes(c.t.Unix())
	if _, err := s.ApplyMonitorMode(ctx, 5, eps); err != nil {
		t.Fatal(err)
	}
	stored, err := s.ListEpisodeMonitors(ctx, 5, true)
	if err != nil || len(stored) != 3 || stored[0].Season != 3 {
		t.Fatalf("latest_season stored: %+v %v", stored, err)
	}
	// Re-apply with a different mode: old rows are replaced, not merged.
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 5, MediaType: MediaShow, TMDBID: 1, MonitorMode: ModeFirstSeason}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyMonitorMode(ctx, 5, eps); err != nil {
		t.Fatal(err)
	}
	if on, _ := s.ListEpisodeMonitors(ctx, 5, true); len(on) != 2 || on[0].Season != 1 {
		t.Fatalf("first_season stored: %+v", on)
	}
	if all, _ := s.ListEpisodeMonitors(ctx, 5, false); len(all) != len(eps) {
		t.Fatalf("expected %d rows, got %d", len(eps), len(all))
	}
	// Single episode toggle.
	if err := s.SetEpisodeMonitors(ctx, []EpisodeMonitor{{CatalogKey: 5, Season: 3, Episode: 1, Monitored: true, AirDate: 42}}); err != nil {
		t.Fatal(err)
	}
	on, _ := s.ListEpisodeMonitors(ctx, 5, true)
	if len(on) != 3 {
		t.Fatalf("toggle: %+v", on)
	}
}

func sampleRelease(key int64, season, episode int, profile string) ValidatedRelease {
	return ValidatedRelease{
		CatalogKey: key, Season: season, Episode: episode, ReleaseID: "rel-a", ReleaseTitle: "Show.S01E01.1080p",
		Indexer: "idx1", QualityProfile: profile, SizeBytes: 1 << 30, NZBBlobKey: "nzb/a", PAR2Repairable: true,
		ProbeJSON: `{"duration":1}`, HeadBlobKey: "h/a", TailBlobKey: "t/a", NextCheckAt: 1000,
	}
}

func TestValidatedReleaseUpsertLookup(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	if _, err := s.GetValidatedRelease(ctx, 1, 1, 1, "hd"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty lookup: %v", err)
	}
	first, err := s.UpsertValidatedRelease(ctx, sampleRelease(1, 1, 1, "hd"))
	if err != nil {
		t.Fatal(err)
	}
	if first.ID == 0 || first.Status != ReleaseReady || first.CheckedAt != c.t.Unix() || !first.PAR2Repairable || first.ProbeJSON == "" {
		t.Fatalf("unexpected row %+v", first)
	}

	// Same slot: replaced in place, same id.
	repl := sampleRelease(1, 1, 1, "hd")
	repl.ReleaseID, repl.NZBBlobKey, repl.Indexer, repl.CheckStage = "rel-b", "nzb/b", "idx2", 1
	second, err := s.UpsertValidatedRelease(ctx, repl)
	if err != nil {
		t.Fatal(err)
	}
	if second.ID != first.ID || second.ReleaseID != "rel-b" || second.NZBBlobKey != "nzb/b" || second.Indexer != "idx2" || second.CheckStage != 1 {
		t.Fatalf("slot not replaced: %+v", second)
	}

	// Other profile / episode: distinct slots.
	if _, err := s.UpsertValidatedRelease(ctx, sampleRelease(1, 1, 1, "4k")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertValidatedRelease(ctx, sampleRelease(1, 1, 2, "hd")); err != nil {
		t.Fatal(err)
	}
	list, err := s.ListValidatedReleases(ctx, 1)
	if err != nil || len(list) != 3 {
		t.Fatalf("list: %d %v", len(list), err)
	}

	if _, err := s.UpsertValidatedRelease(ctx, ValidatedRelease{CatalogKey: 1}); err == nil {
		t.Fatal("missing release id/blob accepted")
	}
	bad := sampleRelease(1, 9, 9, "hd")
	bad.Status = "weird"
	if _, err := s.UpsertValidatedRelease(ctx, bad); err == nil {
		t.Fatal("invalid status accepted")
	}

	// Fast-path lookup honours status.
	if _, err := s.ReadyRelease(ctx, 1, 1, 1, "hd"); err != nil {
		t.Fatalf("ready lookup: %v", err)
	}
	if err := s.SetReleaseStatus(ctx, first.ID, ReleaseDecayed); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadyRelease(ctx, 1, 1, 1, "hd"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("decayed release served: %v", err)
	}
	if got, _ := s.GetValidatedRelease(ctx, 1, 1, 1, "hd"); got.Status != ReleaseDecayed {
		t.Fatalf("status %q", got.Status)
	}
	if err := s.SetReleaseStatus(ctx, 9999, ReleaseReady); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing id: %v", err)
	}
	if err := s.SetReleaseStatus(ctx, first.ID, "weird"); err == nil {
		t.Fatal("invalid status accepted")
	}

	// Due re-checks: only ready rows whose next_check_at has passed.
	due, err := s.ListDueReleases(ctx, 10)
	if err != nil || len(due) != 2 { // decayed one excluded
		t.Fatalf("due: %d %v", len(due), err)
	}
	if err := s.RecordRecheck(ctx, due[0].ID, ReleaseReady, 2, c.t.Unix()+86400); err != nil {
		t.Fatal(err)
	}
	if due, _ = s.ListDueReleases(ctx, 10); len(due) != 1 {
		t.Fatalf("due after recheck: %d", len(due))
	}
	got, _ := s.GetValidatedRelease(ctx, due[0].CatalogKey, 1, 2, "hd")
	_ = got
	if err := s.DeleteValidatedRelease(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteValidatedRelease(ctx, first.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double delete: %v", err)
	}
}

func TestQueueTransitions(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	if _, err := s.ClaimNext(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("empty claim: %v", err)
	}
	if _, _, err := s.Enqueue(ctx, 1, 0, 0, "nope", 0); err == nil {
		t.Fatal("invalid reason accepted")
	}

	a, created, err := s.Enqueue(ctx, 1, 1, 1, ReasonInitial, 0)
	if err != nil || !created || a.State != QueueQueued || a.Attempts != 0 {
		t.Fatalf("enqueue: %+v %v %v", a, created, err)
	}
	// Duplicate active target returns the existing job.
	dup, created, err := s.Enqueue(ctx, 1, 1, 1, ReasonManual, 0)
	if err != nil || created || dup.ID != a.ID {
		t.Fatalf("dedupe: %+v %v %v", dup, created, err)
	}
	later, _, _ := s.Enqueue(ctx, 2, 0, 0, ReasonAired, c.t.Unix()+600)
	if _, _, err := s.Enqueue(ctx, 3, 0, 0, ReasonRecheck, 0); err != nil {
		t.Fatal(err)
	}

	// Claim takes the oldest runnable job, skipping the delayed one.
	got, err := s.ClaimNext(ctx)
	if err != nil || got.ID != a.ID || got.State != QueueRunning || got.Attempts != 1 {
		t.Fatalf("claim: %+v %v", got, err)
	}
	next, err := s.ClaimNext(ctx)
	if err != nil || next.CatalogKey != 3 {
		t.Fatalf("second claim: %+v %v", next, err)
	}
	if _, err := s.ClaimNext(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delayed job claimed early: %v", err)
	}

	// Ack: running -> done; only valid from running.
	if err := s.Ack(ctx, got.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Ack(ctx, got.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double ack: %v", err)
	}
	if it, _ := s.GetQueueItem(ctx, got.ID); it.State != QueueDone {
		t.Fatalf("state %q", it.State)
	}
	// A finished target can be queued again.
	if _, created, _ := s.Enqueue(ctx, 1, 1, 1, ReasonRecheck, 0); !created {
		t.Fatal("done target not re-enqueueable")
	}

	// Fail: requeue with backoff until attempts hit the cap.
	retryAt := c.t.Unix() + 60
	if err := s.Fail(ctx, next.ID, "boom", retryAt, 2); err != nil {
		t.Fatal(err)
	}
	it, _ := s.GetQueueItem(ctx, next.ID)
	if it.State != QueueQueued || it.LastError != "boom" || it.NotBefore != retryAt || it.Attempts != 1 {
		t.Fatalf("after first fail: %+v", it)
	}
	if err := s.Fail(ctx, next.ID, "again", retryAt, 2); !errors.Is(err, ErrNotFound) {
		t.Fatalf("fail on non-running: %v", err)
	}
	c.advance(2 * time.Minute)
	// Oldest runnable is the re-enqueued item 1 (created later id) or the
	// retried one; drain until we reclaim the retried job.
	var re QueueItem
	for i := 0; i < 5; i++ {
		x, err := s.ClaimNext(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if x.ID == next.ID {
			re = x
			break
		}
	}
	if re.Attempts != 2 {
		t.Fatalf("retry attempts: %+v", re)
	}
	if err := s.Fail(ctx, re.ID, "final", 0, 2); err != nil {
		t.Fatal(err)
	}
	if it, _ = s.GetQueueItem(ctx, re.ID); it.State != QueueFailed || it.LastError != "final" {
		t.Fatalf("terminal failure: %+v", it)
	}
	if failed, _ := s.ListQueue(ctx, QueueFailed); len(failed) != 1 {
		t.Fatalf("failed list: %d", len(failed))
	}

	// Delayed job becomes claimable once its time arrives.
	c.advance(time.Hour)
	for {
		x, err := s.ClaimNext(ctx)
		if errors.Is(err, ErrNotFound) {
			t.Fatal("delayed job never claimable")
		}
		if err != nil {
			t.Fatal(err)
		}
		if x.ID == later.ID {
			break
		}
	}

	// Stale running jobs go back to the queue; old done jobs are pruned.
	c.advance(time.Hour)
	n, err := s.RequeueStale(ctx, c.t.Unix()-1800)
	if err != nil || n == 0 {
		t.Fatalf("requeue stale: %d %v", n, err)
	}
	if running, _ := s.ListQueue(ctx, QueueRunning); len(running) != 0 {
		t.Fatalf("running left: %d", len(running))
	}
	pruned, err := s.PruneQueue(ctx, c.t.Unix())
	if err != nil || pruned != 1 {
		t.Fatalf("prune: %d %v", pruned, err)
	}
}

func TestBudgetAccounting(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)

	if got := BackgroundLimit(100, 0.2); got != 80 {
		t.Fatalf("limit 100/0.2 = %d", got)
	}
	if got := BackgroundLimit(10, 0.25); got != 7 { // reserve rounds up
		t.Fatalf("limit 10/0.25 = %d", got)
	}
	if BackgroundLimit(0, 0.2) != 0 || BackgroundLimit(5, 2) != 0 || BackgroundLimit(5, -1) != 5 {
		t.Fatal("limit clamping")
	}

	limit := BackgroundLimit(10, 0.2) // 8
	for i := 0; i < limit; i++ {
		ok, err := s.TryReserveBackground(ctx, "idx1", limit)
		if err != nil || !ok {
			t.Fatalf("reserve %d: %v %v", i, ok, err)
		}
	}
	if ok, err := s.TryReserveBackground(ctx, "idx1", limit); err != nil || ok {
		t.Fatalf("over-budget reserve granted: %v %v", ok, err)
	}
	if ok, _ := s.TryReserveBackground(ctx, "idx1", 0); ok {
		t.Fatal("zero limit granted")
	}
	// Interactive calls are never refused and use the reserved share.
	for i := 0; i < 3; i++ {
		if err := s.RecordInteractive(ctx, "idx1"); err != nil {
			t.Fatal(err)
		}
	}
	u, err := s.BudgetFor(ctx, "idx1")
	if err != nil || u.BackgroundCalls != 8 || u.InteractiveCalls != 3 || u.DayUTC != "2026-06-15" {
		t.Fatalf("usage: %+v %v", u, err)
	}
	// Indexers are independent; interactive-first rows work too.
	if err := s.RecordInteractive(ctx, "idx2"); err != nil {
		t.Fatal(err)
	}
	if ok, _ := s.TryReserveBackground(ctx, "idx2", limit); !ok {
		t.Fatal("idx2 background refused")
	}
	if u, _ := s.BudgetFor(ctx, "idx2"); u.BackgroundCalls != 1 || u.InteractiveCalls != 1 {
		t.Fatalf("idx2 usage: %+v", u)
	}
	if u, _ := s.BudgetFor(ctx, "unused"); u.BackgroundCalls != 0 || u.InteractiveCalls != 0 {
		t.Fatalf("unused usage: %+v", u)
	}
	if _, err := s.TryReserveBackground(ctx, "", 5); err == nil {
		t.Fatal("empty indexer accepted")
	}
	if all, _ := s.ListBudgets(ctx); len(all) != 2 || all[0].Indexer != "idx1" {
		t.Fatalf("list: %+v", all)
	}

	// A new UTC day starts a fresh budget.
	c.t = time.Date(2026, 6, 16, 0, 0, 1, 0, time.UTC)
	if ok, _ := s.TryReserveBackground(ctx, "idx1", limit); !ok {
		t.Fatal("budget did not reset on new day")
	}
	if u, _ := s.BudgetFor(ctx, "idx1"); u.BackgroundCalls != 1 || u.InteractiveCalls != 0 {
		t.Fatalf("new day usage: %+v", u)
	}
	n, err := s.PruneBudgets(ctx, "2026-06-16")
	if err != nil || n != 2 {
		t.Fatalf("prune budgets: %d %v", n, err)
	}
}

func TestNewStoreRequiresDB(t *testing.T) {
	if _, err := NewStore(nil, nil); err == nil {
		t.Fatal("nil db accepted")
	}
}

func TestMigrationTranslatesToPostgres(t *testing.T) {
	out := store.TranslateDDL(schemaV1)
	if strings.Contains(out, "AUTOINCREMENT") {
		t.Fatalf("AUTOINCREMENT left in translated DDL:\n%s", out)
	}
	if n := strings.Count(out, "GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY"); n != 2 {
		t.Fatalf("expected 2 identity columns, got %d:\n%s", n, out)
	}
	for _, table := range []string{"library_monitors", "library_episode_monitors", "validated_releases", "validation_queue", "indexer_budget_usage"} {
		if !strings.Contains(out, "CREATE TABLE "+table+" ") {
			t.Fatalf("table %s missing from translated DDL", table)
		}
	}
	if outV2 := store.TranslateDDL(schemaV2); !strings.Contains(outV2, "sort_date") {
		t.Fatalf("sort_date missing from translated V2 DDL:\n%s", outV2)
	}
	if outV3 := store.TranslateDDL(schemaV3); !strings.Contains(outV3, "validation_queue_claim_prioritized") {
		t.Fatalf("validation_queue_claim_prioritized missing from translated V3 DDL:\n%s", outV3)
	}
	if v := store.KnownMigrations()["aio_library"]; v != 6 {
		t.Fatalf("aio_library registered at version %d, want 5", v)
	}
	outV5 := store.TranslateDDL(schemaV5)
	for _, col := range []string{"ADD COLUMN arr_ownership", "ADD COLUMN arr_has_file", "ADD COLUMN has_file"} {
		if !strings.Contains(outV5, col) {
			t.Fatalf("schemaV5 %q missing from translated DDL:\n%s", col, outV5)
		}
	}
	outV4 := store.TranslateDDL(schemaV4)
	if !strings.Contains(outV4, "ADD COLUMN title") || !strings.Contains(outV4, "ADD COLUMN year") {
		t.Fatalf("schemaV4 columns missing from translated DDL:\n%s", outV4)
	}
}

func TestBatchLookupByKeys(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()

	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 100, MediaType: MediaShow, MonitorMode: ModeAll}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 200, MediaType: MediaShow, MonitorMode: ModeAll}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 300, MediaType: MediaMovie}); err != nil {
		t.Fatal(err)
	}

	if err := s.SetEpisodeMonitors(ctx, []EpisodeMonitor{
		{CatalogKey: 100, Season: 1, Episode: 2, Monitored: false},
		{CatalogKey: 100, Season: 1, Episode: 1, Monitored: true},
		{CatalogKey: 200, Season: 2, Episode: 1, Monitored: true},
	}); err != nil {
		t.Fatal(err)
	}

	epsAll, err := s.ListEpisodeMonitorsByKeys(ctx, []int64{100, 200, 300}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(epsAll[100]) != 2 || epsAll[100][0].Episode != 1 || epsAll[100][1].Episode != 2 {
		t.Fatalf("epsAll[100] = %+v", epsAll[100])
	}
	if len(epsAll[200]) != 1 || epsAll[200][0].Season != 2 {
		t.Fatalf("epsAll[200] = %+v", epsAll[200])
	}
	if len(epsAll[300]) != 0 {
		t.Fatalf("epsAll[300] = %+v, want empty", epsAll[300])
	}

	epsMon, err := s.ListEpisodeMonitorsByKeys(ctx, []int64{100, 200}, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(epsMon[100]) != 1 || epsMon[100][0].Episode != 1 {
		t.Fatalf("epsMon[100] = %+v", epsMon[100])
	}

	if _, err := s.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey: 100, Season: 1, Episode: 1, ReleaseID: "r1", NZBBlobKey: "b1", QualityProfile: "hd",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey: 300, Season: 0, Episode: 0, ReleaseID: "r2", NZBBlobKey: "b2", QualityProfile: "4k",
	}); err != nil {
		t.Fatal(err)
	}

	rels, err := s.ListValidatedReleasesByKeys(ctx, []int64{100, 200, 300})
	if err != nil {
		t.Fatal(err)
	}
	if len(rels[100]) != 1 || rels[100][0].ReleaseID != "r1" {
		t.Fatalf("rels[100] = %+v", rels[100])
	}
	if len(rels[200]) != 0 {
		t.Fatalf("rels[200] = %+v, want empty", rels[200])
	}
	if len(rels[300]) != 1 || rels[300][0].ReleaseID != "r2" {
		t.Fatalf("rels[300] = %+v", rels[300])
	}

	emptyEps, err := s.ListEpisodeMonitorsByKeys(ctx, nil, false)
	if err != nil || len(emptyEps) != 0 {
		t.Fatalf("empty eps: %v %v", emptyEps, err)
	}
	emptyRels, err := s.ListValidatedReleasesByKeys(ctx, nil)
	if err != nil || len(emptyRels) != 0 {
		t.Fatalf("empty rels: %v %v", emptyRels, err)
	}
}

func TestMonitorTitleYearPreservedAndListQueueByKey(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()

	got, err := s.UpsertMonitor(ctx, Monitor{
		CatalogKey:  501,
		MediaType:   MediaMovie,
		TMDBID:      550,
		Title:       "Fight Club",
		Year:        1999,
		MonitorMode: ModeAll,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Title != "Fight Club" || got.Year != 1999 {
		t.Fatalf("got title=%q year=%d, want Fight Club / 1999", got.Title, got.Year)
	}

	// Updating without title/year preserves existing stored title/year.
	updated, err := s.UpsertMonitor(ctx, Monitor{
		CatalogKey:     501,
		MediaType:      MediaMovie,
		TMDBID:         550,
		QualityProfile: "4k",
		MonitorMode:    ModeAll,
	})
	if err != nil {
		t.Fatal(err)
	}
	if updated.Title != "Fight Club" || updated.Year != 1999 || updated.QualityProfile != "4k" {
		t.Fatalf("updated = %+v, want preserved title/year and profile 4k", updated)
	}

	if _, _, err := s.Enqueue(ctx, 501, 0, 0, ReasonInitial, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Enqueue(ctx, 502, 1, 1, ReasonInitial, 0); err != nil {
		t.Fatal(err)
	}
	jobs, err := s.ListQueueByKey(ctx, 501)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].CatalogKey != 501 {
		t.Fatalf("ListQueueByKey(501) = %+v, want 1 job for 501", jobs)
	}
}

func TestClaimClearsLastError(t *testing.T) {
	s, c := newTestStore(t)
	ctx := context.Background()

	// 1. ClaimNext clears last_error.
	it1, _, err := s.Enqueue(ctx, 101, 0, 0, ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimNext(ctx); err != nil {
		t.Fatal(err)
	}
	deferAt := c.t.Add(time.Minute).Unix()
	if err := s.Defer(ctx, it1.ID, "indexer background budget exhausted (nzbgeek: aiolib daily cap)", deferAt); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(2 * time.Minute)
	claimed1, err := s.ClaimNext(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if claimed1.LastError != "" {
		t.Fatalf("ClaimNext LastError = %q, want empty", claimed1.LastError)
	}
	if err := s.Ack(ctx, claimed1.ID); err != nil {
		t.Fatal(err)
	}

	// 2. ClaimNextPrioritized clears last_error.
	it2, _, err := s.Enqueue(ctx, 102, 0, 0, ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimNextPrioritized(ctx); err != nil {
		t.Fatal(err)
	}
	deferAt = c.t.Add(time.Minute).Unix()
	if err := s.Defer(ctx, it2.ID, "indexer background budget exhausted (nzbgeek: aiolib daily cap)", deferAt); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(2 * time.Minute)
	claimed2, err := s.ClaimNextPrioritized(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if claimed2.LastError != "" {
		t.Fatalf("ClaimNextPrioritized LastError = %q, want empty", claimed2.LastError)
	}
	if err := s.Ack(ctx, claimed2.ID); err != nil {
		t.Fatal(err)
	}

	// 3. ClaimNextRecheck clears last_error.
	it3, _, err := s.Enqueue(ctx, 103, 0, 0, ReasonRecheck, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ClaimNextRecheck(ctx); err != nil {
		t.Fatal(err)
	}
	deferAt = c.t.Add(time.Minute).Unix()
	if err := s.Defer(ctx, it3.ID, "indexer background budget exhausted (nzbgeek: aiolib daily cap)", deferAt); err != nil {
		t.Fatal(err)
	}
	c.t = c.t.Add(2 * time.Minute)
	claimed3, err := s.ClaimNextRecheck(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if claimed3.LastError != "" {
		t.Fatalf("ClaimNextRecheck LastError = %q, want empty", claimed3.LastError)
	}
}

func TestReleaseBudgetDeferred(t *testing.T) {
	s, c := newTestStore(t)
	ctx := context.Background()
	future := c.t.Add(6 * time.Hour).Unix()

	j1, _, _ := s.Enqueue(ctx, 201, 0, 0, ReasonInitial, 0)
	if _, err := s.ClaimNext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Defer(ctx, j1.ID, "indexer background budget exhausted (nzbgeek: aiolib daily cap)", future); err != nil {
		t.Fatal(err)
	}

	j2, _, _ := s.Enqueue(ctx, 202, 0, 0, ReasonInitial, 0)
	if _, err := s.ClaimNext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Defer(ctx, j2.ID, "no ranked candidates from budgeted indexers (nzbgeek: newznab speculative_share (discovery share))", future); err != nil {
		t.Fatal(err)
	}

	j3, _, _ := s.Enqueue(ctx, 203, 0, 0, ReasonInitial, 0)
	if _, err := s.ClaimNext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Fail(ctx, j3.ID, "connection reset by peer", future, 3); err != nil {
		t.Fatal(err)
	}

	// Release only catalog_key 201.
	n, err := s.ReleaseBudgetDeferredForCatalogKey(ctx, 201)
	if err != nil || n != 1 {
		t.Fatalf("ReleaseBudgetDeferredForCatalogKey = %d, %v; want 1, nil", n, err)
	}
	got1, _ := s.GetQueueItem(ctx, j1.ID)
	if got1.NotBefore != 0 || got1.LastError != "" {
		t.Fatalf("j1 after key release = %+v, want not_before=0 and empty last_error", got1)
	}
	got2, _ := s.GetQueueItem(ctx, j2.ID)
	if got2.NotBefore != future || got2.LastError == "" {
		t.Fatalf("j2 should still be deferred, got %+v", got2)
	}

	// Release all remaining budget-deferred jobs; j3 (transient error) must remain untouched.
	n, err = s.ReleaseBudgetDeferred(ctx)
	if err != nil || n != 1 {
		t.Fatalf("ReleaseBudgetDeferred = %d, %v; want 1, nil", n, err)
	}
	got2, _ = s.GetQueueItem(ctx, j2.ID)
	if got2.NotBefore != 0 || got2.LastError != "" {
		t.Fatalf("j2 after full release = %+v, want not_before=0 and empty last_error", got2)
	}
	got3, _ := s.GetQueueItem(ctx, j3.ID)
	if got3.NotBefore != future || got3.LastError != "connection reset by peer" {
		t.Fatalf("j3 transient failure should be untouched, got %+v", got3)
	}
}
