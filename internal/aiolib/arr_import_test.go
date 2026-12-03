package aiolib

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func newArrTestStore(t *testing.T, clk *time.Time) *Store {
	t.Helper()
	st, err := NewStore(store.OpenTest(t), func() time.Time { return *clk })
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestImportFromRadarrIdempotentAndDryRun(t *testing.T) {
	const secretKey = "radarr-super-secret-key-999"
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	st := newArrTestStore(t, &now)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/api/v3/movie" {
			http.NotFound(w, r)
			return
		}
		if r.URL.RawQuery != "" {
			t.Errorf("unexpected query string: %q", r.URL.RawQuery)
		}
		if got := r.Header.Get("X-Api-Key"); got != secretKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": 1, "title": "Fight Club", "year": 1999, "tmdbId": 550, "imdbId": "tt0137523", "monitored": true},
			{"id": 2, "title": "Unmonitored Film", "year": 2020, "tmdbId": 999, "monitored": false},
			{"id": 3, "title": "IMDb Only", "year": 2001, "tmdbId": 0, "imdbId": "tt0120737", "monitored": true},
			{"id": 4, "title": "No IDs", "year": 2022, "tmdbId": 0, "monitored": true},
			// Duplicate TMDB ID should be deduplicated cleanly.
			{"id": 5, "title": "Fight Club Dup", "year": 1999, "tmdbId": 550, "monitored": true},
		})
	}))
	defer srv.Close()

	resolver := func(_ context.Context, mediaType string, tvdbID int64, imdbID string) (int64, int64, bool, error) {
		if mediaType == MediaMovie && imdbID == "tt0120737" {
			return int64(core.MovieKey(120)), 120, true, nil
		}
		return 0, 0, false, nil
	}

	ctx := context.Background()
	req := ArrImportRequest{
		Type:           ArrTypeRadarr,
		URL:            srv.URL + "/",
		APIKey:         secretKey,
		QualityProfile: "4k-hdr",
		QueueSearch:    true,
		DryRun:         true,
	}
	opts := ArrImportOptions{HTTPClient: srv.Client(), IDResolver: resolver}

	// 1. Dry-run previews without writing to the store.
	preview, err := ImportFromArr(ctx, st, req, opts)
	if err != nil {
		t.Fatalf("dry-run import: %v", err)
	}
	if !preview.DryRun || preview.Fetched != 5 || preview.Imported != 2 || preview.Created != 2 || preview.Updated != 0 {
		t.Fatalf("unexpected dry-run summary: %+v", preview)
	}
	if preview.SkippedUnmonitored != 1 || preview.SkippedMissingID != 1 || preview.Queued != 0 {
		t.Fatalf("unexpected dry-run skip/queue counts: %+v", preview)
	}
	if len(preview.Warnings) != 1 || !strings.Contains(preview.Warnings[0], "No IDs") {
		t.Fatalf("unexpected warnings: %v", preview.Warnings)
	}
	if mons, err := st.ListMonitors(ctx, MonitorFilter{}); err != nil || len(mons) != 0 {
		t.Fatalf("dry-run mutated monitors: %v (err=%v)", mons, err)
	}
	if q, err := st.ListQueue(ctx, ""); err != nil || len(q) != 0 {
		t.Fatalf("dry-run mutated queue: %v (err=%v)", q, err)
	}

	// 2. Real import writes monitors and enqueues validation jobs.
	req.DryRun = false
	first, err := ImportFromArr(ctx, st, req, opts)
	if err != nil {
		t.Fatalf("first import: %v", err)
	}
	if first.DryRun || first.Imported != 2 || first.Created != 2 || first.Updated != 0 || first.Queued != 2 {
		t.Fatalf("unexpected first import result: %+v", first)
	}
	fcKey := int64(core.MovieKey(550))
	m1, err := st.GetMonitor(ctx, fcKey)
	if err != nil {
		t.Fatalf("get fight club monitor: %v", err)
	}
	if m1.MediaType != MediaMovie || m1.TMDBID != 550 || m1.QualityProfile != "4k-hdr" || m1.MonitorMode != ModeAll {
		t.Fatalf("unexpected monitor row: %+v", m1)
	}
	lotrKey := int64(core.MovieKey(120))
	m2, err := st.GetMonitor(ctx, lotrKey)
	if err != nil || m2.TMDBID != 120 {
		t.Fatalf("get resolved imdb movie monitor: %+v err=%v", m2, err)
	}
	q1, err := st.ListQueue(ctx, QueueQueued)
	if err != nil || len(q1) != 2 {
		t.Fatalf("queue after first import: len=%d err=%v", len(q1), err)
	}

	// 3. Second import is idempotent: preserves AddedAt, creates no duplicate monitors or queue items.
	now = now.Add(2 * time.Hour)
	second, err := ImportFromArr(ctx, st, req, opts)
	if err != nil {
		t.Fatalf("second import: %v", err)
	}
	if second.Imported != 2 || second.Created != 0 || second.Updated != 2 || second.Queued != 0 {
		t.Fatalf("expected idempotent second import, got: %+v", second)
	}
	m1After, err := st.GetMonitor(ctx, fcKey)
	if err != nil {
		t.Fatal(err)
	}
	if m1After.AddedAt != m1.AddedAt {
		t.Fatalf("AddedAt changed on re-import: %d -> %d", m1.AddedAt, m1After.AddedAt)
	}
	if m1After.UpdatedAt <= m1.UpdatedAt {
		t.Fatalf("UpdatedAt did not advance on re-import: %d -> %d", m1.UpdatedAt, m1After.UpdatedAt)
	}
	if mons, err := st.ListMonitors(ctx, MonitorFilter{}); err != nil || len(mons) != 2 {
		t.Fatalf("monitor count after re-import = %d, want 2 (err=%v)", len(mons), err)
	}
	if q2, err := st.ListQueue(ctx, QueueQueued); err != nil || len(q2) != 2 {
		t.Fatalf("queue count after re-import = %d, want 2 (err=%v)", len(q2), err)
	}
	if hits.Load() != 3 {
		t.Fatalf("expected 3 HTTP calls to Radarr, got %d", hits.Load())
	}
}

