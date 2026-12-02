package admin_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

type aiolibTestClock struct {
	mu sync.Mutex
	t  time.Time
}

func newAIOLibClock() *aiolibTestClock {
	return &aiolibTestClock{t: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}
}

func (c *aiolibTestClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *aiolibTestClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type stubIndexer struct {
	name      string
	dailyCap  int
	results   []core.Release
	searchErr error
	nzbs      map[string][]byte
	fetchErrs map[string]error

	mu          sync.Mutex
	searchCalls int
	fetchCalls  int
	lastReq     core.SearchRequest
}

func (s *stubIndexer) Name() string  { return s.name }
func (s *stubIndexer) DailyCap() int { return s.dailyCap }

func (s *stubIndexer) Search(_ context.Context, req core.SearchRequest) ([]core.Release, error) {
	s.mu.Lock()
	s.searchCalls++
	s.lastReq = req
	s.mu.Unlock()
	if s.searchErr != nil {
		return nil, s.searchErr
	}
	return append([]core.Release(nil), s.results...), nil
}

func (s *stubIndexer) FetchNZB(_ context.Context, rel core.Release) ([]byte, error) {
	s.mu.Lock()
	s.fetchCalls++
	s.mu.Unlock()
	if err, ok := s.fetchErrs[rel.ID]; ok {
		return nil, err
	}
	if data, ok := s.nzbs[rel.ID]; ok {
		return append([]byte(nil), data...), nil
	}
	return nil, core.ErrNotFound
}

type stubValidator struct {
	mu      sync.Mutex
	verdict aiolib.Verdict
	err     error
	calls   int
	lastNZB []byte
}

func (v *stubValidator) Validate(_ context.Context, nzbData []byte) (aiolib.Verdict, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.calls++
	v.lastNZB = append([]byte(nil), nzbData...)
	return v.verdict, v.err
}

type stubNZBStore struct {
	mu    sync.Mutex
	blobs map[string][]byte
}

func newStubNZBStore() *stubNZBStore {
	return &stubNZBStore{blobs: make(map[string][]byte)}
}

func (s *stubNZBStore) PutNZB(_ context.Context, releaseID string, data []byte) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := "blob:" + releaseID
	s.blobs[key] = append([]byte(nil), data...)
	return key, nil
}

func (s *stubNZBStore) GetNZB(_ context.Context, blobKey string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, ok := s.blobs[blobKey]
	if !ok {
		return nil, aiolib.ErrNotFound
	}
	return append([]byte(nil), data...), nil
}

type stubBlocklist struct {
	mu  sync.Mutex
	bad map[string]string
}

func newStubBlocklist() *stubBlocklist {
	return &stubBlocklist{bad: make(map[string]string)}
}

func (b *stubBlocklist) ReleaseBlocked(_ context.Context, releaseID string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	_, ok := b.bad[releaseID]
	return ok, nil
}

func (b *stubBlocklist) ReleasesBlocked(_ context.Context, ids []string) (map[string]bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		_, out[id] = b.bad[id]
	}
	return out, nil
}

func (b *stubBlocklist) MarkBad(_ context.Context, releaseID, reason string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.bad[releaseID] = reason
	return nil
}

type aiolibHarness struct {
	handler   *admin.Handler
	cfg       *config.Store
	store     *aiolib.Store
	clock     *aiolibTestClock
	indexers  []*stubIndexer
	validator *stubValidator
	nzbStore  *stubNZBStore
	blocklist *stubBlocklist
	tags      map[int64][]string
	episodes  map[int64][]aiolib.EpisodeInfo
}

func newAIOLibHarness(t *testing.T, indexers ...*stubIndexer) *aiolibHarness {
	t.Helper()
	clk := newAIOLibClock()
	aioStore, err := aiolib.NewStore(store.OpenTest(t), clk.now)
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := newStore(t, func(c *config.Config) {
		seededConfig(c)
		c.SetupComplete = true
	})
	h := &aiolibHarness{
		cfg:       cfgStore,
		store:     aioStore,
		clock:     clk,
		indexers:  indexers,
		validator: &stubValidator{verdict: aiolib.Verdict{Status: aiolib.StatusComplete, TotalArticles: 10, CheckedArticles: 10, CheckedDuration: 25 * time.Millisecond}},
		nzbStore:  newStubNZBStore(),
		blocklist: newStubBlocklist(),
		tags:      make(map[int64][]string),
		episodes:  make(map[int64][]aiolib.EpisodeInfo),
	}
	budgeted := make([]aiolib.BudgetedIndexer, 0, len(indexers))
	for _, ix := range indexers {
		budgeted = append(budgeted, ix)
	}
	var idxProvider aiolib.IndexerProvider
	if len(budgeted) > 0 {
		idxProvider = aiolib.StaticIndexers(budgeted...)
	}
	var worker *aiolib.QueueWorker
	if idxProvider != nil {
		worker, err = aiolib.NewQueueWorker(aiolib.QueueWorkerDeps{
			Store:     aioStore,
			Indexers:  idxProvider,
			Validator: h.validator,
			NZBStore:  h.nzbStore,
			Blocklist: h.blocklist,
		}, aiolib.QueueWorkerOptions{Now: clk.now})
		if err != nil {
			t.Fatal(err)
		}
	}
	h.handler = admin.NewHandler(admin.Deps{
		Config:       cfgStore,
		IsOwnerToken: storedOwner(cfgStore),
		AIOLibrary: &admin.AIOLibraryDeps{
			Store:     aioStore,
			Worker:    worker,
			Indexers:  idxProvider,
			Validator: h.validator,
			NZBStore:  h.nzbStore,
			NZBReader: h.nzbStore,
			Blocklist: h.blocklist,
			Now:       clk.now,
			Episodes: func(_ context.Context, key int64) ([]aiolib.EpisodeInfo, error) {
				return append([]aiolib.EpisodeInfo(nil), h.episodes[key]...), nil
			},
			TitleTags: func(_ context.Context, key int64) ([]string, error) {
				return append([]string(nil), h.tags[key]...), nil
			},
		},
	})
	return h
}

func (h *aiolibHarness) do(method, path, body string) *httptest.ResponseRecorder {
	r := req(method, "/ether"+path, body)
	r.Header.Set("Authorization", "Bearer "+ownerToken)
	return serve(h.handler, r)
}

