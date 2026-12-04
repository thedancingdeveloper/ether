package app

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

func collectionMemberKeys(t *testing.T, a *App, collectionID int64) []int64 {
	t.Helper()
	rows, err := a.db.QueryContext(context.Background(), `SELECT key FROM collections_members WHERE spec_id=? ORDER BY pos`, collectionID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		out = append(out, k)
	}
	return out
}

func TestPluginAIOLibEnsureLibraryIsIdempotent(t *testing.T) {
	a := setupTestAppOwner(t)
	ctx := context.Background()
	b := newPluginAIOLib(a)

	first, err := b.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{Name: "Trending Movies", MediaType: "movie"})
	if err != nil {
		t.Fatal(err)
	}
	if !first.Created || first.LibraryID <= 0 || first.CollectionID <= 0 || first.MediaType != "movie" {
		t.Fatalf("first ensure = %+v", first)
	}
	again, err := b.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{Name: " trending movies ", MediaType: "movie"})
	if err != nil || again.Created || again.LibraryID != first.LibraryID || again.CollectionID != first.CollectionID {
		t.Fatalf("second ensure = %+v, %v", again, err)
	}
	byID, err := b.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{LibraryID: first.LibraryID})
	if err != nil || byID.Created || byID.CollectionID != first.CollectionID {
		t.Fatalf("ensure by id = %+v, %v", byID, err)
	}
	// Same name but another media type is a different library.
	show, err := b.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{Name: "Trending Movies", MediaType: "show"})
	if err != nil || !show.Created || show.LibraryID == first.LibraryID {
		t.Fatalf("show ensure = %+v, %v", show, err)
	}
	// A media type mismatch on lookup by id is refused; a missing id is not found.
	var f *wasm.Fault
	if _, err := b.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{LibraryID: first.LibraryID, MediaType: "show"}); !errors.As(err, &f) {
		t.Fatalf("media type mismatch: got %v, want invalid_input", err)
	}
	if _, err := b.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{LibraryID: 999999}); !errors.Is(err, plugins.ErrNotFound) {
		t.Fatalf("missing id: got %v, want ErrNotFound", err)
	}

	libs, err := b.ListLibraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var found int
	for _, l := range libs {
		if l.ID == first.LibraryID {
			found++
			if l.Name != "Trending Movies" || l.MediaType != "movie" || l.CollectionID != first.CollectionID {
				t.Fatalf("listed library = %+v", l)
			}
		}
	}
	if found != 1 {
		t.Fatalf("library listed %d times, want 1 (libraries: %+v)", found, libs)
	}
}

