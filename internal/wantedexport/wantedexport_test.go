package wantedexport_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	_ "github.com/braedonsaunders/ether/internal/catalog"
	_ "github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/wantedexport"
)

type row struct {
	key        int64
	typ        string
	tmdb, tvdb int64
	imdb       string
	title      string
	year       int
	popularity float64
	browsable  int
	showKey    int64
	season     int
	episode    int
	released   int64
}

func seed(t *testing.T, db *sql.DB, rows ...row) {
	t.Helper()
	for _, r := range rows {
		if _, err := db.Exec(`INSERT INTO catalog_titles(key,type,tmdb_id,tvdb,imdb,title,year,popularity,browsable,show_key,season,episode,released_ts)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, r.key, r.typ, r.tmdb, r.tvdb, r.imdb, r.title, r.year, r.popularity, r.browsable, r.showKey, r.season, r.episode, r.released); err != nil {
			t.Fatal(err)
		}
	}
}

func exec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatal(err)
	}
}

func byTitle(items []wantedexport.Item) map[string]wantedexport.Item {
	out := map[string]wantedexport.Item{}
	for _, it := range items {
		out[it.Title] = it
	}
	return out
}

const listSource = "list:mdblist:top"

func libraryFixture(t *testing.T) *wantedexport.Service {
	t.Helper()
	db := store.OpenTest(t)
	seed(t, db,
		row{key: 1, typ: "movie", tmdb: 101, imdb: "tt101", title: "Pinned Movie", year: 2001, popularity: 5},
		row{key: 2, typ: "show", tmdb: 202, tvdb: 302, title: "Pinned Show", year: 2002, popularity: 6},
		row{key: 21, typ: "episode", showKey: 2, season: 1, episode: 1},
		row{key: 3, typ: "movie", tmdb: 103, title: "Collection Movie", year: 2003, popularity: 7},
		row{key: 4, typ: "show", tmdb: 204, tvdb: 304, title: "Plugin Show", year: 2004, popularity: 40},
		row{key: 5, typ: "movie", tmdb: 105, title: "List Movie", year: 2005, popularity: 30},
		row{key: 6, typ: "movie", tmdb: 106, title: "Arr Movie", year: 2006, popularity: 90},
		row{key: 7, typ: "movie", tmdb: 107, title: "Vault Only", year: 2007, popularity: 80},
		row{key: 8, typ: "movie", tmdb: 108, title: "Vault And List", year: 2008, popularity: 20},
		row{key: 9, typ: "movie", tmdb: 109, title: "Builtin Only", year: 2009, popularity: 99, browsable: 1},
	)
	exec(t, db, `INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(11,0,3,1),(11,1,7,0)`)
	members := map[string][]int64{
		"plugin:anime:shows":                       {4},
		core.CatalogueSourceStorageKey(listSource): {5, 8},
		"arr:radarr-main":                          {6},
		"stremio:nzbvault-lists:movies":            {7, 8},
		"tmdb-movies":                              {9},
	}
	for src, keys := range members {
		for _, k := range keys {
			exec(t, db, `INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, src, k)
		}
	}
	libs := []core.Library{
		{ID: 1, Key: "movies", Name: "Movies", Source: core.LibraryBuiltin, MediaType: core.TypeMovie, Sources: []string{"tmdb-movies"}},
		{ID: 10, Key: "faves", Name: "Faves", Source: core.LibraryCollection, CollectionID: 11},
		{ID: 12, Key: "pk-anime-shows", Name: "Anime", Source: core.LibraryPlugin, PluginID: "anime", KindKey: "shows"},
		{ID: 13, Key: "top", Name: "Top List", Source: core.LibraryCatalog, Sources: []string{listSource}},
		{ID: 14, Key: "radarr", Name: "Radarr", Source: core.LibraryCatalog, Sources: []string{"arr:radarr-main"}},
		{ID: 15, Key: "vault", Name: "Vault", Source: core.LibraryCatalog, Sources: []string{"stremio:nzbvault-lists:movies"}},
		{ID: 16, Key: "pk-nzbvault-lists-movies", Name: "nzbvault-lists", Source: core.LibraryPlugin, PluginID: "nzbvault-lists", KindKey: "movies"},
	}
	return &wantedexport.Service{
		DB:        db,
		Libraries: func(context.Context) ([]core.Library, error) { return libs, nil },
		Pins:      func() []core.RatingKey { return []core.RatingKey{1, 21} },
	}
}

