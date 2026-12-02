package catalog

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestDigitalMovieYearMigrationRepairsStoredYears(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	cinema := time.Date(2025, 9, 5, 0, 0, 0, 0, time.UTC)
	digital := time.Date(2020, 7, 3, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		id   int64
		kind int
	}{
		{556574, 4},
		{556575, 5},
	} {
		key := core.MovieKey(tc.id)
		title := core.Title{Key: key, IDs: core.IDs{TMDB: tc.id}, Type: core.TypeMovie, Title: "Film", Year: 2025, Released: cinema, PrimaryReleased: cinema, YearSource: yearSourcePrimary}
		if err := c.UpsertDetailedTitle(ctx, title); err != nil {
			t.Fatal(err)
		}
		if _, err := c.db.ExecContext(ctx, "INSERT INTO catalog_home_release_dates(key,country,kind,released_ts) VALUES (?,'US',?,?)", key, tc.kind, digital.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.db.ExecContext(ctx, digitalMovieYearMigration(store.DialectOf(c.db))); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]int{556574: 2020, 556575: 2025} {
		title, err := c.StoredTitle(ctx, core.MovieKey(id))
		if err != nil {
			t.Fatal(err)
		}
		if title.Year != want || !title.Released.Equal(cinema) {
			t.Errorf("movie %d: year %d, date %s", id, title.Year, title.Released)
		}
	}
}
