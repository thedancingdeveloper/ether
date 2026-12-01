package config

import (
	"encoding/json"
	"testing"
)

func TestDefaultTMDBLibrariesConfigDefaultsAndRoundTrip(t *testing.T) {
	fresh := Defaults("")
	if fresh.Catalog.DisableDefaultMoviesLibrary {
		t.Fatal("fresh config must not disable default TMDB Movies library")
	}
	if fresh.Catalog.DisableDefaultShowsLibrary {
		t.Fatal("fresh config must not disable default TMDB TV Shows library")
	}

	fresh.Catalog.DisableDefaultMoviesLibrary = true
	fresh.Catalog.DisableDefaultShowsLibrary = true
	raw, err := json.Marshal(fresh)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var got Config
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !got.Catalog.DisableDefaultMoviesLibrary || !got.Catalog.DisableDefaultShowsLibrary {
		t.Fatalf("round-trip lost default TMDB library flags: %+v", got.Catalog)
	}
}
