package frontend

import (
	"context"
	"time"
)

type ReleaseCalendarQuery struct {
	Start, End time.Time
	Location   *time.Location
	Filter     string
	LibraryID  string
}

type ReleaseEvent struct {
	Key, Series     RatingKey
	Type, Title     string
	EpisodeTitle    string
	Season, Episode int
	Date            string // Source calendar date.
	AirAt           time.Time
	AirTime         string
	AirTimezone     string
	Poster          string
	Watched         bool
	Badges          []string
}

type ReleaseCalendar func(context.Context, *Viewer, ReleaseCalendarQuery) ([]ReleaseEvent, error)
