package admin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func newArrAdminHarness(t *testing.T, arrClient *http.Client, resolver aiolib.ArrIDResolver) (*admin.Handler, *aiolib.Store, *bytes.Buffer) {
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
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := admin.NewHandler(admin.Deps{
		Config:       cfgStore,
		IsOwnerToken: storedOwner(cfgStore),
		Logger:       logger,
		AIOLibrary: &admin.AIOLibraryDeps{
			Store:         aioStore,
			Now:           clk.now,
			ArrHTTPClient: arrClient,
			ArrIDResolver: resolver,
		},
	})
	return h, aioStore, &logs
}

func doArrImport(h *admin.Handler, body string) *httptest.ResponseRecorder {
	r := req(http.MethodPost, "/ether/api/library/import/arr", body)
	r.Header.Set("Authorization", "Bearer "+ownerToken)
	return serve(h, r)
}

func TestAIOLibImportArrAuthAndMutationGuards(t *testing.T) {
	h, _, _ := newArrAdminHarness(t, nil, nil)
	body := `{"type":"radarr","url":"http://radarr.test:7878","api_key":"secret"}`

	// Unauthenticated -> 401.
	r := req(http.MethodPost, "/ether/api/library/import/arr", body)
	if rec := serve(h, r); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", rec.Code)
	}

	// Missing X-Ether-Request -> 403.
	r = httptest.NewRequest(http.MethodPost, "/ether/api/library/import/arr", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+ownerToken)
	r.Header.Set("Content-Type", "application/json")
	if rec := serve(h, r); rec.Code != http.StatusForbidden {
		t.Fatalf("missing CSRF header status = %d, want 403", rec.Code)
	}

	// Non-JSON content-type -> 403.
	r = httptest.NewRequest(http.MethodPost, "/ether/api/library/import/arr", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+ownerToken)
	r.Header.Set("X-Ether-Request", "1")
	r.Header.Set("Content-Type", "text/plain")
	if rec := serve(h, r); rec.Code != http.StatusForbidden {
		t.Fatalf("non-JSON content-type status = %d, want 403", rec.Code)
	}
}