func TestImportFromSonarrSeriesAndEpisodesIdempotent(t *testing.T) {
	const secretKey = "sonarr-super-secret-key-42"
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	st := newArrTestStore(t, &now)

	var ep2Monitored atomic.Bool
	ep2Monitored.Store(false)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-Api-Key"); got != secretKey {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/series":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":        10,
					"title":     "Breaking Bad",
					"year":      2008,
					"tmdbId":    1396,
					"tvdbId":    81189,
					"monitored": true,
					"seasons": []map[string]any{
						{"seasonNumber": 0, "monitored": true},
						{"seasonNumber": 1, "monitored": true},
					},
				},
				{
					"id":        20,
					"title":     "TVDB Only Show",
					"year":      2015,
					"tmdbId":    0,
					"tvdbId":    281662,
					"monitored": true,
					"seasons": []map[string]any{
						{"seasonNumber": 1, "monitored": true},
					},
				},
				{
					"id":        30,
					"title":     "Unmonitored Show",
					"year":      2019,
					"tmdbId":    7777,
					"tvdbId":    99999,
					"monitored": false,
				},
				{
					"id":        40,
					"title":     "Unresolvable Show",
					"year":      2021,
					"tmdbId":    0,
					"tvdbId":    555555,
					"monitored": true,
				},
			})
		case "/api/v3/episode":
			switch r.URL.Query().Get("seriesId") {
			case "10":
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": 100, "seriesId": 10, "seasonNumber": 0, "episodeNumber": 1, "airDate": "2009-02-17", "monitored": true},
					{"id": 101, "seriesId": 10, "seasonNumber": 1, "episodeNumber": 1, "airDateUtc": "2008-01-21T02:00:00Z", "monitored": true},
					{"id": 102, "seriesId": 10, "seasonNumber": 1, "episodeNumber": 2, "airDateUtc": "2008-01-28T02:00:00Z", "monitored": ep2Monitored.Load()},
					// Invalid episode number should be ignored.
					{"id": 103, "seriesId": 10, "seasonNumber": 1, "episodeNumber": 0, "monitored": true},
				})
			case "20":
				// Empty episode list should still queue a show-level job when queue_search=true.
				_ = json.NewEncoder(w).Encode([]map[string]any{})
			case "30":
				t.Errorf("unmonitored series episodes should not be fetched")
				http.Error(w, "unexpected", http.StatusBadRequest)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	resolver := func(_ context.Context, mediaType string, tvdbID int64, _ string) (int64, int64, bool, error) {
		if mediaType == MediaShow && tvdbID == 281662 {
			return int64(core.ShowKey(60059)), 60059, true, nil
		}
		return 0, 0, false, nil
	}

	ctx := context.Background()
	req := ArrImportRequest{
		Type:           ArrTypeSonarr,
		URL:            srv.URL,
		APIKey:         secretKey,
		QualityProfile: "hd-1080p",
		QueueSearch:    true,
	}
	opts := ArrImportOptions{HTTPClient: srv.Client(), IDResolver: resolver}

	res, err := ImportFromArr(ctx, st, req, opts)
	if err != nil {
		t.Fatalf("sonarr import: %v", err)
	}
	if res.Fetched != 4 || res.Imported != 2 || res.Created != 2 || res.Updated != 0 {
		t.Fatalf("unexpected sonarr summary: %+v", res)
	}
	if res.SkippedUnmonitored != 1 || res.SkippedMissingID != 1 {
		t.Fatalf("unexpected sonarr skips: %+v", res)
	}
	if res.EpisodesImported != 3 || res.EpisodesMonitored != 2 {
		t.Fatalf("unexpected episode counts: %+v", res)
	}
	// 2 monitored episodes for Breaking Bad + 1 show-level job for TVDB Only Show (no episodes).
	if res.Queued != 3 {
		t.Fatalf("expected 3 queued jobs, got %d", res.Queued)
	}

	bbKey := int64(core.ShowKey(1396))
	bb, err := st.GetMonitor(ctx, bbKey)
	if err != nil {
		t.Fatalf("get Breaking Bad monitor: %v", err)
	}
	if bb.MediaType != MediaShow || bb.TMDBID != 1396 || bb.TVDBID != 81189 || !bb.MonitorSpecials || bb.QualityProfile != "hd-1080p" {
		t.Fatalf("unexpected Breaking Bad monitor: %+v", bb)
	}
	eps, err := st.ListEpisodeMonitors(ctx, bbKey, false)
	if err != nil || len(eps) != 3 {
		t.Fatalf("episode monitors: %+v err=%v", eps, err)
	}
	if eps[0].Season != 0 || eps[0].Episode != 1 || !eps[0].Monitored || eps[0].AirDate == 0 {
		t.Fatalf("unexpected special episode: %+v", eps[0])
	}
	if eps[1].Season != 1 || eps[1].Episode != 1 || !eps[1].Monitored || eps[1].AirDate == 0 {
		t.Fatalf("unexpected S01E01: %+v", eps[1])
	}
	if eps[2].Season != 1 || eps[2].Episode != 2 || eps[2].Monitored {
		t.Fatalf("unexpected S01E02: %+v", eps[2])
	}

	// Re-run after S01E02 becomes monitored in Sonarr: updates S01E02 and queues only the newly monitored episode.
	ep2Monitored.Store(true)
	res2, err := ImportFromArr(ctx, st, req, opts)
	if err != nil {
		t.Fatalf("second sonarr import: %v", err)
	}
	if res2.Created != 0 || res2.Updated != 2 || res2.EpisodesMonitored != 3 || res2.Queued != 1 {
		t.Fatalf("unexpected second sonarr import: %+v", res2)
	}
	eps2, err := st.ListEpisodeMonitors(ctx, bbKey, true)
	if err != nil || len(eps2) != 3 {
		t.Fatalf("monitored episodes after update: %+v err=%v", eps2, err)
	}
}

