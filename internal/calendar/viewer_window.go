package calendar

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// ViewerWindow serves a dated client calendar from the same mirror and
// watch-state sources as the owner's calendar, under the current viewer policy.
func (s *Service) ViewerWindow(ctx context.Context, q frontend.ReleaseCalendarQuery, allowed func([]core.Title) (map[core.RatingKey]bool, error), followed func([]core.RatingKey) (map[core.RatingKey]bool, error), userData func([]core.RatingKey) (map[core.RatingKey]core.WatchStatus, error)) ([]frontend.ReleaseEvent, error) {
	mirror, ok := s.o.Catalog.(interface {
		CalendarWindow(context.Context, time.Time, time.Time, int) ([]catalog.ScheduleEntry, error)
		CalendarTrendingKeys(context.Context) []core.RatingKey
	})
	if !ok {
		return nil, core.ErrNotAvailable
	}
	location := q.Location
	if location == nil {
		location = time.UTC
	}
	start, end := q.Start, q.End.AddDate(0, 0, 1)
	localStart := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, location)
	localEnd := time.Date(end.Year(), end.Month(), end.Day(), 0, 0, 0, 0, location)
	if localStart.Before(start) {
		start = localStart
	}
	if localEnd.After(end) {
		end = localEnd
	}
	entries, err := mirror.CalendarWindow(ctx, start, end, maxEntries)
	if err != nil {
		return nil, err
	}
	var titles []core.Title
	var keys, roots []core.RatingKey
	seen := map[core.RatingKey]bool{}
	for _, e := range entries {
		titles = append(titles, e.Title)
		keys = append(keys, e.Title.Key)
		root := calendarRoot(e.Title)
		if !seen[root] {
			seen[root] = true
			roots = append(roots, root)
			if root != e.Title.Key {
				keys = append(keys, root)
			}
		}
	}
	visible, err := allowed(titles)
	if err != nil {
		return nil, err
	}
	watch, err := userData(keys)
	if err != nil {
		return nil, err
	}
	var activity map[core.RatingKey]bool
	if q.Filter == "following" {
		activity, err = followed(roots)
		if err != nil {
			return nil, err
		}
	}
	trending := map[core.RatingKey]bool{}
	if q.Filter == "trending" || q.Filter == "popular" {
		for _, key := range mirror.CalendarTrendingKeys(ctx) {
			trending[key] = true
		}
	}
	out := make([]frontend.ReleaseEvent, 0)
	for _, e := range entries {
		t := e.Title
		root := calendarRoot(t)
		st := watch[root]
		if !visible[t.Key] || t.Released.IsZero() {
			continue
		}
		switch q.Filter {
		case "following":
			if !st.IsFavorite && !st.InWatchlist && !activity[root] {
				continue
			}
		case "favorites":
			if !st.IsFavorite {
				continue
			}
		case "watchlist":
			if !st.InWatchlist {
				continue
			}
		case "trending", "popular":
			if !trending[root] {
				continue
			}
		}
		// Date-only episode metadata is stored at UTC midnight. A precise
		// timestamp in the mirror carries an instant, with UTC as its
		// source zone when the provider supplied no separate zone.
		air := t.Released.UTC()
		date, localDate := air.Format(time.DateOnly), air.Format(time.DateOnly)
		event := frontend.ReleaseEvent{Key: t.Key, Type: string(t.Type), Title: t.Title, Date: date,
			Poster: t.PosterPath, Watched: watch[t.Key].ViewCount > 0, Badges: []string{}}
		if t.Type == core.TypeEpisode && (air.Hour() != 0 || air.Minute() != 0 || air.Second() != 0) {
			event.AirAt, event.AirTime, event.AirTimezone = air, air.Format("15:04"), "UTC"
			localDate = air.In(location).Format(time.DateOnly)
		}
		if localDate < q.Start.Format(time.DateOnly) || localDate > q.End.Format(time.DateOnly) {
			continue
		}
		if t.ShowKey != 0 {
			event.Series, event.Title, event.Poster = t.ShowKey, t.ShowTitle, e.ShowPoster
			event.Season = t.Season
			if t.Type == core.TypeSeason {
				event.Type = "season_premiere"
			} else {
				event.Episode, event.EpisodeTitle = t.Episode, t.Title
			}
			switch {
			case t.Episode <= 1 && t.Season == 1:
				event.Badges = append(event.Badges, "series_premiere")
			case t.Episode <= 1:
				event.Badges = append(event.Badges, "season_premiere")
			}
			if e.SeasonEpisodes > 1 && t.Episode == e.SeasonEpisodes {
				event.Badges = append(event.Badges, "finale")
			}
		} else if e.ReleaseKind != "" {
			event.Badges = append(event.Badges, e.ReleaseKind)
		}
		out = append(out, event)
	}
	slices.SortStableFunc(out, func(a, b frontend.ReleaseEvent) int {
		if n := strings.Compare(a.Date, b.Date); n != 0 {
			return n
		}
		if n := strings.Compare(a.Title, b.Title); n != 0 {
			return n
		}
		if a.Season != b.Season {
			return a.Season - b.Season
		}
		if a.Episode != b.Episode {
			return a.Episode - b.Episode
		}
		return strings.Compare(a.Key.String(), b.Key.String())
	})
	return out, nil
}

func calendarRoot(t core.Title) core.RatingKey {
	if t.ShowKey != 0 {
		return t.ShowKey
	}
	return t.Key
}
