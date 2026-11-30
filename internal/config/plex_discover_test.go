package config

import (
	"encoding/json"
	"testing"
)

func TestPlexExposeTmdbDiscoverDefaultsOff(t *testing.T) {
	if Defaults(t.TempDir()).Plex.ExposeTmdbDiscover {
		t.Fatal("fresh config must not expose TMDB Discover in Plex")
	}
	var p Plex
	if err := json.Unmarshal([]byte(`{}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.ExposeTmdbDiscover {
		t.Fatal("absent key must read as false")
	}
	if err := json.Unmarshal([]byte(`{"exposeTmdbDiscover":true}`), &p); err != nil {
		t.Fatal(err)
	}
	if !p.ExposeTmdbDiscover {
		t.Fatal("exposeTmdbDiscover:true must enable exposure")
	}
}