func TestImportFromArrValidationAndSecretHygiene(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	st := newArrTestStore(t, &now)
	ctx := context.Background()
	const secret = "NEVER-LEAK-THIS-API-KEY-777"

	cases := []struct {
		name string
		req  ArrImportRequest
	}{
		{"invalid type", ArrImportRequest{Type: "lidarr", URL: "http://radarr.lan:7878", APIKey: secret}},
		{"empty url", ArrImportRequest{Type: "radarr", URL: "", APIKey: secret}},
		{"ftp url", ArrImportRequest{Type: "radarr", URL: "ftp://radarr.lan:7878", APIKey: secret}},
		{"url with userinfo", ArrImportRequest{Type: "radarr", URL: "http://user:pass@radarr.lan:7878", APIKey: secret}},
		{"url with query", ArrImportRequest{Type: "radarr", URL: "http://radarr.lan:7878?apikey=x", APIKey: secret}},
		{"url with fragment", ArrImportRequest{Type: "radarr", URL: "http://radarr.lan:7878#frag", APIKey: secret}},
		{"missing api key", ArrImportRequest{Type: "sonarr", URL: "http://sonarr.lan:8989", APIKey: "   "}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ImportFromArr(ctx, st, tc.req, ArrImportOptions{})
			if !errors.Is(err, ErrArrInvalidRequest) {
				t.Fatalf("got err=%v, want ErrArrInvalidRequest", err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked secret: %v", err)
			}
		})
	}

	// 401 unauthorized must return ErrArrUnauthorized and never leak secret.
	unauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid key "+r.Header.Get("X-Api-Key"), http.StatusUnauthorized)
	}))
	defer unauthSrv.Close()
	_, err := ImportFromArr(ctx, st, ArrImportRequest{
		Type:   ArrTypeRadarr,
		URL:    unauthSrv.URL,
		APIKey: secret,
	}, ArrImportOptions{HTTPClient: unauthSrv.Client()})
	if !errors.Is(err, ErrArrUnauthorized) {
		t.Fatalf("got err=%v, want ErrArrUnauthorized", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("unauthorized error leaked secret: %v", err)
	}

	// 500 server error must return ErrArrUnreachable and never leak secret.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom "+r.Header.Get("X-Api-Key"), http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	_, err = ImportFromArr(ctx, st, ArrImportRequest{
		Type:   ArrTypeSonarr,
		URL:    errSrv.URL,
		APIKey: secret,
	}, ArrImportOptions{HTTPClient: errSrv.Client()})
	if !errors.Is(err, ErrArrUnreachable) {
		t.Fatalf("got err=%v, want ErrArrUnreachable", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("500 error leaked secret: %v", err)
	}
}

