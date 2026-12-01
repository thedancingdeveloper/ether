package catalog_test

import (
	"context"
	"testing"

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
