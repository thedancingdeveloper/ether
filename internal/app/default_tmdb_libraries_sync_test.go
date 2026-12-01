package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func TestDefaultTMDBLibraryHideSyncsWithCatalogConfig(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := context.Background()

	var mu sync.Mutex
	var tmdbPaths []string
	tmdbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tmdbPaths = append(tmdbPaths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"page":1,"total_pages":1,"results":[]}`))
	}))
	defer tmdbSrv.Close()

	// Seed undetailed browsable movie & show so WarmDetails would query TMDB if not gated.
	released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, title := range []core.Title{
		{Key: core.MovieKey(550), IDs: core.IDs{TMDB: 550}, Type: core.TypeMovie, Title: "Fjord Harbor", Year: 2020, Released: released, Popularity: 50, VoteCount: 200},
		{Key: core.ShowKey(1399), IDs: core.IDs{TMDB: 1399}, Type: core.TypeShow, Title: "Northern Watch", Year: 2020, Released: released, Popularity: 50, VoteCount: 200},
	} {
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatalf("UpsertTitle(%s): %v", title.Title, err)
		}
	}

	h := (&librariesConsole{app: a}).handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		var req *http.Request
		if body != "" {
			req = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			req = httptest.NewRequest(method, path, nil)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// Hiding default Movies library in /ether/libraries sets DisableDefaultMoviesLibrary.
	if w := call(http.MethodPatch, "/1", `{"hidden":true}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH /1 hidden=true: %d %s", w.Code, w.Body)
	}
	if !a.cfg.Get().Catalog.DisableDefaultMoviesLibrary {
		t.Fatalf("expected DisableDefaultMoviesLibrary=true after hiding Movies library")
	}

	// Hiding default TV Shows library sets DisableDefaultShowsLibrary.
	if w := call(http.MethodPatch, "/2", `{"hidden":true}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH /2 hidden=true: %d %s", w.Code, w.Body)
	}
	if !a.cfg.Get().Catalog.DisableDefaultShowsLibrary {
		t.Fatalf("expected DisableDefaultShowsLibrary=true after hiding Shows library")
	}

	a.catalog.SetTMDB(tmdb.New("test-key", quietLog(), tmdb.WithBaseURL(tmdbSrv.URL), tmdb.WithMaxRetries(0)))

	// With both hidden/disabled, Sync and WarmDetails must make zero TMDB requests.
	if err := a.catalog.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	if warmed, err := a.catalog.WarmDetails(ctx, 10); err != nil || warmed != 0 {
		t.Fatalf("WarmDetails: warmed=%d err=%v, want 0 nil", warmed, err)
	}
	mu.Lock()
	gotPaths := append([]string(nil), tmdbPaths...)
	mu.Unlock()
	if len(gotPaths) != 0 {
		t.Fatalf("expected 0 TMDB requests when both default libraries hidden, got %v", gotPaths)
	}

	// Re-enabling DisableDefaultMoviesLibrary in config un-hides Movies library in DB and list.
	if err := a.cfg.Update(func(cfg *config.Config) error {
		cfg.Catalog.DisableDefaultMoviesLibrary = false
		return nil
	}); err != nil {
		t.Fatalf("cfg.Update: %v", err)
	}
	moviesLib, err := a.libraries.Get(ctx, core.LibraryMovies)
	if err != nil {
		t.Fatalf("libraries.Get(Movies): %v", err)
	}
	if moviesLib.Hidden {
		t.Fatalf("expected Movies library to be un-hidden when DisableDefaultMoviesLibrary=false")
	}
	if w := call(http.MethodPost, "/list", ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"key":"movies"`) {
		t.Fatalf("expected Movies library back in /list, got %d %s", w.Code, w.Body)
	}

	// Deleting default Movies library also marks DisableDefaultMoviesLibrary=true.
	if w := call(http.MethodDelete, "/1", ""); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE /1: %d %s", w.Code, w.Body)
	}
	if !a.cfg.Get().Catalog.DisableDefaultMoviesLibrary {
		t.Fatalf("expected DisableDefaultMoviesLibrary=true after deleting Movies library")
	}
}