func TestImportFromArrStripsAPIKeyOnCrossOriginRedirect(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	st := newArrTestStore(t, &now)
	const secret = "cross-origin-secret-key"

	var leakedKey string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leakedKey = r.Header.Get("X-Api-Key")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte("[]"))
	}))
	defer other.Close()

	orig := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/api/v3/movie", http.StatusFound)
	}))
	defer orig.Close()

	_, err := ImportFromArr(context.Background(), st, ArrImportRequest{
		Type:   ArrTypeRadarr,
		URL:    orig.URL,
		APIKey: secret,
	}, ArrImportOptions{})
	if err != nil {
		t.Fatalf("import across redirect: %v", err)
	}
	if leakedKey != "" {
		t.Fatalf("X-Api-Key leaked to cross-origin redirect target: %q", leakedKey)
	}
}

func TestImportFromArrStructuredLoggingNoSecretLeak(t *testing.T) {
	const secret = "super-secret-arr-key-do-not-log"
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	st := newArrTestStore(t, &now)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":1,"title":"Dune","year":2021,"tmdbId":438631,"monitored":true}]`))
	}))
	defer srv.Close()

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))

	_, err := ImportFromArr(context.Background(), st, ArrImportRequest{
		Type:   ArrTypeRadarr,
		URL:    srv.URL,
		APIKey: secret,
	}, ArrImportOptions{
		HTTPClient: srv.Client(),
		Logger:     logger,
	})
	if err != nil {
		t.Fatalf("ImportFromArr: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "aiolib: arr import started") {
		t.Fatalf("expected start log, got: %s", out)
	}
	if !strings.Contains(out, "aiolib: arr import completed") {
		t.Fatalf("expected completed log, got: %s", out)
	}
	if strings.Contains(out, secret) {
		t.Fatalf("API key leaked into structured logs: %s", out)
	}
}

