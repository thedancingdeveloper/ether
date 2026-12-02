package personalize

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	collectionRecent  = "collection-recent"
	collectionPopular = "collection-popular"
	collectionRated   = "collection-rated"
	collectionGenre   = "collection-genre"
	collectionRowSize = 20
)

func collectionPageSources() []core.RowSourceInfo {
	media := core.RowParam{Key: "media", Label: "Titles", Type: core.ParamChoice, Default: "all", Choices: []core.ParamOption{
		{Value: "all", Label: "Movies and series"}, {Value: "movie", Label: "Movies"}, {Value: "show", Label: "Series"},
	}}
	return []core.RowSourceInfo{
		{Kind: collectionRecent, Title: "Recent", Group: "new", Params: []core.RowParam{
			{Key: "date", Label: "Date to use", Type: core.ParamChoice, Default: "release", Choices: []core.ParamOption{
				{Value: "release", Label: "Release date"}, {Value: "added", Label: "Date added to Ether"},
			}},
			{Key: "days", Label: "Days", Type: core.ParamCount, Default: "30", Min: 1, Max: 365},
			media,
		}},
		{Kind: collectionPopular, Title: "Popular", Group: "top", Params: []core.RowParam{media}},
		{Kind: collectionRated, Title: "Top rated", Group: "top", Params: []core.RowParam{
			{Key: "rating", Label: "Minimum rating out of 10", Type: core.ParamCount, Default: "7", Min: 1, Max: 10}, media,
		}},
		{Kind: collectionGenre, Title: "Genre", Group: "browse", Params: []core.RowParam{
			{Key: "genre", Label: "Genre", Type: core.ParamText, Required: true, Max: 80}, media,
		}},
	}
}

func collectionSource(kind string) (core.RowSourceInfo, bool) {
	for _, source := range collectionPageSources() {
		if source.Kind == kind {
			return source, true
		}
	}
	return core.RowSourceInfo{}, false
}

func defaultCollectionPage() core.RowPage {
	p := core.RowPage{Key: core.PageCollection, Mode: core.PageCurated}
	for _, row := range []struct{ kind, media, name string }{
		{collectionRecent, "all", ""},
		{collectionPopular, "movie", "Popular movies"},
		{collectionPopular, "show", "Popular series"},
	} {
		p.Rows = append(p.Rows, core.Row{
			ID: stableRowID(p.Key, row.kind+":"+row.media), Name: row.name,
			Source:    core.RowSource{Kind: row.kind, Params: map[string]string{"media": row.media}},
			Placement: core.RowPlacement{Mode: core.PlacementShow, Audience: core.Audience{Mode: core.AudienceEveryone}},
		})
	}
	return p
}

// CollectionRows arranges rows from already-authorized members of one card.
func (e *Engine) CollectionRows(page core.RowPage, viewer int64, device string, members []core.Title, added map[core.RatingKey]time.Time, state map[core.RatingKey]core.WatchStatus) []core.HomeRow {
	now := e.now().In(e.loc)
	return buildCollectionRows(page, viewer, core.HubContext{Device: device, Now: now, Daypart: core.DaypartAt(now), Weekend: core.IsWeekend(now)}, members, added, state, false, e.opts.MaxSectionRows)
}

func buildCollectionRows(page core.RowPage, viewer int64, hc core.HubContext, members []core.Title, added map[core.RatingKey]time.Time, state map[core.RatingKey]core.WatchStatus, preview bool, length int) []core.HomeRow {
	plan := compilePage(page, true, viewer, nil)
	rows := make([]core.HomeRow, 0, len(plan.rules))
	for _, rule := range plan.rules {
		source := rule.row.Source
		info, ok := collectionSource(source.Kind)
		if !ok {
			continue
		}
		row := core.HomeRow{HubID: rule.RowID, RowID: rule.RowID, Kind: source.Kind, Title: info.Title}
		if preview {
			// Mark the row as populated for placement in the layout preview.
			row.Hub.ItemCount = 1
		} else {
			if code, _ := rule.hiddenReason(viewer, hc); code != "" {
				continue
			}
			row.Items = collectionRowItems(source, rule.Look.HideWatched, hc.Now, members, added, state)
			if len(row.Items) == 0 {
				continue
			}
		}
		rows = append(rows, row)
	}
	rows = arrangePage(rows, plan, viewer, hc, length)
	for i := range rows {
		rows[i].Present = presentationFor(rows[i], nil, 0)
		if preview {
			rows[i].Items = []core.Title{}
			rows[i].Hub.ItemCount = 0
		}
	}
	return rows
}

func collectionRowItems(source core.RowSource, hideWatched bool, now time.Time, members []core.Title, added map[core.RatingKey]time.Time, state map[core.RatingKey]core.WatchStatus) []core.Title {
	media := core.MediaType(source.Param("media", "all"))
	days, _ := strconv.Atoi(source.Param("days", "30"))
	cutoff := now.AddDate(0, 0, -days)
	rating, _ := strconv.Atoi(source.Param("rating", "7"))
	useAdded := source.Param("date", "release") == "added"
	genre := strings.TrimSpace(source.Param("genre", ""))
	recentDate := func(t *core.Title) time.Time {
		if useAdded {
			return added[t.Key]
		}
		return t.Released
	}
	matches := make([]*core.Title, 0, len(members))
	for i := range members {
		t := &members[i]
		if (media != "all" && t.Type != media) || (hideWatched && state[t.Key].ViewCount > 0) {
			continue
		}
		switch source.Kind {
		case collectionRecent:
			date := recentDate(t)
			if date.IsZero() || date.Before(cutoff) || date.After(now) {
				continue
			}
		case collectionRated:
			if t.Rating < float64(rating) {
				continue
			}
		case collectionGenre:
			if !genreMatches(t, genre) {
				continue
			}
		}
		matches = append(matches, t)
	}
	slices.SortStableFunc(matches, func(a, b *core.Title) int {
		switch source.Kind {
		case collectionRecent:
			return recentDate(b).Compare(recentDate(a))
		case collectionRated:
			return cmp.Compare(b.Rating, a.Rating)
		default:
			return cmp.Compare(b.Popularity, a.Popularity)
		}
	})
	count := min(len(matches), collectionRowSize)
	out := make([]core.Title, 0, count)
	for _, match := range matches[:count] {
		out = append(out, *match)
	}
	return out
}
