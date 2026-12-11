package webdav

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestReadyPinETagUsesAdvertisedPlanSize(t *testing.T) {
	heat := core.MovieKey(949)
	p := PinnedReady{
		Pins: func() []ReadyPin {
			return []ReadyPin{{Item: heat, ReleaseID: "rel-rar", Size: 8_000_000_000}}
		},
		Titles: func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			return map[core.RatingKey]core.Title{heat: {Key: heat, Type: core.TypeMovie, Title: "Heat", Year: 1995}}, nil
		},
	}
	entries, err := p.ReadyEntries(context.Background())
	if err != nil || len(entries) != 1 || entries[0].Size != 8_000_000_000 {
		t.Fatalf("entries = %+v, err=%v", entries, err)
	}
	if got := readyETag(&entries[0]); got != `"rel-rar-8000000000"` {
		t.Fatalf("ETag = %s", got)
	}
}

func pinnedFixture() (PinnedReady, *int) {
	heat := core.MovieKey(949)
	ep := core.EpisodeKey(83867, 1, 2)
	orphan := core.MovieKey(1)
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	titles := map[core.RatingKey]core.Title{
		heat: {Key: heat, Type: core.TypeMovie, Title: "Heat", Year: 1995},
		ep:   {Key: ep, Type: core.TypeEpisode, Title: "Cut and Run", ShowKey: core.ShowKey(83867), ShowTitle: "Andor", ShowYear: 2022, Season: 1, Episode: 2},
	}
	memberCalls := 0
	return PinnedReady{
		Pins: func() []ReadyPin {
			return []ReadyPin{
				{Item: heat, ReleaseID: "rel-heat", Size: 256, CheckedAt: at},
				{Item: ep, ReleaseID: "rel-andor", Size: 128, CheckedAt: at},
				{Item: orphan, ReleaseID: "rel-gone", Size: 64, CheckedAt: at}, // not in the catalogue
				{Item: heat + 1, ReleaseID: "", Size: 64},                      // no release
			}
		},
		Titles: func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			out := map[core.RatingKey]core.Title{}
			for _, k := range keys {
				if t, ok := titles[k]; ok {
					out[k] = t
				}
			}
			return out, nil
		},
		Libraries: func(context.Context) ([]core.Library, error) {
			return []core.Library{
				{ID: 1, Name: "Movies", Source: core.LibraryBuiltin, MediaType: core.TypeMovie},
				{ID: 10, Name: "Favourites", Source: core.LibraryCollection, CollectionID: 4},
				{ID: 11, Name: "Crime", Source: core.LibraryCatalog, Sources: []string{"mdblist:9"}, MediaType: core.TypeMovie},
				{ID: 12, Name: "Everything", Source: core.LibraryCatalog, Sources: []string{"tmdb-movies"}},
				{ID: 13, Name: "Secret", Source: core.LibraryCollection, CollectionID: 5, Hidden: true},
			}, nil
		},
		Members: func(_ context.Context, lib core.Library, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
			memberCalls++
			var want core.RatingKey
			switch lib.ID {
			case 10:
				want = core.ShowKey(83867)
			case 11:
				want = heat
			default:
				return nil, errors.New("unbounded library queried")
			}
			out := map[core.RatingKey]bool{}
			for _, k := range keys {
				if k == want {
					out[k] = true
				}
			}
			return out, nil
		},
	}, &memberCalls
}

func TestPinnedReadyEntriesMapMoviesAndEpisodes(t *testing.T) {
	p, _ := pinnedFixture()
	entries, err := p.ReadyEntries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %+v", entries)
	}
	movie, ep := entries[0], entries[1]
	if movie.Key != core.MovieKey(949) || movie.Item != movie.Key || movie.Show || movie.Title != "Heat" || movie.Year != 1995 {
		t.Fatalf("movie = %+v", movie)
	}
	if ep.Key != core.ShowKey(83867) || ep.Item != core.EpisodeKey(83867, 1, 2) || !ep.Show || ep.Title != "Andor" || ep.Year != 2022 || ep.Season != 1 || ep.Episode != 2 || ep.Size != 128 {
		t.Fatalf("episode = %+v", ep)
	}
}

func TestPinnedReadyGroupsOnlyBoundedLibraries(t *testing.T) {
	p, calls := pinnedFixture()
	groups, err := p.ReadyGroups(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || groups[0].Name != "Favourites" || groups[1].Name != "Crime" {
		t.Fatalf("groups = %+v", groups)
	}
	if _, ok := groups[0].Keys[core.ShowKey(83867)]; !ok || len(groups[0].Keys) != 1 || groups[0].Show != nil {
		t.Fatalf("collection group = %+v", groups[0])
	}
	if _, ok := groups[1].Keys[core.MovieKey(949)]; !ok || len(groups[1].Keys) != 1 || groups[1].Show == nil || *groups[1].Show {
		t.Fatalf("catalogue group = %+v", groups[1])
	}
	// Membership is checked only for pinned titles, never the catalogue.
	if *calls != 2 {
		t.Fatalf("member reads = %d, want 2 (one batched read per bounded library)", *calls)
	}
}

func TestPinnedReadyEmptyWithoutPins(t *testing.T) {
	titles := 0
	p := PinnedReady{
		Pins: func() []ReadyPin { return nil },
		Titles: func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			titles++
			return nil, nil
		},
		Libraries: func(context.Context) ([]core.Library, error) {
			t.Fatal("libraries listed with no pins")
			return nil, nil
		},
	}
	entries, err := p.ReadyEntries(context.Background())
	if err != nil || len(entries) != 0 || titles != 0 {
		t.Fatalf("entries=%v err=%v titles=%d", entries, err, titles)
	}
	if groups, err := p.ReadyGroups(context.Background()); err != nil || len(groups) != 0 {
		t.Fatalf("groups=%v err=%v", groups, err)
	}
}

// TestPinnedReadyServesTreeWithoutBackgroundWork mounts the pin-backed tree
// and walks it as a scanner would. The host's Sessions fake fails the test on
// any open, and the fixture's Member fails on unbounded libraries, so listing
// only reads pins, cached titles and persisted membership.
func TestPinnedReadyServesTreeWithoutBackgroundWork(t *testing.T) {
	p, _ := pinnedFixture()
	_, do := readyServerWith(t, Frontend{Ready: p})
	paths := []string{
		"/webdav/ready/",
		"/webdav/ready/Movies/",
		"/webdav/ready/Movies/Heat%20%281995%29/",
		"/webdav/ready/TV/Andor/Season%2001/",
		"/webdav/ready/Favourites/TV/Andor/Season%2001/",
		"/webdav/ready/Crime/Heat%20%281995%29/",
	}
	for _, path := range paths {
		status, body, _ := do("PROPFIND", path, map[string]string{"Depth": "1"})
		if status != http.StatusMultiStatus {
			t.Fatalf("PROPFIND %s = %d %s", path, status, body)
		}
		if path == "/webdav/ready/" && (strings.Contains(body, "Everything") || strings.Contains(body, "Secret")) {
			t.Fatalf("unbounded or hidden library listed: %s", body)
		}
	}
	status, _, h := do("HEAD", "/webdav/ready/TV/Andor/Season%2001/Andor%20-%20S01E02.mkv", nil)
	if status != http.StatusOK || h.Get("Content-Length") != "128" || h.Get("ETag") != `"rel-andor-128"` {
		t.Fatalf("episode HEAD %d %v", status, h)
	}
}