func TestImportFromRadarrSkipsReadyRecentlyFailedAndUnreleased(t *testing.T) {
	const secretKey = "radarr-key"
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	st := newArrTestStore(t, &now)

	var available atomic.Bool
	available.Store(false)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/movie" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": 1, "title": "Already Ready", "year": 2020, "tmdbId": 1001, "monitored": true, "isAvailable": true},
			{"id": 2, "title": "Recently Failed", "year": 2021, "tmdbId": 1002, "monitored": true, "isAvailable": true},
			{"id": 3, "title": "Decayed Release", "year": 2022, "tmdbId": 1003, "monitored": true, "isAvailable": true},
			{"id": 4, "title": "Not Available Yet", "year": 2026, "tmdbId": 1004, "monitored": true, "isAvailable": available.Load()},
			{"id": 5, "title": "Announced Only", "year": 2026, "tmdbId": 1005, "monitored": true, "status": "announced"},
			{"id": 6, "title": "Future Digital", "year": 2026, "tmdbId": 1006, "monitored": true, "digitalRelease": "2027-02-01T00:00:00Z"},
		})
	}))
	defer srv.Close()

	ctx := context.Background()
	readyKey := int64(core.MovieKey(1001))
	failedKey := int64(core.MovieKey(1002))
	decayedKey := int64(core.MovieKey(1003))
	unavailKey := int64(core.MovieKey(1004))

	// Movie 1001 already has a ready release stored under the worker's default profile,
	// while the Arr sync request uses an empty QualityProfile ("").
	if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey:     readyKey,
		ReleaseID:      "rel-ready",
		ReleaseTitle:   "Already.Ready.2020.2160p",
		Indexer:        "idx",
		QualityProfile: "4k-hdr",
		NZBBlobKey:     "blob:ready",
		Status:         ReleaseReady,
	}); err != nil {
		t.Fatalf("upsert ready release: %v", err)
	}

	// Movie 1002 failed an initial validation job 1 hour ago.
	job, _, err := st.Enqueue(ctx, failedKey, 0, 0, ReasonInitial, 0)
	if err != nil {
		t.Fatalf("enqueue failed movie: %v", err)
	}
	if _, err := st.ClaimNext(ctx); err != nil {
		t.Fatalf("claim failed movie: %v", err)
	}
	if err := st.Fail(ctx, job.ID, "no releases found", 0, 1); err != nil {
		t.Fatalf("fail movie job: %v", err)
	}

	// Movie 1003 has a decayed release and should be re-queued.
	if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey:     decayedKey,
		ReleaseID:      "rel-decayed",
		ReleaseTitle:   "Decayed.Release.2022.1080p",
		Indexer:        "idx",
		QualityProfile: "4k-hdr",
		NZBBlobKey:     "blob:decayed",
		Status:         ReleaseDecayed,
	}); err != nil {
		t.Fatalf("upsert decayed release: %v", err)
	}

	now = now.Add(time.Hour)
	req := ArrImportRequest{
		Type:        ArrTypeRadarr,
		URL:         srv.URL,
		APIKey:      secretKey,
		QueueSearch: true,
	}
	opts := ArrImportOptions{HTTPClient: srv.Client()}

	res, err := ImportFromArr(ctx, st, req, opts)
	if err != nil {
		t.Fatalf("import radarr: %v", err)
	}
	// All 6 monitored movies are imported into library_monitors,
	// but only movie 1003 (decayed) should be enqueued.
	if res.Imported != 6 || res.Queued != 1 {
		t.Fatalf("first sync: imported=%d queued=%d, want imported=6 queued=1", res.Imported, res.Queued)
	}
	if _, err := st.GetMonitor(ctx, unavailKey); err != nil {
		t.Fatalf("unreleased movie should still be monitored: %v", err)
	}
	queued, err := st.ListQueue(ctx, QueueQueued)
	if err != nil || len(queued) != 1 || queued[0].CatalogKey != decayedKey {
		t.Fatalf("unexpected queued jobs: %+v err=%v", queued, err)
	}

	// Mark movie 1004 available and advance clock past the 24h failure cooldown.
	// Movie 1001 (ready) must still be skipped; 1002 (cooldown expired) and 1004 (now available) should enqueue.
	available.Store(true)
	now = now.Add(25 * time.Hour)
	res2, err := ImportFromArr(ctx, st, req, opts)
	if err != nil {
		t.Fatalf("second import radarr: %v", err)
	}
	if res2.Queued != 2 {
		t.Fatalf("second sync: queued=%d, want 2 (1002 after cooldown + 1004 now available)", res2.Queued)
	}
	allQueued, err := st.ListQueue(ctx, QueueQueued)
	if err != nil {
		t.Fatalf("list queued: %v", err)
	}
	for _, q := range allQueued {
		if q.CatalogKey == readyKey {
			t.Fatalf("already-ready movie was unexpectedly queued: %+v", q)
		}
	}
}

