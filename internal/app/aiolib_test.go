package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestAIOLibStartupWiring(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()

	if a.aiolibStore == nil {
		t.Fatal("aiolibStore not constructed")
	}
	if a.aiolibNZBStore == nil {
		t.Fatal("aiolibNZBStore not constructed")
	}
	if a.aiolibProbeCacher == nil {
		t.Fatal("aiolibProbeCacher not constructed")
	}
	if a.aiolibLibrary == nil {
		t.Fatal("aiolibLibrary not constructed")
	}
	if a.aiolibLibrary.Store != a.aiolibStore || a.aiolibLibrary.Load == nil || a.aiolibLibrary.ProbeBlobs == nil {
		t.Fatalf("aiolibLibrary incomplete: %+v", a.aiolibLibrary)
	}
	if a.aiolibValidator == nil {
		t.Fatal("aiolibValidator not constructed")
	}
	if got := a.aiolibValidator.MaxSampleArticles(); got != aiolib.DefaultMaxSampleArticles {
		t.Fatalf("aiolibValidator MaxSampleArticles = %d, want %d", got, aiolib.DefaultMaxSampleArticles)
	}
	if a.aiolibQueue == nil {
		t.Fatal("aiolibQueue not constructed")
	}
	if a.aiolibRecheck == nil {
		t.Fatal("aiolibRecheck not constructed")
	}
	if a.aiolibRSS == nil {
		t.Fatal("aiolibRSS not constructed")
	}

	adminDeps := a.aiolibAdminDeps()
	if adminDeps == nil {
		t.Fatal("aiolibAdminDeps returned nil")
	}
	if adminDeps.Store == nil || adminDeps.Worker == nil || adminDeps.Indexers == nil ||
		adminDeps.Validator == nil || adminDeps.NZBStore == nil || adminDeps.NZBReader == nil ||
		adminDeps.Blocklist == nil || adminDeps.Targets == nil || adminDeps.Episodes == nil ||
		adminDeps.ArrIDResolver == nil {
		t.Fatalf("aiolibAdminDeps missing fields: %+v", adminDeps)
	}

	// Verify NZB blob round-trip and monitor key lookup through wired services.
	nzbBytes := []byte(`<?xml version="1.0"?><nzb></nzb>`)
	blobKey, err := a.aiolibNZBStore.PutNZB(ctx, "rel-wired", nzbBytes)
	if err != nil {
		t.Fatalf("PutNZB: %v", err)
	}
	loaded, err := a.aiolibLibrary.LoadNZB(ctx, blobKey)
	if err != nil || string(loaded) != string(nzbBytes) {
		t.Fatalf("LoadNZB = %q, err=%v", string(loaded), err)
	}

	movieKey := core.MovieKey(603)
	if _, err := a.aiolibStore.UpsertMonitor(ctx, aiolib.Monitor{
		CatalogKey: int64(movieKey),
		MediaType:  aiolib.MediaMovie,
		TMDBID:     603,
	}); err != nil {
		t.Fatalf("UpsertMonitor: %v", err)
	}
	keys, err := a.libraryMonitorKeys(ctx)
	if err != nil || len(keys) != 1 || keys[0] != movieKey {
		t.Fatalf("libraryMonitorKeys = %v, err=%v", keys, err)
	}

	// Verify AIO Library admin routes (including Arr importer) are mounted on the console handler.
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/ether/api/library/monitors", ""},
		{http.MethodGet, "/ether/api/library/activity", ""},
		{http.MethodPost, "/ether/api/library/import/arr", `{}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.RemoteAddr = "127.0.0.1:12345"
		if tc.method == http.MethodPost {
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Ether-Request", "1")
		}
		w := httptest.NewRecorder()
		a.consoleHandler.ServeHTTP(w, req)
		if w.Code == http.StatusNotFound {
			t.Fatalf("%s %s returned 404; route not mounted", tc.method, tc.path)
		}
	}

	// Verify target/metadata/quality helpers operate cleanly without panics.
	mon, err := a.aiolibStore.GetMonitor(ctx, int64(movieKey))
	if err != nil {
		t.Fatalf("GetMonitor: %v", err)
	}
	target, err := a.aiolibTargetResolver().ResolveTarget(ctx, aiolib.QueueItem{CatalogKey: int64(movieKey)}, &mon)
	if err != nil || target.Request.IDs.TMDB != 603 {
		t.Fatalf("ResolveTarget = %+v, err=%v", target, err)
	}
	if a.aiolibPlaybackActive() {
		t.Fatal("expected no active playback in fresh test app")
	}
	eval := &appAIOLibQualityEvaluator{app: a}
	if !eval.Acceptable("", core.Release{Name: "Example.Movie.2024.1080p.WEB-DL.x264", Protocol: core.ProtocolUsenet}) {
		t.Fatal("expected standard Usenet release to be acceptable")
	}
}

func TestAIOLibNilSafeHelpers(t *testing.T) {
	a := &App{}
	if a.aiolibAdminDeps() != nil {
		t.Fatal("expected nil admin deps when db is nil")
	}
	if a.aiolibPlaybackActive() {
		t.Fatal("expected false when playback is nil")
	}
	if eps, err := a.aiolibShowEpisodes(context.Background(), 123); err != nil || eps != nil {
		t.Fatalf("expected nil episodes with nil catalog, got %v, %v", eps, err)
	}
	if _, _, ok, err := a.aiolibArrIDResolver()(context.Background(), aiolib.MediaMovie, 1, "tt0133093"); err != nil || ok {
		t.Fatalf("expected false with nil catalog, got ok=%v err=%v", ok, err)
	}
	eval := &appAIOLibQualityEvaluator{app: a}
	_ = eval.Acceptable("1080p", core.Release{Name: "Movie.2024.1080p.WEB-DL", Protocol: core.ProtocolUsenet})
	_ = eval.BelowCutoff("1080p", aiolib.ValidatedRelease{ReleaseTitle: "Movie.2024.720p.WEB-DL"})
}
