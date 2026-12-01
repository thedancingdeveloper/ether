package plex

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func libraryOnlyServer(t *testing.T, expose bool, monitored []frontend.RatingKey, readErr error) *Server {
	t.Helper()
	cfg := config.Defaults(t.TempDir())
	cfg.Plex.ExposeTmdbDiscover = expose
	d := Deps{}
	d.Host.HostConfig = func() config.Config { return cfg }
	d.Host.LibraryMonitorKeys = func(context.Context) ([]frontend.RatingKey, error) { return monitored, readErr }
	return testServer(d)
}

func titles(keys ...frontend.RatingKey) []frontend.Title {
	out := make([]frontend.Title, len(keys))
	for i, k := range keys {
		out[i] = frontend.Title{Key: k, Type: frontend.TypeMovie}
	}
	return out
}

func keysOf(ts []frontend.Title) []frontend.RatingKey {
	out := make([]frontend.RatingKey, len(ts))
	for i := range ts {
		out[i] = ts[i].Key
	}
	return out
}

func TestPlexLibraryOnlyByDefault(t *testing.T) {
	s := libraryOnlyServer(t, false, []frontend.RatingKey{2, 4}, nil)
	sec := Section{ID: 1, Type: frontend.TypeMovie}
	keys, on := s.libraryOnlyKeys(context.Background(), sec)
	if !on || len(keys) != 2 {
		t.Fatalf("default: on=%v keys=%v, want Library-only with 2 keys", on, keys)
	}
	got, checked := s.scopedSectionMembers(context.Background(), sec, titles(1, 2, 3, 4))
	if !checked {
		t.Fatal("membership must be checked in Library-only mode")
	}
	if k := keysOf(got); len(k) != 2 || k[0] != 2 || k[1] != 4 {
		t.Fatalf("section lists %v, want only monitored [2 4]", k)
	}
	if got := s.filterSectionMembers(context.Background(), sec, titles(7)); len(got) != 0 {
		t.Fatalf("unmonitored Discover title leaked: %v", keysOf(got))
	}
}

func TestPlexLibraryOnlyEmptyLibraryAndReadError(t *testing.T) {
	sec := Section{ID: 2, Type: frontend.TypeShow}
	for name, s := range map[string]*Server{
		"no monitors": libraryOnlyServer(t, false, nil, nil),
		"read error":  libraryOnlyServer(t, false, nil, errors.New("db down")),
	} {
		if got := s.filterSectionMembers(context.Background(), sec, titles(1, 2)); len(got) != 0 {
			t.Errorf("%s: listed %v, want nothing", name, keysOf(got))
		}
	}
}

func TestPlexExposeTmdbDiscoverOptIn(t *testing.T) {
	s := libraryOnlyServer(t, true, []frontend.RatingKey{2}, nil)
	sec := Section{ID: 1, Type: frontend.TypeMovie}
	if _, on := s.libraryOnlyKeys(context.Background(), sec); on {
		t.Fatal("exposeTmdbDiscover=true must lift the Library-only scope")
	}
	if got := s.filterSectionMembers(context.Background(), sec, titles(1, 2, 3)); len(got) != 3 {
		t.Fatalf("opt-in lists %v, want all three", keysOf(got))
	}
}

func TestPlexLibraryOnlySkipsPluginAndNonVideoSections(t *testing.T) {
	s := libraryOnlyServer(t, false, nil, nil)
	for _, sec := range []Section{
		{ID: 9, Type: frontend.TypeMovie, PluginID: "p"},
		{ID: 10, Type: frontend.MediaType("artist")},
	} {
		if _, on := s.libraryOnlyKeys(context.Background(), sec); on {
			t.Errorf("section %+v must not be Library-scoped", sec)
		}
	}
}

func TestMonitoredOnlyJudgesEpisodesByShow(t *testing.T) {
	items := []frontend.Title{
		{Key: 100, Type: frontend.TypeEpisode, ShowKey: 5},
		{Key: 101, Type: frontend.TypeEpisode, ShowKey: 6},
	}
	got := monitoredOnly(items, []frontend.RatingKey{5}, func(t frontend.Title) frontend.Title { return t })
	if len(got) != 1 || got[0].Key != 100 {
		t.Fatalf("got %v", keysOf(got))
	}
}
