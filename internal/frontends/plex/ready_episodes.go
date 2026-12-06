package plex

import (
	"context"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// filterReadyShowChildren narrows a show's seasons or episodes to only those
// backed by a ready validated release in AIO Library when plex.exposeTmdbDiscover
// is false and ReadyEpisodesForShow is wired. Fails closed (empty) on read error
// rather than exposing unvalidated episodes.
func (s *Server) filterReadyShowChildren(ctx context.Context, parentKey frontend.RatingKey, items []frontend.Title) []frontend.Title {
	if len(items) == 0 || s.cfg().Plex.ExposeTmdbDiscover {
		return items
	}
	read := s.getHost().ReadyEpisodesForShow
	if read == nil {
		return items
	}
	var showKey frontend.RatingKey
	switch parentKey.Kind() {
	case frontend.KindShow:
		showKey = parentKey
	case frontend.KindSeason:
		showKey = frontend.ShowKey(parentKey.TMDB())
	default:
		return items
	}
	ready, err := read(ctx, showKey)
	if err != nil {
		return nil
	}
	if len(ready) == 0 {
		return nil
	}
	readySeasons := make(map[int]bool)
	for se := range ready {
		readySeasons[se[0]] = true
	}
	out := make([]frontend.Title, 0, len(items))
	for _, it := range items {
		switch it.Type {
		case frontend.TypeSeason:
			if readySeasons[it.Season] {
				out = append(out, it)
			}
		case frontend.TypeEpisode:
			if ready[[2]int{it.Season, it.Episode}] {
				out = append(out, it)
			}
		default:
			out = append(out, it)
		}
	}
	return out
}
