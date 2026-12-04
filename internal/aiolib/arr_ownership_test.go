package aiolib

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeArr serves a mutable Sonarr/Radarr v3 API for ownership tests.
type fakeArr struct {
	mu       sync.Mutex
	movies   []map[string]any
	series   []map[string]any
	episodes map[string][]map[string]any // by seriesId
	tags     []map[string]any
	tagHits  int
}

func (f *fakeArr) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/api/v3/movie":
			_ = json.NewEncoder(w).Encode(f.movies)
		case "/api/v3/series":
			_ = json.NewEncoder(w).Encode(f.series)
		case "/api/v3/episode":
			_ = json.NewEncoder(w).Encode(f.episodes[r.URL.Query().Get("seriesId")])
		case "/api/v3/tag":
			f.tagHits++
			_ = json.NewEncoder(w).Encode(f.tags)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeArr) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func runArrSync(t *testing.T, st *Store, srv *httptest.Server, appType string) ArrImportResult {
	t.Helper()
	sched, err := NewArrSyncScheduler(ArrSyncDeps{
		Store:      st,
		Sources:    func() []ArrSyncSourceConfig { return nil },
		HTTPClient: srv.Client(),
	}, ArrSyncOptions{})
	if err != nil {
		t.Fatal(err)
	}
	res, err := sched.SyncSource(context.Background(), ArrSyncSourceConfig{
		ID: appType, Type: appType, URL: srv.URL, APIKey: "k", Enabled: true, QueueSearch: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func markReady(t *testing.T, st *Store, key int64, season, episode int) {
	t.Helper()
	if _, err := st.UpsertValidatedRelease(context.Background(), ValidatedRelease{
		CatalogKey: key, Season: season, Episode: episode, ReleaseID: "rel", ReleaseTitle: "rel",
		Indexer: "idx", NZBBlobKey: "nzb", Status: ReleaseReady, NextCheckAt: time.Now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
}

func TestArrSyncPreservesUnmonitoredRadarrMovie(t *testing.T) {
	st, _ := newTestStore(t)
	ctx := context.Background()
	f := &fakeArr{movies: []map[string]any{{"id": 1, "title": "Heat", "year": 1995, "tmdbId": 949, "monitored": true, "hasFile": true}}}
	srv := f.server(t)

	runArrSync(t, st, srv, ArrTypeRadarr)
	key := catalogKeyForTMDB(MediaMovie, 949)
	markReady(t, st, key, 0, 0)
	m, err := st.GetMonitor(ctx, key)
	if err != nil || !m.ArrHasFile {
		t.Fatalf("after first sync: monitor=%+v err=%v, want ArrHasFile", m, err)
	}

	// Disk copy retired in Radarr: unmonitored, file deleted.
	f.set(func() { f.movies[0]["monitored"] = false; f.movies[0]["hasFile"] = false })
	res := runArrSync(t, st, srv, ArrTypeRadarr)
	if res.Preserved != 1 || res.SkippedUnmonitored != 0 {
		t.Fatalf("result = %+v, want 1 preserved", res)
	}
	m, err = st.GetMonitor(ctx, key)
	if err != nil {
		t.Fatalf("monitor dropped: %v", err)
	}
	if m.ArrHasFile {
		t.Fatalf("ArrHasFile still true after file removed")
	}
	if ok, _ := st.HasReadyRelease(ctx, key, 0, 0, ""); !ok {
		t.Fatalf("ready release lost after unmonitor")
	}

	// An unmonitored movie Ether never managed is still skipped.
	f.set(func() {
		f.movies = append(f.movies, map[string]any{"id": 2, "title": "Ronin", "tmdbId": 8195, "monitored": false})
	})
	res = runArrSync(t, st, srv, ArrTypeRadarr)
	if res.SkippedUnmonitored != 1 {
		t.Fatalf("result = %+v, want 1 skipped unmonitored", res)
	}
	if ok, _ := monitorExists(ctx, st, catalogKeyForTMDB(MediaMovie, 8195)); ok {
		t.Fatalf("unmanaged unmonitored movie was imported")
	}
}

func TestArrSyncPreservesManagedSonarrEpisodes(t *testing.T) {
	st, _ := newTestStore(t)
	ctx := context.Background()
	f := &fakeArr{
		series: []map[string]any{{"id": 7, "title": "Show", "tmdbId": 1399, "monitored": true}},
		episodes: map[string][]map[string]any{"7": {
			{"seasonNumber": 1, "episodeNumber": 1, "monitored": true, "hasFile": true, "airDateUtc": "2020-01-01T00:00:00Z"},
			{"seasonNumber": 1, "episodeNumber": 2, "monitored": true, "hasFile": false, "airDateUtc": "2020-01-08T00:00:00Z"},
		}},
	}
	srv := f.server(t)
	key := catalogKeyForTMDB(MediaShow, 1399)

	runArrSync(t, st, srv, ArrTypeSonarr)
	markReady(t, st, key, 1, 1)
	m, _ := st.GetMonitor(ctx, key)
	if !m.ArrHasFile {
		t.Fatalf("series ArrHasFile false, want true")
	}

	// Retire both episodes in Sonarr. E1 has a ready release and must stay
	// monitored; E2 has none and follows Sonarr.
	f.set(func() {
		for _, ep := range f.episodes["7"] {
			ep["monitored"] = false
			ep["hasFile"] = false
		}
	})
	runArrSync(t, st, srv, ArrTypeSonarr)
	eps, err := st.ListEpisodeMonitors(ctx, key, false)
	if err != nil || len(eps) != 2 {
		t.Fatalf("episodes = %+v err=%v", eps, err)
	}
	if !eps[0].Monitored || eps[1].Monitored {
		t.Fatalf("monitored = [%v %v], want [true false]", eps[0].Monitored, eps[1].Monitored)
	}
	if eps[0].HasFile || eps[1].HasFile {
		t.Fatalf("HasFile not refreshed: %+v", eps)
	}

	// Whole series unmonitored: still managed, state refreshed, E1 kept.
	f.set(func() { f.series[0]["monitored"] = false })
	res := runArrSync(t, st, srv, ArrTypeSonarr)
	if res.Preserved != 1 {
		t.Fatalf("result = %+v, want 1 preserved", res)
	}
	eps, _ = st.ListEpisodeMonitors(ctx, key, true)
	if len(eps) != 1 || eps[0].Episode != 1 {
		t.Fatalf("monitored episodes = %+v, want only E1", eps)
	}
	if ok, _ := st.HasReadyRelease(ctx, key, 1, 1, ""); !ok {
		t.Fatalf("ready release lost")
	}
}

func TestArrSyncKeepLocalTag(t *testing.T) {
	st, _ := newTestStore(t)
	ctx := context.Background()
	f := &fakeArr{
		tags: []map[string]any{{"id": 3, "label": "Keep-Local"}},
		movies: []map[string]any{
			{"id": 1, "title": "Local", "tmdbId": 11, "monitored": true, "hasFile": true, "tags": []int{3}},
			{"id": 2, "title": "Managed", "tmdbId": 12, "monitored": true},
		},
	}
	srv := f.server(t)

	res := runArrSync(t, st, srv, ArrTypeRadarr)
	if res.SkippedKeepLocal != 1 || res.Created != 1 {
		t.Fatalf("result = %+v, want 1 keep-local skip and 1 created", res)
	}
	if ok, _ := monitorExists(ctx, st, catalogKeyForTMDB(MediaMovie, 11)); ok {
		t.Fatalf("keep-local movie was imported")
	}

	// Tagging an already-managed title keep-local records the ownership and
	// drops it from the WebDAV ready view without deleting it.
	managed := catalogKeyForTMDB(MediaMovie, 12)
	markReady(t, st, managed, 0, 0)
	ready, err := st.ListWebDAVReadyReleases(ctx)
	if err != nil || len(ready) != 1 {
		t.Fatalf("ready before tag = %+v err=%v", ready, err)
	}
	f.set(func() { f.movies[1]["tags"] = []int{3} })
	res = runArrSync(t, st, srv, ArrTypeRadarr)
	if res.Preserved != 1 || res.Queued != 0 {
		t.Fatalf("result = %+v, want 1 preserved, none queued", res)
	}
	m, err := st.GetMonitor(ctx, managed)
	if err != nil || m.ArrOwnership != ArrOwnershipKeepLocal || m.ExposeOverWebDAV() || m.MayRetireDiskCopy() {
		t.Fatalf("monitor = %+v err=%v, want keep-local, not exposed, not retirable", m, err)
	}
	if ready, _ = st.ListWebDAVReadyReleases(ctx); len(ready) != 0 {
		t.Fatalf("keep-local release still in WebDAV ready view: %+v", ready)
	}
	if f.tagHits != 2 {
		t.Fatalf("tag list fetched %d times, want once per sync", f.tagHits)
	}
}

func TestArrSyncEtherStreamTag(t *testing.T) {
	st, _ := newTestStore(t)
	ctx := context.Background()
	f := &fakeArr{
		tags:   []map[string]any{{"id": 9, "label": "ether-stream"}},
		movies: []map[string]any{{"id": 1, "title": "Streamed", "tmdbId": 21, "monitored": false, "tags": []int{9}}},
		series: []map[string]any{{"id": 4, "title": "Streamed Show", "tmdbId": 22, "monitored": false, "tags": []int{9}}},
		episodes: map[string][]map[string]any{"4": {
			{"seasonNumber": 1, "episodeNumber": 1, "monitored": false, "airDateUtc": "2020-01-01T00:00:00Z"},
		}},
	}
	srv := f.server(t)

	res := runArrSync(t, st, srv, ArrTypeRadarr)
	if res.Created != 1 || res.Queued != 1 {
		t.Fatalf("radarr result = %+v, want unmonitored ether-stream movie created and queued", res)
	}
	m, err := st.GetMonitor(ctx, catalogKeyForTMDB(MediaMovie, 21))
	if err != nil || m.ArrOwnership != ArrOwnershipEtherStream || !m.ExposeOverWebDAV() {
		t.Fatalf("movie monitor = %+v err=%v", m, err)
	}

	res = runArrSync(t, st, srv, ArrTypeSonarr)
	if res.Created != 1 || res.EpisodesMonitored != 1 || res.Queued != 1 {
		t.Fatalf("sonarr result = %+v, want ether-stream series created with E1 monitored and queued", res)
	}
	eps, _ := st.ListEpisodeMonitors(ctx, catalogKeyForTMDB(MediaShow, 22), true)
	if len(eps) != 1 {
		t.Fatalf("monitored episodes = %+v, want 1", eps)
	}
}

func TestArrSyncTagFetchFailureFallsBack(t *testing.T) {
	st, _ := newTestStore(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/movie" {
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 1, "title": "X", "tmdbId": 31, "monitored": true, "tags": []int{1}}})
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	res := runArrSync(t, st, srv, ArrTypeRadarr)
	if res.Created != 1 || len(res.Warnings) != 1 {
		t.Fatalf("result = %+v, want import with one tag warning", res)
	}
}

func TestApplyMonitorModeKeepsEpisodeHasFile(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: 40, MediaType: MediaShow, TMDBID: 400, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetArrEpisodeMonitors(ctx, []EpisodeMonitor{
		{CatalogKey: 40, Season: 1, Episode: 1, Monitored: true, HasFile: true},
		{CatalogKey: 40, Season: 1, Episode: 2, Monitored: true},
		{CatalogKey: 40, Season: 1, Episode: 3, Monitored: true, HasFile: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ApplyMonitorMode(ctx, 40, []EpisodeInfo{{Season: 1, Episode: 1}, {Season: 1, Episode: 2}}); err != nil {
		t.Fatal(err)
	}
	eps, err := s.ListEpisodeMonitors(ctx, 40, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(eps) != 2 {
		t.Fatalf("got %d episodes, want 2 (S01E03 dropped)", len(eps))
	}
	if !eps[0].HasFile || eps[1].HasFile {
		t.Fatalf("has_file not preserved: %+v", eps)
	}
}
