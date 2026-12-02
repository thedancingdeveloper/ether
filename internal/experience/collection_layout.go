package experience

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

type CollectionLayoutDesigner interface {
	Page(context.Context, core.PageKey) (core.RowPage, bool)
	CollectionRows(core.RowPage, int64, string, []core.Title, map[core.RatingKey]time.Time, map[core.RatingKey]core.WatchStatus) []core.HomeRow
}

func (s *Service) OpenCollectionLayout(ctx context.Context, viewer *core.Viewer, device core.Device, key core.RatingKey) (frontend.CollectionLayout, error) {
	var result frontend.CollectionLayout
	source, ok := s.d.Collections.(core.CollectionLayoutMembers)
	if !ok || s.d.CollectionLayout == nil || s.d.CachedGetMany == nil {
		return result, core.ErrNotFound
	}
	layout, saved := s.d.CollectionLayout.Page(ctx, core.PageCollection)
	if !saved || !layout.OpenCollectionCards {
		return result, core.ErrNotFound
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return result, err
	}
	ctx = core.WithCatalogViewer(s.NoProviderWait(ctx), v)
	col, members, err := source.CollectionLayoutMembers(ctx, v, key)
	if err != nil {
		return result, err
	}
	if len(members) == 0 || !s.d.Visibility.CollectionAllowed(v, &col) {
		return result, core.ErrNotFound
	}
	keys := make([]core.RatingKey, 0, len(members))
	added := make(map[core.RatingKey]time.Time, len(members))
	for _, member := range members {
		keys = append(keys, member.Key)
		added[member.Key] = member.CatalogAddedAt
	}
	var titles []core.Title
	for part := range store.Chunks(keys, 200) {
		found, err := s.d.CachedGetMany(ctx, part)
		if err != nil {
			return result, err
		}
		batch := make([]core.Title, 0, len(part))
		for _, k := range part {
			if title, ok := found[k]; ok {
				batch = append(batch, title)
			}
		}
		if col.Upcoming {
			batch = s.d.Visibility.UpcomingItems(ctx, v, batch, s.d.Now)
		} else {
			batch, err = s.allowTitles(ctx, v, batch)
			if err != nil {
				return result, err
			}
		}
		titles = append(titles, batch...)
	}
	if len(titles) == 0 {
		return result, core.ErrNotFound
	}
	var state map[core.RatingKey]core.WatchStatus
	if collectionHidesWatched(layout, v.ID) {
		state, err = s.d.State.GetMany(ctx, v.ID, keys)
		if err != nil {
			return result, err
		}
	}
	hc := core.NewHubContext(s.d.Now(), device.Product, device.Platform, device.DeviceName)
	rows := s.d.CollectionLayout.CollectionRows(layout, v.ID, hc.Device, titles, added, state)
	return frontend.CollectionLayout{Collection: col, Rows: rows}, nil
}

func collectionHidesWatched(page core.RowPage, viewer int64) bool {
	for _, row := range page.Rows {
		if row.Look.HideWatched {
			return true
		}
	}
	if variant := page.VariantFor(viewer); variant != nil {
		for _, row := range variant.Rows {
			if row.Look != nil && row.Look.HideWatched {
				return true
			}
		}
	}
	return false
}