func TestAIOLibAuthAndMutationGuard(t *testing.T) {
	h := newAIOLibHarness(t)

	routes := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/library/monitors", ""},
		{http.MethodPost, "/api/library/monitors", `{"catalog_key":10,"media_type":"movie","tmdb_id":550}`},
		{http.MethodGet, "/api/library/monitors/10", ""},
		{http.MethodPatch, "/api/library/monitors/10", `{"quality_profile":"4k"}`},
		{http.MethodDelete, "/api/library/monitors/10", ""},
		{http.MethodPatch, "/api/library/monitors/10/episodes", `{"season":1,"episode":1,"monitored":true}`},
		{http.MethodPost, "/api/library/monitors/10/search", ""},
		{http.MethodGet, "/api/library/monitors/10/candidates", ""},
		{http.MethodPost, "/api/library/monitors/10/grab", `{"release_id":"r1"}`},
		{http.MethodPost, "/api/library/monitors/10/reverify", ""},
		{http.MethodPost, "/api/library/monitors/10/blocklist", ""},
		{http.MethodGet, "/api/library/activity", ""},
	}

	for _, rt := range routes {
		t.Run("no_token_"+rt.method+"_"+rt.path, func(t *testing.T) {
			r := req(rt.method, "/ether"+rt.path, rt.body)
			rec := serve(h.handler, r)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("got %d want 401 (%s)", rec.Code, rec.Body)
			}
		})
		t.Run("bad_token_"+rt.method+"_"+rt.path, func(t *testing.T) {
			r := req(rt.method, "/ether"+rt.path, rt.body)
			r.Header.Set("Authorization", "Bearer wrong-token")
			rec := serve(h.handler, r)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("got %d want 401 (%s)", rec.Code, rec.Body)
			}
		})
		if rt.method != http.MethodGet {
			t.Run("missing_csrf_header_"+rt.method+"_"+rt.path, func(t *testing.T) {
				r := req(rt.method, "/ether"+rt.path, rt.body)
				r.Header.Del("X-Ether-Request")
				r.Header.Set("Authorization", "Bearer "+ownerToken)
				rec := serve(h.handler, r)
				if rec.Code != http.StatusForbidden {
					t.Fatalf("got %d want 403 (%s)", rec.Code, rec.Body)
				}
			})
			if rt.body != "" {
				t.Run("non_json_content_type_"+rt.method+"_"+rt.path, func(t *testing.T) {
					r := req(rt.method, "/ether"+rt.path, rt.body)
					r.Header.Set("Content-Type", "text/plain")
					r.Header.Set("Authorization", "Bearer "+ownerToken)
					rec := serve(h.handler, r)
					if rec.Code != http.StatusForbidden {
						t.Fatalf("got %d want 403 (%s)", rec.Code, rec.Body)
					}
				})
			}
		}
	}
}

