package catalog_test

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
)

func TestSyncSkipsDisabledDefaultTMDBLibraries(t *testing.T) {
	ctx := context.Background()

	t.Run("movies disabled skips movie sync but keeps shows and on-demand lookup", func(t *testing.T) {
		c := newTestCatalog(t, fakeTMDB(t))
		c.UpdateConfig(config.Catalog{
			DisableDefaultMoviesLibrary: true,
			DisableDefaultShowsLibrary:  false,
			MinPopularity:               1,
			MinVotes:                    1,
		})
		if err := c.Sync(ctx); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		movies, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}})
		if err != nil {
			t.Fatalf("Browse movies: %v", err)
		}
		if movies.Total != 0 {
			t.Fatalf("expected 0 synced movies when default Movies library is disabled, got %d", movies.Total)
		}
		shows, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeShow}})
		if err != nil {
			t.Fatalf("Browse shows: %v", err)
		}
		if shows.Total == 0 {
			t.Fatalf("expected TV shows to still sync when only Movies library is disabled")
		}
		// On-demand TMDB metadata lookup (e.g. for Radarr titles) must still work.
		m, err := c.Get(ctx, core.MovieKey(550))
		if err != nil {
			t.Fatalf("on-demand movie Get failed: %v", err)
		}
		if m.Title != "Fjord Harbor" {
			t.Fatalf("unexpected on-demand movie title: %q", m.Title)
		}
	})

	t.Run("both disabled skips all global indexing", func(t *testing.T) {
		c := newTestCatalog(t, fakeTMDB(t))
		c.UpdateConfig(config.Catalog{
			DisableDefaultMoviesLibrary: true,
			DisableDefaultShowsLibrary:  true,
			MinPopularity:               1,
			MinVotes:                    1,
		})
		if err := c.Sync(ctx); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		movies, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}})
		if err != nil {
			t.Fatalf("Browse movies: %v", err)
		}
		shows, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeShow}})
		if err != nil {
			t.Fatalf("Browse shows: %v", err)
		}
		if movies.Total != 0 || shows.Total != 0 {
			t.Fatalf("expected 0 synced titles when both default TMDB libraries are disabled, got movies=%d shows=%d", movies.Total, shows.Total)
		}
		if got := c.FillPending(); got != 0 {
			t.Fatalf("expected 0 fill backlog when disabled, got %d", got)
		}
	})
}

func TestWarmDetailsAndBackfillRespectDisabledDefaultTMDBLibraries(t *testing.T) {
	ctx := context.Background()

	seedUndetailed := func(t *testing.T, c interface {
		UpsertTitle(context.Context, core.Title, bool) error
	}) {
		t.Helper()
		released := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
		for _, title := range []core.Title{
			{
				Key:        core.MovieKey(550),
				IDs:        core.IDs{TMDB: 550},
				Type:       core.TypeMovie,
				Title:      "Fjord Harbor",
				Year:       2020,
				Released:   released,
				Popularity: 50,
				VoteCount:  200,
			},
			{
				Key:        core.ShowKey(100),
				IDs:        core.IDs{TMDB: 100},
				Type:       core.TypeShow,
				Title:      "Space Show",
				Year:       2020,
				Released:   released,
				Popularity: 50,
				VoteCount:  200,
			},
		} {
			if err := c.UpsertTitle(ctx, title, true); err != nil {
				t.Fatalf("UpsertTitle(%s): %v", title.Title, err)
			}
		}
	}

	recordingTMDB := func(t *testing.T) (*httptest.Server, *[]string) {
		t.Helper()
		base := fakeTMDB(t)
		var mu sync.Mutex
		var paths []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			paths = append(paths, r.URL.Path)
			mu.Unlock()
			base.Config.Handler.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)
		return srv, &paths
	}

	t.Run("both disabled skips WarmDetails, BackfillHomeReleases, and Sync TMDB requests", func(t *testing.T) {
		srv, paths := recordingTMDB(t)
		c := newTestCatalog(t, srv)
		seedUndetailed(t, c)
		c.UpdateConfig(config.Catalog{
			DisableDefaultMoviesLibrary: true,
			DisableDefaultShowsLibrary:  true,
			MinPopularity:               1,
			MinVotes:                    1,
		})

		warmed, err := c.WarmDetails(ctx, 10)
		if err != nil {
			t.Fatalf("WarmDetails: %v", err)
		}
		if warmed != 0 {
			t.Fatalf("expected 0 warmed titles when both libraries disabled, got %d", warmed)
		}
		backfilled, err := c.BackfillHomeReleases(ctx, 10)
		if err != nil {
			t.Fatalf("BackfillHomeReleases: %v", err)
		}
		if backfilled != 0 {
			t.Fatalf("expected 0 backfilled releases when Movies disabled, got %d", backfilled)
		}
		if err := c.Sync(ctx); err != nil {
			t.Fatalf("Sync: %v", err)
		}
		if len(*paths) != 0 {
			t.Fatalf("expected 0 TMDB requests when both default libraries disabled, got %v", *paths)
		}

		// On-demand lookup (e.g. Radarr/Sonarr monitored title) still hits TMDB and succeeds.
		m, err := c.Get(ctx, core.MovieKey(550))
		if err != nil || m.Title != "Fjord Harbor" {
			t.Fatalf("expected on-demand Get to succeed, got title=%+v err=%v", m, err)
		}
		if len(*paths) == 0 {
			t.Fatalf("expected on-demand Get to query TMDB")
		}
	})

	t.Run("movies disabled skips movie WarmDetails and BackfillHomeReleases but warms shows", func(t *testing.T) {
		srv, paths := recordingTMDB(t)
		c := newTestCatalog(t, srv)
		seedUndetailed(t, c)
		c.UpdateConfig(config.Catalog{
			DisableDefaultMoviesLibrary: true,
			DisableDefaultShowsLibrary:  false,
			MinPopularity:               1,
			MinVotes:                    1,
		})

		backfilled, err := c.BackfillHomeReleases(ctx, 10)
		if err != nil {
			t.Fatalf("BackfillHomeReleases: %v", err)
		}
		if backfilled != 0 {
			t.Fatalf("expected 0 backfilled releases when Movies disabled, got %d", backfilled)
		}
		warmed, err := c.WarmDetails(ctx, 10)
		if err != nil {
			t.Fatalf("WarmDetails: %v", err)
		}
		if warmed != 1 {
			t.Fatalf("expected 1 warmed show when only Movies disabled, got %d", warmed)
		}
		for _, p := range *paths {
			if strings.HasPrefix(p, "/movie/") {
				t.Fatalf("unexpected movie TMDB request %q when Movies disabled", p)
			}
		}
	})
}