func TestLibraryItemsTiersAndExclusions(t *testing.T) {
	svc := libraryFixture(t)
	items, err := svc.LibraryItems(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	got := byTitle(items)
	for _, name := range []string{"Arr Movie", "Vault Only", "Builtin Only"} {
		if _, ok := got[name]; ok {
			t.Errorf("%s exported, want excluded", name)
		}
	}
	if len(items) != 6 {
		t.Fatalf("items = %d, want 6: %+v", len(items), items)
	}
	pm := got["Pinned Movie"]
	if pm.Tier != wantedexport.TierOwned || pm.Mode != wantedexport.ModeAll || !pm.Pinned || pm.Kind != "movie" || pm.IMDBID != "tt101" || pm.TMDBID != 101 {
		t.Errorf("pinned movie = %+v", pm)
	}
	ps := got["Pinned Show"]
	if ps.Kind != "series" || !ps.Pinned || ps.Tier != wantedexport.TierOwned || ps.TVDBID != 302 {
		t.Errorf("pinned episode should export its show: %+v", ps)
	}
	cm := got["Collection Movie"]
	if cm.Tier != wantedexport.TierOwned || cm.Pinned || len(cm.Libraries) != 1 || cm.Libraries[0] != "Faves" {
		t.Errorf("collection movie = %+v", cm)
	}
	if p := got["Plugin Show"]; p.Tier != wantedexport.TierCurated || p.Mode != wantedexport.ModeLatestSeason || p.Libraries[0] != "Anime" {
		t.Errorf("plugin show = %+v", p)
	}
	if l := got["List Movie"]; l.Tier != wantedexport.TierCurated || l.LibrarySources[0] != listSource {
		t.Errorf("list movie = %+v", l)
	}
	both := got["Vault And List"]
	if both.Tier != wantedexport.TierCurated || len(both.Libraries) != 1 || both.Libraries[0] != "Top List" || len(both.LibrarySources) != 1 {
		t.Errorf("title in both an excluded and an allowed library = %+v", both)
	}
	// Owned first, then popularity.
	for i, it := range items {
		if it.Rank != i+1 {
			t.Fatalf("rank %d at %d", it.Rank, i)
		}
	}
	if items[0].Tier != wantedexport.TierOwned || items[3].Tier != wantedexport.TierCurated || items[3].Title != "Plugin Show" {
		t.Errorf("order = %+v", items)
	}

	movies, err := svc.LibraryItems(context.Background(), "tv")
	if err != nil {
		t.Fatal(err)
	}
	if len(movies) != 2 || movies[0].Kind != "series" || movies[1].Kind != "series" {
		t.Errorf("media=tv = %+v", movies)
	}
}

func TestLibraryItemsOnlyInFeederListsIsEmpty(t *testing.T) {
	db := store.OpenTest(t)
	seed(t, db, row{key: 7, typ: "movie", tmdb: 107, title: "Vault Only", popularity: 80})
	exec(t, db, `INSERT INTO libraries_catalogue_members(source_id,key) VALUES('stremio:nzbvault-lists:movies',7),('plugin:nzbvault-lists:movies',7)`)
	libs := []core.Library{
		{ID: 15, Key: "vault", Name: "Vault", Source: core.LibraryCatalog, Sources: []string{"stremio:nzbvault-lists:movies"}},
		{ID: 16, Key: "pk-nzbvault-lists-movies", Name: "Lists", Source: core.LibraryPlugin, PluginID: "nzbvault-lists", KindKey: "movies"},
		{ID: 17, Key: "nzbvault-extra", Name: "Extra", Source: core.LibraryCatalog, Sources: []string{"plugin:other:movies"}},
	}
	exec(t, db, `INSERT INTO libraries_catalogue_members(source_id,key) VALUES('plugin:other:movies',7)`)
	svc := &wantedexport.Service{DB: db, Libraries: func(context.Context) ([]core.Library, error) { return libs, nil }}
	items, err := svc.LibraryItems(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("items = %+v, want none", items)
	}
}

func TestCataloguePagesByPopularity(t *testing.T) {
	db := store.OpenTest(t)
	seed(t, db,
		row{key: 1, typ: "movie", tmdb: 1, title: "M50", popularity: 50, browsable: 1},
		row{key: 2, typ: "show", tmdb: 2, tvdb: 22, title: "S40", popularity: 40, browsable: 1},
		row{key: 3, typ: "movie", tmdb: 3, title: "M40", popularity: 40, browsable: 1},
		row{key: 4, typ: "movie", tmdb: 4, title: "M10", popularity: 10, browsable: 1},
		row{key: 5, typ: "movie", tmdb: 5, title: "Hidden", popularity: 99, browsable: 0},
		row{key: 6, typ: "episode", title: "Ep", popularity: 98, browsable: 1},
	)
	svc := &wantedexport.Service{DB: db}
	ctx := context.Background()
	var titles []string
	var ranks []int
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("cursor does not end")
		}
		items, next, err := svc.Catalogue(ctx, "", cursor, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			titles = append(titles, it.Title)
			ranks = append(ranks, it.Rank)
			if it.Tier != wantedexport.TierDiscover || it.Mode != wantedexport.ModeLatestSeason {
				t.Errorf("item = %+v", it)
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	want := []string{"M50", "S40", "M40", "M10"}
	if len(titles) != len(want) {
		t.Fatalf("titles = %v, want %v", titles, want)
	}
	for i := range want {
		if titles[i] != want[i] || ranks[i] != i+1 {
			t.Fatalf("titles = %v ranks = %v, want %v", titles, ranks, want)
		}
	}

	tv, _, err := svc.Catalogue(ctx, "tv", "", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(tv) != 1 || tv[0].Kind != "series" || tv[0].TVDBID != 22 {
		t.Errorf("media=tv = %+v", tv)
	}
	if _, _, err := svc.Catalogue(ctx, "", "%%%", 10); !errors.Is(err, wantedexport.ErrBadCursor) {
		t.Errorf("bad cursor err = %v", err)
	}
}

func TestEpisodes(t *testing.T) {
	db := store.OpenTest(t)
	aired := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC).Unix()
	seed(t, db,
		row{key: 2, typ: "show", tmdb: 202, tvdb: 302, title: "Show"},
		row{key: 22, typ: "episode", showKey: 2, season: 1, episode: 2, title: "Two"},
		row{key: 21, typ: "episode", showKey: 2, season: 1, episode: 1, title: "One", released: aired},
		row{key: 23, typ: "season", showKey: 2, season: 1},
	)
	svc := &wantedexport.Service{DB: db}
	for _, ids := range [][2]int64{{302, 0}, {0, 202}} {
		s, err := svc.Episodes(context.Background(), ids[0], ids[1])
		if err != nil || s == nil {
			t.Fatalf("Episodes(%v) = %v, %v", ids, s, err)
		}
		if s.TVDBID != 302 || s.TMDBID != 202 || len(s.Episodes) != 2 {
			t.Fatalf("series = %+v", s)
		}
		if e := s.Episodes[0]; e.Season != 1 || e.Episode != 1 || e.AirDate != "2024-03-01" || e.Title != "One" {
			t.Errorf("first = %+v", e)
		}
		if e := s.Episodes[1]; e.AirDate != "" {
			t.Errorf("unaired episode air date = %q", e.AirDate)
		}
	}
	if s, err := svc.Episodes(context.Background(), 999, 0); err != nil || s != nil {
		t.Errorf("unknown series = %v, %v", s, err)
	}
}

func TestExcluded(t *testing.T) {
	for name, want := range map[string]bool{
		"nzbvault-lists": true, "nzbvault-anything": true, "stremio:nzbvault-lists:movies": true,
		"plugin:nzbvault-x:k": true, "NZBVault-Lists": true, "nzbvault": false, "mdblist": false,
	} {
		if got := wantedexport.Excluded(name); got != want {
			t.Errorf("Excluded(%q) = %v, want %v", name, got, want)
		}
	}
}