func TestAIOLibMonitorsCRUDAndFilters(t *testing.T) {
	h := newAIOLibHarness(t)
	now := h.clock.now().Unix()
	showKey := int64(core.ShowKey(1399))
	h.episodes[showKey] = []aiolib.EpisodeInfo{
		{Season: 0, Episode: 1, AirDate: now - 86400},
		{Season: 1, Episode: 1, AirDate: now - 864000},
		{Season: 2, Episode: 1, AirDate: now - 3600},
		{Season: 2, Episode: 2, AirDate: now - 1800},
	}

	// Create show with omitted monitor_mode -> defaults to latest_season; monitor_specials=true; search_now=true.
	rec := h.do(http.MethodPost, "/api/library/monitors", `{
		"media_type": "show",
		"tmdb_id": 1399,
		"tvdb_id": 121361,
		"monitor_specials": true,
		"quality_profile": "hd-1080p",
		"search_now": true
	}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST show: %d %s", rec.Code, rec.Body)
	}
	var createdShow struct {
		Monitor struct {
			CatalogKey        int64  `json:"catalog_key"`
			MediaType         string `json:"media_type"`
			TMDBID            int64  `json:"tmdb_id"`
			TVDBID            int64  `json:"tvdb_id"`
			MonitorMode       string `json:"monitor_mode"`
			MonitorSpecials   bool   `json:"monitor_specials"`
			QualityProfile    string `json:"quality_profile"`
			Status            string `json:"status"`
			EpisodesMonitored int    `json:"episodes_monitored"`
			EpisodesTotal     int    `json:"episodes_total"`
			QueuePending      int    `json:"queue_pending"`
		} `json:"monitor"`
		Episodes []struct {
			Season    int  `json:"season"`
			Episode   int  `json:"episode"`
			Monitored bool `json:"monitored"`
		} `json:"episodes"`
		Queued []struct {
			Season  int    `json:"season"`
			Episode int    `json:"episode"`
			Reason  string `json:"reason"`
		} `json:"queued"`
	}
	decode(t, rec, &createdShow)
	if createdShow.Monitor.CatalogKey != showKey {
		t.Fatalf("catalog_key=%d want %d", createdShow.Monitor.CatalogKey, showKey)
	}
	if createdShow.Monitor.MonitorMode != aiolib.ModeLatestSeason {
		t.Fatalf("monitor_mode=%q want %q", createdShow.Monitor.MonitorMode, aiolib.ModeLatestSeason)
	}
	if !createdShow.Monitor.MonitorSpecials || createdShow.Monitor.QualityProfile != "hd-1080p" {
		t.Fatalf("unexpected monitor fields: %+v", createdShow.Monitor)
	}
	// Latest season (S2E1, S2E2) + special (S0E1) = 3 monitored out of 4.
	if createdShow.Monitor.EpisodesMonitored != 3 || createdShow.Monitor.EpisodesTotal != 4 {
		t.Fatalf("episodes monitored=%d total=%d want 3/4", createdShow.Monitor.EpisodesMonitored, createdShow.Monitor.EpisodesTotal)
	}
	if len(createdShow.Queued) != 3 || createdShow.Monitor.Status != "queued" {
		t.Fatalf("expected 3 queued jobs and status queued, got %d / %q", len(createdShow.Queued), createdShow.Monitor.Status)
	}

	// Create movie with tmdb_id only -> auto-derives catalog_key and defaults mode to all.
	movieKey := int64(core.MovieKey(550))
	rec = h.do(http.MethodPost, "/api/library/monitors", `{
		"media_type": "movie",
		"tmdb_id": 550,
		"quality_profile": "4k"
	}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST movie: %d %s", rec.Code, rec.Body)
	}
	// Attach a ready validated release to the movie and tags to both titles.
	_, err := h.store.UpsertValidatedRelease(context.Background(), aiolib.ValidatedRelease{
		CatalogKey:     movieKey,
		ReleaseID:      "rel-movie-1",
		ReleaseTitle:   "Fight.Club.1999.2160p",
		Indexer:        "nzbgeek",
		QualityProfile: "4k",
		SizeBytes:      20 << 30,
		NZBBlobKey:     "blob:rel-movie-1",
		Status:         aiolib.ReleaseReady,
	})
	if err != nil {
		t.Fatal(err)
	}
	h.tags[movieKey] = []string{"Favorites", "4K-Club"}
	h.tags[showKey] = []string{"Drama"}

	// Filter by media_type.
	rec = h.do(http.MethodGet, "/api/library/monitors?media_type=movie", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET monitors media_type: %d %s", rec.Code, rec.Body)
	}
	var listResp struct {
		Items []struct {
			CatalogKey int64    `json:"catalog_key"`
			Status     string   `json:"status"`
			Tags       []string `json:"tags"`
		} `json:"items"`
		Total int `json:"total"`
	}
	decode(t, rec, &listResp)
	if listResp.Total != 1 || listResp.Items[0].CatalogKey != movieKey || listResp.Items[0].Status != "ready" {
		t.Fatalf("unexpected movie list: %+v", listResp)
	}

	// Filter by status=queued.
	rec = h.do(http.MethodGet, "/api/library/monitors?status=queued", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET monitors status: %d %s", rec.Code, rec.Body)
	}
	listResp.Items = nil
	decode(t, rec, &listResp)
	if listResp.Total != 1 || listResp.Items[0].CatalogKey != showKey {
		t.Fatalf("unexpected status=queued list: %+v", listResp)
	}

	// Filter by quality_profile=4k.
	rec = h.do(http.MethodGet, "/api/library/monitors?quality_profile=4k", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET monitors profile: %d %s", rec.Code, rec.Body)
	}
	listResp.Items = nil
	decode(t, rec, &listResp)
	if listResp.Total != 1 || listResp.Items[0].CatalogKey != movieKey {
		t.Fatalf("unexpected quality_profile list: %+v", listResp)
	}

	// Filter by tag (case-insensitive).
	rec = h.do(http.MethodGet, "/api/library/monitors?tag=favorites", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET monitors tag: %d %s", rec.Code, rec.Body)
	}
	listResp.Items = nil
	decode(t, rec, &listResp)
	if listResp.Total != 1 || listResp.Items[0].CatalogKey != movieKey {
		t.Fatalf("unexpected tag list: %+v", listResp)
	}

	// GET single monitor detail.
	rec = h.do(http.MethodGet, "/api/library/monitors/"+core.RatingKey(showKey).String(), "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET monitor detail: %d %s", rec.Code, rec.Body)
	}

	// PATCH monitor: switch mode to pilot, specials false, reapply_mode true.
	rec = h.do(http.MethodPatch, "/api/library/monitors/"+core.RatingKey(showKey).String(), `{
		"monitor_mode": "pilot",
		"monitor_specials": false,
		"quality_profile": "4k",
		"reapply_mode": true
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH monitor: %d %s", rec.Code, rec.Body)
	}
	var patchResp struct {
		Monitor struct {
			MonitorMode       string `json:"monitor_mode"`
			MonitorSpecials   bool   `json:"monitor_specials"`
			QualityProfile    string `json:"quality_profile"`
			EpisodesMonitored int    `json:"episodes_monitored"`
		} `json:"monitor"`
	}
	decode(t, rec, &patchResp)
	if patchResp.Monitor.MonitorMode != aiolib.ModePilot || patchResp.Monitor.MonitorSpecials || patchResp.Monitor.QualityProfile != "4k" || patchResp.Monitor.EpisodesMonitored != 1 {
		t.Fatalf("unexpected patch result: %+v", patchResp.Monitor)
	}

	// DELETE monitor cascades and returns 204; second DELETE returns 404.
	rec = h.do(http.MethodDelete, "/api/library/monitors/"+core.RatingKey(showKey).String(), "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE monitor: %d %s", rec.Code, rec.Body)
	}
	rec = h.do(http.MethodDelete, "/api/library/monitors/"+core.RatingKey(showKey).String(), "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second DELETE monitor: %d want 404", rec.Code)
	}

	// Validation errors.
	badCases := []struct {
		method string
		path   string
		body   string
		want   int
	}{
		{http.MethodGet, "/api/library/monitors?media_type=book", "", http.StatusBadRequest},
		{http.MethodGet, "/api/library/monitors?status=bogus", "", http.StatusBadRequest},
		{http.MethodPost, "/api/library/monitors", `{"media_type":"book","tmdb_id":1}`, http.StatusBadRequest},
		{http.MethodPost, "/api/library/monitors", `{"media_type":"show","tmdb_id":1,"monitor_mode":"bogus"}`, http.StatusBadRequest},
		{http.MethodPost, "/api/library/monitors", `{"media_type":"movie"}`, http.StatusBadRequest},
		{http.MethodPost, "/api/library/monitors", `{"media_type":"movie","tmdb_id":1,"unknown_field":true}`, http.StatusBadRequest},
		{http.MethodPatch, "/api/library/monitors/not-a-number", `{}`, http.StatusBadRequest},
		{http.MethodPatch, "/api/library/monitors/999999", `{"quality_profile":"hd"}`, http.StatusNotFound},
		{http.MethodPatch, "/api/library/monitors/" + core.RatingKey(movieKey).String(), `{"monitor_mode":"nope"}`, http.StatusBadRequest},
	}
	for _, tc := range badCases {
		rec := h.do(tc.method, tc.path, tc.body)
		if rec.Code != tc.want {
			t.Fatalf("%s %s (%s): got %d want %d (%s)", tc.method, tc.path, tc.body, rec.Code, tc.want, rec.Body)
		}
	}
}

func TestAIOLibPatchEpisodes(t *testing.T) {
	h := newAIOLibHarness(t)
	ctx := context.Background()
	showKey := int64(2001)
	movieKey := int64(1001)
	if _, err := h.store.UpsertMonitor(ctx, aiolib.Monitor{CatalogKey: showKey, MediaType: aiolib.MediaShow, TMDBID: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertMonitor(ctx, aiolib.Monitor{CatalogKey: movieKey, MediaType: aiolib.MediaMovie, TMDBID: 2}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetEpisodeMonitors(ctx, []aiolib.EpisodeMonitor{
		{CatalogKey: showKey, Season: 1, Episode: 1, Monitored: false, AirDate: 100},
		{CatalogKey: showKey, Season: 1, Episode: 2, Monitored: false, AirDate: 200},
		{CatalogKey: showKey, Season: 2, Episode: 1, Monitored: true, AirDate: 300},
		{CatalogKey: showKey, Season: 2, Episode: 2, Monitored: true, AirDate: 400},
	}); err != nil {
		t.Fatal(err)
	}

	// Single episode toggle (preserves air_date=100).
	rec := h.do(http.MethodPatch, "/api/library/monitors/2001/episodes", `{"season":1,"episode":1,"monitored":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("single toggle: %d %s", rec.Code, rec.Body)
	}
	eps, _ := h.store.ListEpisodeMonitors(ctx, showKey, false)
	if !eps[0].Monitored || eps[0].AirDate != 100 {
		t.Fatalf("single toggle failed or lost air_date: %+v", eps[0])
	}

	// Bulk season toggle: disable season 2, enable season 1, plus override S2E2 back to monitored.
	rec = h.do(http.MethodPatch, "/api/library/monitors/2001/episodes", `{
		"seasons": [{"season": 1, "monitored": true}, {"season": 2, "monitored": false}],
		"episodes": [{"season": 2, "episode": 2, "monitored": true}]
	}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("bulk toggle: %d %s", rec.Code, rec.Body)
	}
	var resp struct {
		Updated  int `json:"updated"`
		Episodes []struct {
			Season    int  `json:"season"`
			Episode   int  `json:"episode"`
			Monitored bool `json:"monitored"`
		} `json:"episodes"`
	}
	decode(t, rec, &resp)
	if resp.Updated != 4 || len(resp.Episodes) != 4 {
		t.Fatalf("unexpected bulk response: %+v", resp)
	}
	want := map[[2]int]bool{{1, 1}: true, {1, 2}: true, {2, 1}: false, {2, 2}: true}
	for _, e := range resp.Episodes {
		if e.Monitored != want[[2]int{e.Season, e.Episode}] {
			t.Fatalf("S%dE%d monitored=%v want %v", e.Season, e.Episode, e.Monitored, want[[2]int{e.Season, e.Episode}])
		}
	}

	// Validation & error cases.
	if rec := h.do(http.MethodPatch, "/api/library/monitors/1001/episodes", `{"season":1,"episode":1,"monitored":true}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("movie episodes patch: got %d want 400", rec.Code)
	}
	if rec := h.do(http.MethodPatch, "/api/library/monitors/2001/episodes", `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty episodes patch: got %d want 400", rec.Code)
	}
	if rec := h.do(http.MethodPatch, "/api/library/monitors/2001/episodes", `{"season":9,"monitored":true}`); rec.Code != http.StatusNotFound {
		t.Fatalf("missing season toggle: got %d want 404", rec.Code)
	}
}

func TestAIOLibSearchEnqueue(t *testing.T) {
	h := newAIOLibHarness(t)
	ctx := context.Background()
	if _, err := h.store.UpsertMonitor(ctx, aiolib.Monitor{CatalogKey: 101, MediaType: aiolib.MediaMovie, TMDBID: 550}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertMonitor(ctx, aiolib.Monitor{CatalogKey: 202, MediaType: aiolib.MediaShow, TMDBID: 1399}); err != nil {
		t.Fatal(err)
	}
	if err := h.store.SetEpisodeMonitors(ctx, []aiolib.EpisodeMonitor{
		{CatalogKey: 202, Season: 1, Episode: 1, Monitored: false},
		{CatalogKey: 202, Season: 2, Episode: 1, Monitored: true},
		{CatalogKey: 202, Season: 2, Episode: 2, Monitored: true},
	}); err != nil {
		t.Fatal(err)
	}

	// Empty body allowed on movie search.
	rec := h.do(http.MethodPost, "/api/library/monitors/101/search", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("movie search: %d %s", rec.Code, rec.Body)
	}
	var res struct {
		Queued []struct {
			CatalogKey int64  `json:"catalog_key"`
			Season     int    `json:"season"`
			Episode    int    `json:"episode"`
			Reason     string `json:"reason"`
		} `json:"queued"`
		Created int `json:"created"`
	}
	decode(t, rec, &res)
	if res.Created != 1 || len(res.Queued) != 1 || res.Queued[0].Reason != aiolib.ReasonManual {
		t.Fatalf("unexpected movie search response: %+v", res)
	}

	// Deduplicated second call reports created=0.
	rec = h.do(http.MethodPost, "/api/library/monitors/101/search", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("duplicate movie search: %d %s", rec.Code, rec.Body)
	}
	decode(t, rec, &res)
	if res.Created != 0 || len(res.Queued) != 1 {
		t.Fatalf("expected deduplicated search, got %+v", res)
	}

	// Show search enqueues monitored episodes (S2E1, S2E2).
	rec = h.do(http.MethodPost, "/api/library/monitors/202/search", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("show search: %d %s", rec.Code, rec.Body)
	}
	decode(t, rec, &res)
	if res.Created != 2 || len(res.Queued) != 2 {
		t.Fatalf("expected 2 show episodes queued, got %+v", res)
	}

	// Single episode search even if unmonitored.
	rec = h.do(http.MethodPost, "/api/library/monitors/202/search", `{"season":1,"episode":1}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("single ep search: %d %s", rec.Code, rec.Body)
	}
	decode(t, rec, &res)
	if res.Created != 1 || res.Queued[0].Season != 1 || res.Queued[0].Episode != 1 {
		t.Fatalf("unexpected single ep search: %+v", res)
	}

	// Validation errors.
	if rec := h.do(http.MethodPost, "/api/library/monitors/101/search", `{"season":1,"episode":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("season on movie: got %d want 400", rec.Code)
	}
	if rec := h.do(http.MethodPost, "/api/library/monitors/202/search", `{"episode":1}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("episode without season: got %d want 400", rec.Code)
	}
	if rec := h.do(http.MethodPost, "/api/library/monitors/202/search", `{"reason":"bogus"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid reason: got %d want 400", rec.Code)
	}
	if rec := h.do(http.MethodPost, "/api/library/monitors/999/search", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown monitor search: got %d want 404", rec.Code)
	}
}

func TestAIOLibCandidatesAndManualGrab(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	nzbGood := []byte("<nzb>good</nzb>")
	nzbBad := []byte("<nzb>bad</nzb>")
	idx1 := &stubIndexer{
		name:     "nzbgeek",
		dailyCap: 100,
		results: []core.Release{
			{
				ID:      "rel-bad",
				GUID:    "g-bad",
				Indexer: "nzbgeek",
				Name:    "Movie.2025.2160p.REMUX",
				Size:    40 << 30,
				PubDate: now.Add(-24 * time.Hour),
				Score:   95,
			},
			{
				ID:      "rel-good",
				GUID:    "g-good",
				Indexer: "nzbgeek",
				Name:    "Movie.2025.1080p.BluRay",
				Size:    12 << 30,
				PubDate: now.Add(-12 * time.Hour),
				Score:   80,
			},
		},
		nzbs: map[string][]byte{
			"rel-bad": nzbBad,
		},
		// Simulate primary indexer missing rel-good so grab falls back to idx2.
		fetchErrs: map[string]error{
			"rel-good": errors.New("temporary 503"),
		},
	}
	idx2 := &stubIndexer{
		name:     "drunken",
		dailyCap: 50,
		results: []core.Release{
			// Duplicate of rel-good on a second indexer -> merged into Fallbacks.
			{
				ID:      "rel-good-alt",
				GUID:    "g-good-alt",
				Indexer: "drunken",
				Name:    "Movie.2025.1080p.BluRay",
				Size:    12 << 30,
				PubDate: now.Add(-12 * time.Hour),
				Score:   75,
			},
		},
		nzbs: map[string][]byte{
			"rel-good-alt": nzbGood,
		},
	}
	h := newAIOLibHarness(t, idx1, idx2)
	ctx := context.Background()
	if _, err := h.store.UpsertMonitor(ctx, aiolib.Monitor{
		CatalogKey:     500,
		MediaType:      aiolib.MediaMovie,
		TMDBID:         550,
		QualityProfile: "hd-1080p",
	}); err != nil {
		t.Fatal(err)
	}
	// Mark rel-bad on the blocklist so interactive search flags bad=true.
	_ = h.blocklist.MarkBad(ctx, "rel-bad", "dmca")

	// Interactive search returns both candidates, ordered by score, with bad flag and age_hours.
	rec := h.do(http.MethodGet, "/api/library/monitors/500/candidates", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET candidates: %d %s", rec.Code, rec.Body)
	}
	var candResp struct {
		CatalogKey int64 `json:"catalog_key"`
		Candidates []struct {
			ReleaseID string  `json:"release_id"`
			Title     string  `json:"title"`
			Indexer   string  `json:"indexer"`
			SizeBytes int64   `json:"size_bytes"`
			AgeHours  float64 `json:"age_hours"`
			Score     float64 `json:"score"`
			Bad       bool    `json:"bad"`
		} `json:"candidates"`
	}
	decode(t, rec, &candResp)
	if len(candResp.Candidates) != 2 {
		t.Fatalf("got %d candidates want 2: %+v", len(candResp.Candidates), candResp.Candidates)
	}
	if candResp.Candidates[0].ReleaseID != "rel-bad" || !candResp.Candidates[0].Bad || candResp.Candidates[0].AgeHours != 24 || candResp.Candidates[0].Score != 95 {
		t.Fatalf("unexpected top candidate: %+v", candResp.Candidates[0])
	}
	if candResp.Candidates[1].ReleaseID != "rel-good" || candResp.Candidates[1].Bad || candResp.Candidates[1].AgeHours != 12 {
		t.Fatalf("unexpected second candidate: %+v", candResp.Candidates[1])
	}

	// Verify interactive calls were recorded against budgets.
	u1, _ := h.store.BudgetFor(ctx, "nzbgeek")
	u2, _ := h.store.BudgetFor(ctx, "drunken")
	if u1.InteractiveCalls != 1 || u2.InteractiveCalls != 1 {
		t.Fatalf("expected 1 interactive call each, got nzbgeek=%d drunken=%d", u1.InteractiveCalls, u2.InteractiveCalls)
	}

	// Grab rel-good -> falls back to idx2, validates (repairable), stores NZB, upserts validated_releases.
	h.validator.verdict = aiolib.Verdict{
		Status:          aiolib.StatusRepairable,
		TotalArticles:   20,
		CheckedArticles: 20,
		MissingArticles: 1,
		MissingBlocks:   1,
		RecoveryBlocks:  5,
		CheckedDuration: 40 * time.Millisecond,
	}
	rec = h.do(http.MethodPost, "/api/library/monitors/500/grab", `{"release_id":"rel-good"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST grab good: %d %s", rec.Code, rec.Body)
	}
	var grabResp struct {
		Release struct {
			ReleaseID      string `json:"release_id"`
			Indexer        string `json:"indexer"`
			Status         string `json:"status"`
			PAR2Repairable bool   `json:"par2_repairable"`
			NZBBlobKey     string `json:"nzb_blob_key"`
		} `json:"release"`
		Verdict struct {
			Status   string `json:"status"`
			Playable bool   `json:"playable"`
		} `json:"verdict"`
	}
	decode(t, rec, &grabResp)
	if grabResp.Release.ReleaseID != "rel-good-alt" || grabResp.Release.Indexer != "drunken" || grabResp.Release.Status != aiolib.ReleaseReady || !grabResp.Release.PAR2Repairable {
		t.Fatalf("unexpected grab release: %+v", grabResp.Release)
	}
	if !grabResp.Verdict.Playable || grabResp.Verdict.Status != string(aiolib.StatusRepairable) {
		t.Fatalf("unexpected grab verdict: %+v", grabResp.Verdict)
	}
	if _, err := h.store.ReadyRelease(ctx, 500, 0, 0, "hd-1080p"); err != nil {
		t.Fatalf("expected ready release in store: %v", err)
	}

	// Grab rel-bad with unrepairable verdict -> 422 and marks bad in blocklist.
	h.validator.verdict = aiolib.Verdict{
		Status:          aiolib.StatusUnrepairable,
		TotalArticles:   20,
		CheckedArticles: 20,
		MissingArticles: 10,
		MissingBlocks:   10,
		RecoveryBlocks:  2,
		Reason:          "missing 10 blocks, only 2 recovery blocks",
	}
	rec = h.do(http.MethodPost, "/api/library/monitors/500/grab", `{"release_id":"rel-bad"}`)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST grab unrepairable: got %d want 422 (%s)", rec.Code, rec.Body)
	}
	if !strings.Contains(rec.Body.String(), "validation_failed") {
		t.Fatalf("expected validation_failed error, got %s", rec.Body)
	}

	// Unknown candidate release_id -> 404.
	if rec := h.do(http.MethodPost, "/api/library/monitors/500/grab", `{"release_id":"never-searched"}`); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown release grab: got %d want 404 (%s)", rec.Code, rec.Body)
	}
	// Empty release_id -> 400.
	if rec := h.do(http.MethodPost, "/api/library/monitors/500/grab", `{}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty release_id grab: got %d want 400 (%s)", rec.Code, rec.Body)
	}
}

func TestAIOLibReverifyBlocklistAndActivity(t *testing.T) {
	idx := &stubIndexer{name: "nzbgeek", dailyCap: 100}
	h := newAIOLibHarness(t, idx)
	ctx := context.Background()

	if _, err := h.store.UpsertMonitor(ctx, aiolib.Monitor{
		CatalogKey:     700,
		MediaType:      aiolib.MediaMovie,
		TMDBID:         700,
		QualityProfile: "hd",
	}); err != nil {
		t.Fatal(err)
	}
	blobKey, err := h.nzbStore.PutNZB(ctx, "rel-700", []byte("<nzb>700</nzb>"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertValidatedRelease(ctx, aiolib.ValidatedRelease{
		CatalogKey:     700,
		ReleaseID:      "rel-700",
		ReleaseTitle:   "Movie.700.1080p",
		Indexer:        "nzbgeek",
		QualityProfile: "hd",
		SizeBytes:      8 << 30,
		NZBBlobKey:     blobKey,
		Status:         aiolib.ReleaseReady,
		CheckedAt:      h.clock.now().Unix(),
		NextCheckAt:    h.clock.now().Add(time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	// Reverify passes -> stays ready, updates checked_at and next_check_at.
	h.clock.advance(2 * time.Hour)
	h.validator.verdict = aiolib.Verdict{Status: aiolib.StatusComplete, TotalArticles: 5, CheckedArticles: 5}
	rec := h.do(http.MethodPost, "/api/library/monitors/700/reverify", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST reverify healthy: %d %s", rec.Code, rec.Body)
	}
	var revResp struct {
		Playable bool `json:"playable"`
		Release  struct {
			Status      string `json:"status"`
			CheckedAt   int64  `json:"checked_at"`
			NextCheckAt int64  `json:"next_check_at"`
		} `json:"release"`
	}
	decode(t, rec, &revResp)
	if !revResp.Playable || revResp.Release.Status != aiolib.ReleaseReady || revResp.Release.CheckedAt != h.clock.now().Unix() {
		t.Fatalf("unexpected healthy reverify: %+v", revResp)
	}

	// Reverify fails -> marks decayed (and with replace=true also blocklists & enqueues replacement).
	h.validator.verdict = aiolib.Verdict{
		Status:          aiolib.StatusUnrepairable,
		TotalArticles:   5,
		CheckedArticles: 5,
		MissingArticles: 3,
		Reason:          "articles dmca removed",
	}
	rec = h.do(http.MethodPost, "/api/library/monitors/700/reverify", `{"replace":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST reverify decayed: %d %s", rec.Code, rec.Body)
	}
	decode(t, rec, &revResp)
	if revResp.Playable || revResp.Release.Status != aiolib.ReleaseDecayed {
		t.Fatalf("expected decayed release, got %+v", revResp)
	}

	// Blocklist current release & enqueue replacement.
	rec = h.do(http.MethodPost, "/api/library/monitors/700/blocklist", `{"reason":"corrupt video"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST blocklist: %d %s", rec.Code, rec.Body)
	}
	var blResp struct {
		BlocklistedReleaseID string `json:"blocklisted_release_id"`
		Reason               string `json:"reason"`
		Created              bool   `json:"created"`
		Queued               struct {
			CatalogKey int64  `json:"catalog_key"`
			Reason     string `json:"reason"`
			State      string `json:"state"`
		} `json:"queued"`
	}
	decode(t, rec, &blResp)
	if blResp.BlocklistedReleaseID != "rel-700" || blResp.Reason != "corrupt video" || !blResp.Created || blResp.Queued.Reason != aiolib.ReasonDecayReplace {
		t.Fatalf("unexpected blocklist response: %+v", blResp)
	}
	if blocked, _ := h.blocklist.ReleaseBlocked(ctx, "rel-700"); !blocked {
		t.Fatal("expected rel-700 to be marked bad in blocklist")
	}

	// Record budget usage and a failed queue job + failed release for GET /api/library/activity.
	if _, err := h.store.TryReserveBackgroundCapped(ctx, "nzbgeek", 100, 0.20); err != nil {
		t.Fatal(err)
	}
	if err := h.store.RecordInteractive(ctx, "nzbgeek"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertMonitor(ctx, aiolib.Monitor{CatalogKey: 701, MediaType: aiolib.MediaMovie, TMDBID: 701, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertValidatedRelease(ctx, aiolib.ValidatedRelease{
		CatalogKey:     701,
		ReleaseID:      "rel-701",
		ReleaseTitle:   "Failed.701",
		Indexer:        "nzbgeek",
		QualityProfile: "hd",
		NZBBlobKey:     "blob:701",
		Status:         aiolib.ReleaseFailed,
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.store.Enqueue(ctx, 701, 0, 0, aiolib.ReasonManual, 0); err != nil {
		t.Fatal(err)
	}
	claimed, err := h.store.ClaimNextPrioritized(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.Fail(ctx, claimed.ID, "no releases found", 0, 1); err != nil {
		t.Fatal(err)
	}

	rec = h.do(http.MethodGet, "/api/library/activity", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET activity: %d %s", rec.Code, rec.Body)
	}
	var actResp struct {
		Queue       []json.RawMessage `json:"queue"`
		QueueCounts map[string]int    `json:"queue_counts"`
		Budgets     []struct {
			Indexer             string  `json:"indexer"`
			DailyCap            int     `json:"daily_cap"`
			BackgroundLimit     int     `json:"background_limit"`
			BackgroundCalls     int     `json:"background_calls"`
			InteractiveCalls    int     `json:"interactive_calls"`
			BackgroundRemaining int     `json:"background_remaining"`
			InteractiveReserve  float64 `json:"interactive_reserve"`
		} `json:"budgets"`
		Decayed []struct {
			ReleaseID string `json:"release_id"`
		} `json:"decayed"`
		Failed []struct {
			ReleaseID string `json:"release_id"`
		} `json:"failed"`
		FailedJobs []struct {
			CatalogKey int64 `json:"catalog_key"`
		} `json:"failed_jobs"`
	}
	decode(t, rec, &actResp)
	if len(actResp.Queue) != 2 || actResp.QueueCounts[aiolib.QueueQueued] != 1 || actResp.QueueCounts[aiolib.QueueFailed] != 1 {
		t.Fatalf("unexpected queue/counts: len=%d counts=%+v", len(actResp.Queue), actResp.QueueCounts)
	}
	if len(actResp.Budgets) != 1 || actResp.Budgets[0].Indexer != "nzbgeek" || actResp.Budgets[0].DailyCap != 100 || actResp.Budgets[0].BackgroundLimit != 80 || actResp.Budgets[0].BackgroundCalls != 1 || actResp.Budgets[0].InteractiveCalls != 1 || actResp.Budgets[0].BackgroundRemaining != 79 {
		t.Fatalf("unexpected budgets: %+v", actResp.Budgets)
	}
	if len(actResp.Decayed) != 1 || actResp.Decayed[0].ReleaseID != "rel-700" {
		t.Fatalf("unexpected decayed: %+v", actResp.Decayed)
	}
	if len(actResp.Failed) != 1 || actResp.Failed[0].ReleaseID != "rel-701" {
		t.Fatalf("unexpected failed releases: %+v", actResp.Failed)
	}
	if len(actResp.FailedJobs) != 1 || actResp.FailedJobs[0].CatalogKey != 701 {
		t.Fatalf("unexpected failed jobs: %+v", actResp.FailedJobs)
	}

	// Activity state filter & invalid state.
	rec = h.do(http.MethodGet, "/api/library/activity?state=failed", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET activity state=failed: %d %s", rec.Code, rec.Body)
	}
	decode(t, rec, &actResp)
	if len(actResp.Queue) != 1 {
		t.Fatalf("expected 1 failed queue item, got %d", len(actResp.Queue))
	}
	if rec := h.do(http.MethodGet, "/api/library/activity?state=bogus", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid activity state: got %d want 400", rec.Code)
	}
}

func TestAIOLibUnavailableDeps(t *testing.T) {
	// Store configured, but indexers/validator/nzbstore nil -> action routes return 503 cleanly.
	h := newAIOLibHarness(t)
	ctx := context.Background()
	if _, err := h.store.UpsertMonitor(ctx, aiolib.Monitor{CatalogKey: 800, MediaType: aiolib.MediaMovie, TMDBID: 800}); err != nil {
		t.Fatal(err)
	}
	if rec := h.do(http.MethodGet, "/api/library/monitors/800/candidates", ""); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("candidates without indexers: got %d want 503 (%s)", rec.Code, rec.Body)
	}
	if rec := h.do(http.MethodPost, "/api/library/monitors/800/grab", `{"release_id":"r1"}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("grab without indexers: got %d want 503 (%s)", rec.Code, rec.Body)
	}
}