func TestAIOLibImportArrValidationErrors(t *testing.T) {
	h, _, _ := newArrAdminHarness(t, nil, nil)

	cases := []struct {
		name string
		body string
	}{
		{"invalid type", `{"type":"lidarr","url":"http://radarr.test:7878","api_key":"k"}`},
		{"bad url", `{"type":"radarr","url":"ftp://radarr.test","api_key":"k"}`},
		{"missing api key", `{"type":"sonarr","url":"http://sonarr.test:8989","api_key":""}`},
		{"unknown field", `{"type":"radarr","url":"http://radarr.test:7878","api_key":"k","extra":true}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := doArrImport(h, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d body=%s, want 400", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestAIOLibImportArrRadarrAndSonarrEndpoints(t *testing.T) {
	const radarrSecret = "radarr-top-secret-api-key"
	const sonarrSecret = "sonarr-top-secret-api-key"

	radarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != radarrSecret {
			http.Error(w, "nope", http.StatusUnauthorized)
			return
		}
		if r.URL.Path != "/api/v3/movie" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode([]map[string]any{
			{"id": 1, "title": "Dune", "year": 2021, "tmdbId": 438631, "monitored": true},
			{"id": 2, "title": "Unmonitored", "year": 2010, "tmdbId": 123, "monitored": false},
		})
	}))
	defer radarr.Close()

	sonarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != sonarrSecret {
			http.Error(w, "nope", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v3/series":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 7, "title": "Andor", "year": 2022, "tmdbId": 0, "tvdbId": 393189, "monitored": true},
			})
		case "/api/v3/episode":
			if r.URL.Query().Get("seriesId") == "7" {
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": 701, "seriesId": 7, "seasonNumber": 1, "episodeNumber": 1, "airDateUtc": "2022-09-21T07:00:00Z", "monitored": true},
					{"id": 702, "seriesId": 7, "seasonNumber": 1, "episodeNumber": 2, "airDateUtc": "2022-09-21T07:00:00Z", "monitored": false},
				})
				return
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	defer sonarr.Close()

	resolver := func(_ context.Context, mediaType string, tvdbID int64, _ string) (int64, int64, bool, error) {
		if mediaType == aiolib.MediaShow && tvdbID == 393189 {
			return int64(core.ShowKey(83867)), 83867, true, nil
		}
		return 0, 0, false, nil
	}

	h, aioStore, logs := newArrAdminHarness(t, radarr.Client(), resolver)
	ctx := context.Background()

	// Radarr import with queue_search=true.
	radarrReq, _ := json.Marshal(map[string]any{
		"type":            "radarr",
		"url":             radarr.URL,
		"api_key":         radarrSecret,
		"quality_profile": "4k",
		"queue_search":    true,
	})
	rec := doArrImport(h, string(radarrReq))
	if rec.Code != http.StatusOK {
		t.Fatalf("radarr import status = %d body=%s", rec.Code, rec.Body.String())
	}
	var radarrRes aiolib.ArrImportResult
	if err := json.Unmarshal(rec.Body.Bytes(), &radarrRes); err != nil {
		t.Fatalf("decode radarr response: %v", err)
	}
	if radarrRes.Imported != 1 || radarrRes.Created != 1 || radarrRes.Queued != 1 || radarrRes.SkippedUnmonitored != 1 {
		t.Fatalf("unexpected radarr response: %+v", radarrRes)
	}

	// Sonarr import with TVDB -> TMDB resolver and queue_search=true.
	sonarrReq, _ := json.Marshal(map[string]any{
		"type":            "sonarr",
		"url":             sonarr.URL,
		"api_key":         sonarrSecret,
		"quality_profile": "hd-1080p",
		"queue_search":    true,
	})
	rec = doArrImport(h, string(sonarrReq))
	if rec.Code != http.StatusOK {
		t.Fatalf("sonarr import status = %d body=%s", rec.Code, rec.Body.String())
	}
	var sonarrRes aiolib.ArrImportResult
	if err := json.Unmarshal(rec.Body.Bytes(), &sonarrRes); err != nil {
		t.Fatalf("decode sonarr response: %v", err)
	}
	if sonarrRes.Imported != 1 || sonarrRes.Created != 1 || sonarrRes.EpisodesImported != 2 || sonarrRes.EpisodesMonitored != 1 || sonarrRes.Queued != 1 {
		t.Fatalf("unexpected sonarr response: %+v", sonarrRes)
	}

	// Verify DB rows.
	andorKey := int64(core.ShowKey(83867))
	mon, err := aioStore.GetMonitor(ctx, andorKey)
	if err != nil || mon.TVDBID != 393189 || mon.QualityProfile != "hd-1080p" {
		t.Fatalf("unexpected Andor monitor: %+v err=%v", mon, err)
	}
	eps, err := aioStore.ListEpisodeMonitors(ctx, andorKey, false)
	if err != nil || len(eps) != 2 || !eps[0].Monitored || eps[1].Monitored {
		t.Fatalf("unexpected Andor episodes: %+v err=%v", eps, err)
	}

	// Wrong API key returns 502 and never leaks the secret in response or logs.
	const badSecret = "wrong-secret-key-must-never-appear"
	badReq, _ := json.Marshal(map[string]any{
		"type":    "radarr",
		"url":     radarr.URL,
		"api_key": badSecret,
	})
	rec = doArrImport(h, string(badReq))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("unauthorized arr status = %d body=%s, want 502", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), badSecret) {
		t.Fatalf("response body leaked api key: %s", rec.Body.String())
	}
	if strings.Contains(logs.String(), badSecret) || strings.Contains(logs.String(), radarrSecret) || strings.Contains(logs.String(), sonarrSecret) {
		t.Fatalf("logs leaked api key: %s", logs.String())
	}
}

func TestAIOLibArrSyncEndpoints(t *testing.T) {
	const radarrSecret = "env-radarr-secret-xyz"
	radarr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != radarrSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/api/v3/movie" {
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"title": "Arrival", "year": 2016, "tmdbId": 329865, "monitored": true},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer radarr.Close()

	t.Setenv("ETHER_RADARR_URL", radarr.URL)
	t.Setenv("ETHER_RADARR_API_KEY", radarrSecret)

	clk := newAIOLibClock()
	aioStore, err := aiolib.NewStore(store.OpenTest(t), clk.now)
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := newStore(t, func(c *config.Config) {
		seededConfig(c)
		c.SetupComplete = true
	})
	sched, err := aiolib.NewArrSyncScheduler(aiolib.ArrSyncDeps{
		Store:      aioStore,
		Sources:    func() []aiolib.ArrSyncSourceConfig { return nil },
		HTTPClient: radarr.Client(),
	}, aiolib.ArrSyncOptions{Now: clk.now})
	if err != nil {
		t.Fatalf("NewArrSyncScheduler: %v", err)
	}

	h := admin.NewHandler(admin.Deps{
		Config:       cfgStore,
		IsOwnerToken: storedOwner(cfgStore),
		AIOLibrary: &admin.AIOLibraryDeps{
			Store:         aioStore,
			Now:           clk.now,
			ArrHTTPClient: radarr.Client(),
			ArrSync:       sched,
		},
	})

	doAuthed := func(method, path string) *httptest.ResponseRecorder {
		r := req(method, path, "")
		r.Header.Set("Authorization", "Bearer "+ownerToken)
		return serve(h, r)
	}

	// GET /ether/api/library/arr/sync returns env-radarr with envManaged=true.
	rec := doAuthed(http.MethodGet, "/ether/api/library/arr/sync")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /ether/api/library/arr/sync status = %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), radarrSecret) {
		t.Fatalf("GET /ether/api/library/arr/sync leaked secret")
	}
	var listResp struct {
		Sources []struct {
			ID         string `json:"id"`
			Type       string `json:"type"`
			URL        string `json:"url"`
			EnvManaged bool   `json:"envManaged"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(listResp.Sources) != 1 || listResp.Sources[0].ID != "env-radarr" || !listResp.Sources[0].EnvManaged {
		t.Fatalf("unexpected sources: %+v", listResp.Sources)
	}

	// POST /ether/api/library/arr/sync/env-radarr/test succeeds.
	rec = doAuthed(http.MethodPost, "/ether/api/library/arr/sync/env-radarr/test")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST test status = %d body=%s", rec.Code, rec.Body.String())
	}
	var testResp struct {
		OK      bool `json:"ok"`
		Fetched int  `json:"fetched"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &testResp); err != nil {
		t.Fatalf("decode test: %v", err)
	}
	if !testResp.OK || testResp.Fetched != 1 {
		t.Fatalf("unexpected test response: %+v", testResp)
	}

	// POST /ether/api/library/arr/sync/env-radarr/run syncs and updates status.
	rec = doAuthed(http.MethodPost, "/ether/api/library/arr/sync/env-radarr/run")
	if rec.Code != http.StatusOK {
		t.Fatalf("POST run status = %d body=%s", rec.Code, rec.Body.String())
	}
	var runResp struct {
		Result aiolib.ArrImportResult      `json:"result"`
		Status *aiolib.ArrSyncSourceStatus `json:"status"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &runResp); err != nil {
		t.Fatalf("decode run: %v", err)
	}
	if runResp.Result.Imported != 1 || runResp.Status == nil || runResp.Status.LastImported != 1 {
		t.Fatalf("unexpected run response: %+v", runResp)
	}

	// Unknown ID returns 404.
	rec = doAuthed(http.MethodPost, "/ether/api/library/arr/sync/nonexistent/test")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown id status = %d, want 404", rec.Code)
	}
}