func TestPluginAIOLibMultipleFeedsUnionIntoOneLibrary(t *testing.T) {
	a := setupTestAppOwner(t)
	ctx := context.Background()
	b := newPluginAIOLib(a)

	lib, err := b.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{Name: "Watchlist", MediaType: "movie"})
	if err != nil {
		t.Fatal(err)
	}
	upsert := func(tmdb int64, tags ...string) plugins.AIOLibMonitorUpsertResult {
		t.Helper()
		off := false
		res, err := b.UpsertMonitor(ctx, plugins.AIOLibMonitorUpsertRequest{
			MediaType: "movie", TMDBID: tmdb, Title: "Movie", Tags: tags, LibraryID: lib.LibraryID, Enqueue: &off,
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// Feed A adds 603 and 604; feed B overlaps on 604 and adds 605; feed A reruns.
	upsert(603, "feed-a")
	upsert(604, "feed-a")
	res := upsert(604, "feed-b")
	upsert(605, "feed-b")
	upsert(603, "feed-a")

	if res.Created || !res.Attached || res.LibraryID != lib.LibraryID || res.CollectionID != lib.CollectionID {
		t.Fatalf("overlapping upsert = %+v", res)
	}
	if !slices.Equal(res.Monitor.Tags, []string{"feed-a", "feed-b"}) {
		t.Fatalf("tags were not merged: %v", res.Monitor.Tags)
	}
	want := []int64{int64(core.MovieKey(603)), int64(core.MovieKey(604)), int64(core.MovieKey(605))}
	if got := collectionMemberKeys(t, a, lib.CollectionID); !slices.Equal(got, want) {
		t.Fatalf("collection members = %v, want %v", got, want)
	}

	mons, err := b.ListMonitors(ctx)
	if err != nil || len(mons) != 3 {
		t.Fatalf("monitors = %+v, %v", mons, err)
	}
	for _, m := range mons {
		if m.TMDBID == 604 && !slices.Equal(m.Tags, []string{"feed-a", "feed-b"}) {
			t.Fatalf("listed tags for 604 = %v", m.Tags)
		}
	}
}

func TestPluginAIOLibUpsertEnqueuesOnceAndPreservesFields(t *testing.T) {
	a := setupTestAppOwner(t)
	ctx := context.Background()
	b := newPluginAIOLib(a)
	key := int64(core.MovieKey(603))

	res, err := b.UpsertMonitor(ctx, plugins.AIOLibMonitorUpsertRequest{
		MediaType: "movie", TMDBID: 603, TVDBID: 7, Title: "The Matrix", Year: 1999, QualityProfile: "hd", MonitorMode: aiolib.ModeAll,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Created || res.Enqueued != 1 || res.Attached || res.Monitor.CatalogKey != key {
		t.Fatalf("first upsert = %+v", res)
	}
	// Re-upserting does not queue a duplicate, and omitted fields are kept.
	res, err = b.UpsertMonitor(ctx, plugins.AIOLibMonitorUpsertRequest{MediaType: "movie", TMDBID: 603})
	if err != nil {
		t.Fatal(err)
	}
	if res.Created || res.Enqueued != 0 {
		t.Fatalf("second upsert = %+v", res)
	}
	m := res.Monitor
	if m.TVDBID != 7 || m.Title != "The Matrix" || m.Year != 1999 || m.QualityProfile != "hd" || m.MonitorMode != aiolib.ModeAll {
		t.Fatalf("omitted fields were clobbered: %+v", m)
	}
	q, err := a.aiolibStore.ListQueueByKey(ctx, key)
	if err != nil || len(q) != 1 {
		t.Fatalf("queue = %+v, %v", q, err)
	}

	// enqueue=false queues nothing; an unknown mode is rejected before any write.
	off := false
	if res, err = b.UpsertMonitor(ctx, plugins.AIOLibMonitorUpsertRequest{MediaType: "movie", TMDBID: 604, Enqueue: &off}); err != nil || res.Enqueued != 0 {
		t.Fatalf("enqueue=false upsert = %+v, %v", res, err)
	}
	if q, _ = a.aiolibStore.ListQueueByKey(ctx, int64(core.MovieKey(604))); len(q) != 0 {
		t.Fatalf("enqueue=false queued %+v", q)
	}
	if _, err := b.UpsertMonitor(ctx, plugins.AIOLibMonitorUpsertRequest{MediaType: "movie", TMDBID: 605, MonitorMode: "bogus"}); err == nil {
		t.Fatal("expected an error for an unknown monitor_mode")
	}
	if _, err := a.aiolibStore.GetMonitor(ctx, int64(core.MovieKey(605))); !errors.Is(err, aiolib.ErrNotFound) {
		t.Fatalf("rejected upsert left a monitor behind: %v", err)
	}
}

func TestPluginAIOLibRefusesBadLibraryTargets(t *testing.T) {
	a := setupTestAppOwner(t)
	ctx := context.Background()
	b := newPluginAIOLib(a)
	off := false

	movies, err := b.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{Name: "Movies Feed", MediaType: "movie"})
	if err != nil {
		t.Fatal(err)
	}
	// A show cannot join a movie library; nothing is written when it is refused.
	if _, err := b.UpsertMonitor(ctx, plugins.AIOLibMonitorUpsertRequest{MediaType: "show", TMDBID: 1396, LibraryID: movies.LibraryID, Enqueue: &off}); err == nil {
		t.Fatal("expected a media type mismatch error")
	}
	if _, err := a.aiolibStore.GetMonitor(ctx, int64(core.ShowKey(1396))); !errors.Is(err, aiolib.ErrNotFound) {
		t.Fatalf("refused upsert left a monitor behind: %v", err)
	}
	if _, err := b.UpsertMonitor(ctx, plugins.AIOLibMonitorUpsertRequest{MediaType: "movie", TMDBID: 603, LibraryID: 999999, Enqueue: &off}); !errors.Is(err, plugins.ErrNotFound) {
		t.Fatalf("unknown library: got %v, want ErrNotFound", err)
	}
	// A collection Sonarr/Radarr sync rewrites on every run is off limits.
	if err := a.aiolibStore.UpsertArrSourceLibrary(ctx, "radarr-1", movies.CollectionID, movies.LibraryID); err != nil {
		t.Fatal(err)
	}
	if _, err := b.UpsertMonitor(ctx, plugins.AIOLibMonitorUpsertRequest{MediaType: "movie", TMDBID: 603, LibraryID: movies.LibraryID, Enqueue: &off}); err == nil {
		t.Fatal("expected Arr-managed collection to be refused")
	}
	if got := collectionMemberKeys(t, a, movies.CollectionID); len(got) != 0 {
		t.Fatalf("Arr-managed collection gained members: %v", got)
	}
}