func TestImportFromSonarrSkipsReadyRecentlyFailedAndUnaired(t *testing.T) {
	const secretKey = "sonarr-key"
	now := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	st := newArrTestStore(t, &now)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/series":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id": 10, "title": "Test Show", "year": 2026, "tmdbId": 2001, "tvdbId": 3001, "monitored": true,
					"seasons": []map[string]any{{"seasonNumber": 1, "monitored": true}},
				},
			})
		case "/api/v3/episode":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 1, "seriesId": 10, "seasonNumber": 1, "episodeNumber": 1, "airDateUtc": "2026-11-01T00:00:00Z", "monitored": true},
				{"id": 2, "seriesId": 10, "seasonNumber": 1, "episodeNumber": 2, "airDateUtc": "2026-11-08T00:00:00Z", "monitored": true},
				{"id": 3, "seriesId": 10, "seasonNumber": 1, "episodeNumber": 3, "airDateUtc": "2026-11-15T00:00:00Z", "monitored": true},
				{"id": 4, "seriesId": 10, "seasonNumber": 1, "episodeNumber": 4, "airDateUtc": "2026-12-10T00:00:00Z", "monitored": true},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	showKey := int64(core.ShowKey(2001))

	// S01E01 already has a ready release.
	if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey:     showKey,
		Season:         1,
		Episode:        1,
		ReleaseID:      "ep1-ready",
		ReleaseTitle:   "Test.Show.S01E01.1080p",
		Indexer:        "idx",
		QualityProfile: "hd-1080p",
		NZBBlobKey:     "blob:ep1",
		Status:         ReleaseReady,
	}); err != nil {
		t.Fatalf("upsert ready episode: %v", err)
	}

	// S01E02 failed an initial validation job 1 hour ago.
	job, _, err := st.Enqueue(ctx, showKey, 1, 2, ReasonInitial, 0)
	if err != nil {
		t.Fatalf("enqueue ep2: %v", err)
	}
	if _, err := st.ClaimNext(ctx); err != nil {
		t.Fatalf("claim ep2: %v", err)
	}
	if err := st.Fail(ctx, job.ID, "no eligible candidates after ranking", 0, 1); err != nil {
		t.Fatalf("fail ep2: %v", err)
	}

	now = now.Add(time.Hour)
	req := ArrImportRequest{
		Type:           ArrTypeSonarr,
		URL:            srv.URL,
		APIKey:         secretKey,
		QualityProfile: "hd-1080p",
		QueueSearch:    true,
	}
	opts := ArrImportOptions{HTTPClient: srv.Client()}

	// First sync: only S01E03 (aired, not ready, not recently failed) should be queued.
	// S01E04 is unaired (2026-12-10) so it is monitored but not queued yet.
	res, err := ImportFromArr(ctx, st, req, opts)
	if err != nil {
		t.Fatalf("first import sonarr: %v", err)
	}
	if res.EpisodesImported != 4 || res.EpisodesMonitored != 4 || res.Queued != 1 {
		t.Fatalf("first sync: %+v, want EpisodesImported=4 EpisodesMonitored=4 Queued=1", res)
	}
	queued, err := st.ListQueue(ctx, QueueQueued)
	if err != nil || len(queued) != 1 || queued[0].Season != 1 || queued[0].Episode != 3 {
		t.Fatalf("unexpected queued episodes: %+v err=%v", queued, err)
	}

	// Advance clock past S01E04's air date (and past the 24h failure cooldown on S01E02).
	// S01E01 (ready) and S01E03 (still queued) must NOT be re-queued; S01E02 and S01E04 should enqueue.
	now = time.Date(2026, 12, 11, 0, 0, 0, 0, time.UTC)
	res2, err := ImportFromArr(ctx, st, req, opts)
	if err != nil {
		t.Fatalf("second import sonarr: %v", err)
	}
	if res2.Queued != 2 {
		t.Fatalf("second sync: queued=%d, want 2 (S01E02 after cooldown + S01E04 now aired)", res2.Queued)
	}
}
