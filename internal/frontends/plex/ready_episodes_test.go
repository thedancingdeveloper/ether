package plex

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/frontend"
)

func TestFilterReadyShowChildrenHidesUnvalidatedSeasonsAndEpisodes(t *testing.T) {
	showKey := frontend.ShowKey(1396)
	season1Key := frontend.SeasonKey(1396, 1)

	cfg := config.Defaults(t.TempDir())
	cfg.Plex.ExposeTmdbDiscover = false
	d := Deps{}
	d.Host.HostConfig = func() config.Config { return cfg }
	d.Host.ReadyEpisodesForShow = func(_ context.Context, k frontend.RatingKey) (map[[2]int]bool, error) {
		if k != showKey {
			return nil, nil
		}
		return map[[2]int]bool{{1, 2}: true}, nil
	}
	srv := testServer(d)

	seasons := []frontend.Title{
		{Type: frontend.TypeSeason, Season: 1},
		{Type: frontend.TypeSeason, Season: 2},
	}
	gotSeasons := srv.filterReadyShowChildren(context.Background(), showKey, seasons)
	if len(gotSeasons) != 1 || gotSeasons[0].Season != 1 {
		t.Fatalf("gotSeasons = %+v, want only season 1", gotSeasons)
	}

	episodes := []frontend.Title{
		{Type: frontend.TypeEpisode, Season: 1, Episode: 1},
		{Type: frontend.TypeEpisode, Season: 1, Episode: 2},
		{Type: frontend.TypeEpisode, Season: 1, Episode: 3},
	}
	gotEpisodes := srv.filterReadyShowChildren(context.Background(), season1Key, episodes)
	if len(gotEpisodes) != 1 || gotEpisodes[0].Episode != 2 {
		t.Fatalf("gotEpisodes = %+v, want only S01E02", gotEpisodes)
	}
}