func TestAIOLibActivityBudgetAlignsWithConfiguredIndexers(t *testing.T) {
	h := newAIOLibHarness(t)
	ctx := context.Background()
	if err := h.cfg.Update(func(c *config.Config) error {
		c.Indexers = []config.Indexer{
			{ID: "ix-1", Name: "NZBgeek", DailyLimit: 5000, Enabled: true},
			{ID: "ix-2", Name: "DrunkenSlug", DailyLimit: 0, Enabled: true},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.TryReserveBackgroundCapped(ctx, "NZBgeek", 5000, aiolib.DefaultInteractiveReserve); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.TryReserveBackgroundCapped(ctx, "DrunkenSlug", aiolib.DefaultIndexerDailyCap, aiolib.DefaultInteractiveReserve); err != nil {
		t.Fatal(err)
	}

	rec := h.do(http.MethodGet, "/api/library/activity", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET activity: %d %s", rec.Code, rec.Body)
	}
	var resp struct {
		Budgets []struct {
			Indexer             string `json:"indexer"`
			DailyCap            int    `json:"daily_cap"`
			BackgroundLimit     int    `json:"background_limit"`
			BackgroundCalls     int    `json:"background_calls"`
			BackgroundRemaining int    `json:"background_remaining"`
		} `json:"budgets"`
	}
	decode(t, rec, &resp)
	if len(resp.Budgets) != 2 {
		t.Fatalf("expected 2 budgets, got %+v", resp.Budgets)
	}
	// ListBudgets orders by indexer name: DrunkenSlug (uncapped), NZBgeek (5000).
	if resp.Budgets[0].Indexer != "DrunkenSlug" || resp.Budgets[0].DailyCap != 0 || resp.Budgets[0].BackgroundLimit != 0 || resp.Budgets[0].BackgroundCalls != 1 || resp.Budgets[0].BackgroundRemaining != 0 {
		t.Fatalf("unexpected DrunkenSlug budget: %+v", resp.Budgets[0])
	}
	if resp.Budgets[1].Indexer != "NZBgeek" || resp.Budgets[1].DailyCap != 5000 || resp.Budgets[1].BackgroundLimit != 4000 || resp.Budgets[1].BackgroundRemaining != 3999 {
		t.Fatalf("unexpected NZBgeek budget: %+v", resp.Budgets[1])
	}
}

func TestAIOLibActivityQueryCountBounded(t *testing.T) {
	h := newAIOLibHarness(t)
	ctx := context.Background()

	runActivity := func() (int64, int, int) {
		t.Helper()
		readCtx, stats := store.WithQueryStats(ctx)
		r := req(http.MethodGet, "/ether/api/library/activity", "").WithContext(readCtx)
		r.Header.Set("Authorization", "Bearer "+ownerToken)
		rec := serve(h.handler, r)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET activity: %d %s", rec.Code, rec.Body)
		}
		var resp struct {
			Decayed []json.RawMessage `json:"decayed"`
			Failed  []json.RawMessage `json:"failed"`
		}
		decode(t, rec, &resp)
		return stats.Queries(), len(resp.Decayed), len(resp.Failed)
	}

	baseQueries, decayed0, failed0 := runActivity()
	if decayed0 != 0 || failed0 != 0 {
		t.Fatalf("expected empty activity, got decayed=%d failed=%d", decayed0, failed0)
	}

	const monitorCount = 50
	for i := 1; i <= monitorCount; i++ {
		key := int64(10000 + i)
		if _, err := h.store.UpsertMonitor(ctx, aiolib.Monitor{
			CatalogKey:     key,
			MediaType:      aiolib.MediaMovie,
			TMDBID:         key,
			QualityProfile: "hd",
		}); err != nil {
			t.Fatal(err)
		}
		status := aiolib.ReleaseReady
		switch {
		case i%5 == 0:
			status = aiolib.ReleaseDecayed
		case i%7 == 0:
			status = aiolib.ReleaseFailed
		}
		if _, err := h.store.UpsertValidatedRelease(ctx, aiolib.ValidatedRelease{
			CatalogKey:     key,
			ReleaseID:      "rel-" + string(rune('a'+i%26)) + "-" + string(rune('0'+i/10)) + string(rune('0'+i%10)),
			ReleaseTitle:   "Title",
			Indexer:        "nzbgeek",
			QualityProfile: "hd",
			NZBBlobKey:     "blob",
			Status:         status,
		}); err != nil {
			t.Fatal(err)
		}
	}

	manyQueries, decayedN, failedN := runActivity()
	if decayedN != 10 || failedN != 6 {
		t.Fatalf("unexpected decayed/failed counts: decayed=%d failed=%d", decayedN, failedN)
	}
	// Adding monitors must add at most the single batched validated_releases query
	// (0 monitors skips the IN-clause query; N<=5000 monitors adds 1 query).
	if manyQueries > baseQueries+1 {
		t.Fatalf("expected constant query count across %d monitors: base=%d many=%d", monitorCount, baseQueries, manyQueries)
	}
}

func TestAIOLibTVShowStatusReadyWithPartialEpisodes(t *testing.T) {
	h := newAIOLibHarness(t)
	ctx := context.Background()
	now := h.clock.now().Unix()

	showKey := int64(core.ShowKey(1399))
	h.episodes[showKey] = []aiolib.EpisodeInfo{
		{Season: 0, Episode: 1, AirDate: now - 86400},
		{Season: 1, Episode: 1, AirDate: now - 864000},
		{Season: 2, Episode: 1, AirDate: now - 3600},
		{Season: 2, Episode: 2, AirDate: now - 1800},
	}

	rec := h.do(http.MethodPost, "/api/library/monitors", `{
		"media_type": "show",
		"tmdb_id": 1399,
		"tvdb_id": 121361,
		"monitor_mode": "latest_season",
		"monitor_specials": true,
		"quality_profile": "hd-1080p",
		"search_now": true
	}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST show: %d %s", rec.Code, rec.Body)
	}

	// Initially 3 monitored episodes are queued and 0 are ready -> status=queued.
	getShow := func() (status string, epMonitored, relReady int) {
		t.Helper()
		r := h.do(http.MethodGet, "/api/library/monitors", "")
		if r.Code != http.StatusOK {
			t.Fatalf("GET monitors: %d %s", r.Code, r.Body)
		}
		var listResp struct {
			Items []struct {
				CatalogKey        int64  `json:"catalog_key"`
				Status            string `json:"status"`
				EpisodesMonitored int    `json:"episodes_monitored"`
				ReleasesReady     int    `json:"releases_ready"`
			} `json:"items"`
		}
		decode(t, r, &listResp)
		for _, item := range listResp.Items {
			if item.CatalogKey == showKey {
				return item.Status, item.EpisodesMonitored, item.ReleasesReady
			}
		}
		t.Fatalf("show %d not found in monitors list", showKey)
		return "", 0, 0
	}

	status, epMonitored, relReady := getShow()
	if status != "queued" || epMonitored != 3 || relReady != 0 {
		t.Fatalf("initial show status=%q monitored=%d ready=%d want queued/3/0", status, epMonitored, relReady)
	}

	// Attach one ready validated release (1 of 3 monitored episodes) alongside queued/decayed/failed items.
	// The show must immediately be marked "ready" while preserving exact episode coverage counts.
	if _, err := h.store.UpsertValidatedRelease(ctx, aiolib.ValidatedRelease{
		CatalogKey:     showKey,
		Season:         2,
		Episode:        1,
		ReleaseID:      "rel-s2e1",
		ReleaseTitle:   "Show.S02E01.1080p",
		Indexer:        "nzbgeek",
		QualityProfile: "hd-1080p",
		NZBBlobKey:     "blob:rel-s2e1",
		Status:         aiolib.ReleaseReady,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.UpsertValidatedRelease(ctx, aiolib.ValidatedRelease{
		CatalogKey:     showKey,
		Season:         2,
		Episode:        2,
		ReleaseID:      "rel-s2e2-decayed",
		ReleaseTitle:   "Show.S02E02.1080p",
		Indexer:        "nzbgeek",
		QualityProfile: "hd-1080p",
		NZBBlobKey:     "blob:rel-s2e2",
		Status:         aiolib.ReleaseDecayed,
	}); err != nil {
		t.Fatal(err)
	}

	status, epMonitored, relReady = getShow()
	if status != "ready" || epMonitored != 3 || relReady != 1 {
		t.Fatalf("partial ready show status=%q monitored=%d ready=%d want ready/3/1", status, epMonitored, relReady)
	}

	// Status filter ?status=ready must include the show; ?status=queued must not.
	rec = h.do(http.MethodGet, "/api/library/monitors?status=ready", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET monitors status=ready: %d %s", rec.Code, rec.Body)
	}
	var readyList struct {
		Total int `json:"total"`
	}
	decode(t, rec, &readyList)
	if readyList.Total != 1 {
		t.Fatalf("expected 1 show in status=ready, got %d", readyList.Total)
	}

	rec = h.do(http.MethodGet, "/api/library/monitors?status=queued", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET monitors status=queued: %d %s", rec.Code, rec.Body)
	}
	var queuedList struct {
		Total int `json:"total"`
	}
	decode(t, rec, &queuedList)
	if queuedList.Total != 0 {
		t.Fatalf("expected 0 shows in status=queued, got %d", queuedList.Total)
	}
}

func TestAIOLibReleaseBudgetDeferredOnConfigUpdateAndManualSearch(t *testing.T) {
	h := newAIOLibHarness(t, &stubIndexer{name: "nzbgeek", dailyCap: 500})
	ctx := context.Background()

	if _, err := h.store.UpsertMonitor(ctx, aiolib.Monitor{
		CatalogKey:  950,
		MediaType:   aiolib.MediaMovie,
		TMDBID:      950,
		MonitorMode: aiolib.ModeAll,
	}); err != nil {
		t.Fatal(err)
	}
	job, _, err := h.store.Enqueue(ctx, 950, 0, 0, aiolib.ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.ClaimNext(ctx); err != nil {
		t.Fatal(err)
	}
	future := h.clock.now().Add(8 * time.Hour).Unix()
	if err := h.store.Defer(ctx, job.ID, "indexer background budget exhausted (nzbgeek: aiolib daily cap)", future); err != nil {
		t.Fatal(err)
	}

	// 1. Manual search releases the budget-deferred job immediately.
	rec := h.do(http.MethodPost, "/api/library/monitors/950/search", "")
	if rec.Code != http.StatusAccepted {
		t.Fatalf("POST search status = %d body=%s", rec.Code, rec.Body.String())
	}
	got, err := h.store.GetQueueItem(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.NotBefore != 0 || got.LastError != "" {
		t.Fatalf("after manual search job = %+v, want not_before=0 and empty last_error", got)
	}

	// 2. Re-defer and update indexer config via PUT /api/config/indexers -> releases deferred job.
	if _, err := h.store.ClaimNext(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Defer(ctx, job.ID, "indexer background budget exhausted (nzbgeek: aiolib daily cap)", future); err != nil {
		t.Fatal(err)
	}
	rec = h.do(http.MethodPut, "/api/config/indexers", `[{"id":"ix-1","name":"nzbgeek","url":"https://api.nzbgeek.info","apiKey":"k","dailyLimit":2000,"enabled":true}]`)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/config/indexers status = %d body=%s", rec.Code, rec.Body.String())
	}
	got, err = h.store.GetQueueItem(ctx, job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.NotBefore != 0 || got.LastError != "" {
		t.Fatalf("after config update job = %+v, want not_before=0 and empty last_error", got)
	}
}

type stubStoredTitlesHelper struct {
	titles map[core.RatingKey]*core.Title
}

func (s stubStoredTitlesHelper) SearchTitles(context.Context, string, core.MediaType, int) ([]core.Title, error) {
	return nil, nil
}
func (s stubStoredTitlesHelper) Facets(context.Context, core.MediaType, string) ([]core.FacetValue, error) {
	return nil, nil
}
func (s stubStoredTitlesHelper) Lookup(context.Context, string, string, string) ([]core.LookupResult, error) {
	return nil, nil
}
func (s stubStoredTitlesHelper) TitleDetail(context.Context, core.RatingKey) (*core.Title, error) {
	return nil, core.ErrNotFound
}
func (s stubStoredTitlesHelper) StoredTitles(_ context.Context, keys []core.RatingKey) map[core.RatingKey]*core.Title {
	out := make(map[core.RatingKey]*core.Title, len(keys))
	for _, k := range keys {
		if t, ok := s.titles[k]; ok {
			out[k] = t
		}
	}
	return out
}

func TestAIOLibListMonitorsBatchEnrichment(t *testing.T) {
	clk := newAIOLibClock()
	aioStore, err := aiolib.NewStore(store.OpenTest(t), clk.now)
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := newStore(t, func(c *config.Config) {
		seededConfig(c)
		c.SetupComplete = true
	})

	movieKey := core.MovieKey(603)
	fallbackKey := core.MovieKey(999)
	showKey := core.ShowKey(1396)

	ctx := context.Background()
	if _, err := aioStore.UpsertMonitor(ctx, aiolib.Monitor{
		CatalogKey:     int64(movieKey),
		MediaType:      aiolib.MediaMovie,
		TMDBID:         603,
		QualityProfile: "4k",
		MonitorMode:    aiolib.ModeAll,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := aioStore.UpsertMonitor(ctx, aiolib.Monitor{
		CatalogKey:     int64(fallbackKey),
		MediaType:      aiolib.MediaMovie,
		TMDBID:         999,
		Title:          "Arr Fallback Movie",
		Year:           2024,
		QualityProfile: "hd",
		MonitorMode:    aiolib.ModeAll,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := aioStore.UpsertMonitor(ctx, aiolib.Monitor{
		CatalogKey:     int64(showKey),
		MediaType:      aiolib.MediaShow,
		TMDBID:         1396,
		QualityProfile: "hd",
		MonitorMode:    aiolib.ModeAll,
	}); err != nil {
		t.Fatal(err)
	}
	if err := aioStore.SetEpisodeMonitors(ctx, []aiolib.EpisodeMonitor{
		{CatalogKey: int64(showKey), Season: 1, Episode: 1, Monitored: true, AirDate: clk.now().Add(48 * time.Hour).Unix()},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := aioStore.UpsertValidatedRelease(ctx, aiolib.ValidatedRelease{
		CatalogKey:     int64(movieKey),
		ReleaseID:      "rel-matrix",
		ReleaseTitle:   "The.Matrix.1999.2160p.REMUX",
		Indexer:        "nzbgeek",
		QualityProfile: "4k",
		SizeBytes:      42_000_000_000,
		NZBBlobKey:     "blob:matrix",
		Status:         aiolib.ReleaseReady,
		CheckedAt:      clk.now().Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	handler := admin.NewHandler(admin.Deps{
		Config:       cfgStore,
		IsOwnerToken: storedOwner(cfgStore),
		CatalogHelper: stubStoredTitlesHelper{
			titles: map[core.RatingKey]*core.Title{
				movieKey: {
					Key:            movieKey,
					Type:           core.TypeMovie,
					Title:          "The Matrix",
					Year:           1999,
					PosterPath:     "/matrix.jpg",
					CollectionID:   2344,
					CollectionName: "The Matrix Collection",
					Status:         "Released",
					Released:       time.Date(1999, 3, 31, 0, 0, 0, 0, time.UTC),
				},
				showKey: {
					Key:        showKey,
					Type:       core.TypeShow,
					Title:      "Upcoming Show",
					Year:       2027,
					PosterPath: "/show.jpg",
					Status:     "Planned",
				},
			},
		},
		AIOLibrary: &admin.AIOLibraryDeps{
			Store: aioStore,
			Now:   clk.now,
		},
	})

	r := req(http.MethodGet, "/ether/api/library/monitors", "")
	r.Header.Set("Authorization", "Bearer "+ownerToken)
	rec := serve(handler, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/library/monitors = %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Items []struct {
			CatalogKey          int64  `json:"catalog_key"`
			Title               string `json:"title"`
			Year                int    `json:"year"`
			Poster              string `json:"poster"`
			CollectionName      string `json:"collection_name"`
			ReleaseDate         string `json:"release_date"`
			TitleStatus         string `json:"title_status"`
			PrimaryReleaseTitle string `json:"primary_release_title"`
			PrimaryQualityLabel string `json:"primary_quality_label"`
			TotalBytes          int64  `json:"total_bytes"`
			LastCheckedAt       int64  `json:"last_checked_at"`
			HasAiredEpisode     *bool  `json:"has_aired_episode"`
		} `json:"items"`
	}
	decode(t, rec, &out)
	if len(out.Items) != 3 {
		t.Fatalf("got %d items, want 3", len(out.Items))
	}
	byKey := make(map[int64]int)
	for i, it := range out.Items {
		byKey[it.CatalogKey] = i
	}
	mv := out.Items[byKey[int64(movieKey)]]
	if mv.Title != "The Matrix" || mv.Year != 1999 || !strings.Contains(mv.Poster, "/ether/api/image") || mv.CollectionName != "The Matrix Collection" {
		t.Fatalf("movie metadata mismatch: %+v", mv)
	}
	if mv.PrimaryReleaseTitle != "The.Matrix.1999.2160p.REMUX" || mv.PrimaryQualityLabel != "2160p" || mv.TotalBytes != 42_000_000_000 || mv.LastCheckedAt != clk.now().Unix() {
		t.Fatalf("movie release summary mismatch: %+v", mv)
	}
	fb := out.Items[byKey[int64(fallbackKey)]]
	if fb.Title != "Arr Fallback Movie" || fb.Year != 2024 {
		t.Fatalf("fallback metadata mismatch: %+v", fb)
	}
	sh := out.Items[byKey[int64(showKey)]]
	if sh.Title != "Upcoming Show" || sh.HasAiredEpisode == nil || *sh.HasAiredEpisode {
		t.Fatalf("show metadata mismatch: %+v", sh)
	}
}
