package webdav

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ReadyPin is one owner playback pin: a movie or episode bound to one known
// release of exact size.
type ReadyPin struct {
	Item      core.RatingKey
	ReleaseID string
	Size      int64
	CheckedAt time.Time
}

// PinnedReady is a ReadyLibrary and ReadyGroupSource backed by the owner's
// playback pins. Every read is local: Pins is an in-memory list, Titles a
// cached catalogue read and Libraries/Member persisted library membership.
// It never searches an indexer, checks a release or contacts a metadata
// provider, so mounting /ready adds no background work.
type PinnedReady struct {
	// Pins lists the pins whose release normal playback will open as is
	// (strict, not known to be broken).
	Pins func() []ReadyPin
	// Titles reads cached catalogue titles. Missing keys are omitted.
	Titles func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error)
	// Libraries lists the owner's libraries. Nil serves only Movies and TV.
	Libraries func(ctx context.Context) ([]core.Library, error)
	// Members reports persisted membership of keys in lib in one batched
	// read; the result holds the member keys.
	Members func(ctx context.Context, lib core.Library, keys []core.RatingKey) (map[core.RatingKey]bool, error)
}

// ReadyEntries maps each pin to a tree entry. An episode is grouped under its
// show; a pin whose title is not in the local catalogue is skipped.
func (p PinnedReady) ReadyEntries(ctx context.Context) ([]ReadyEntry, error) {
	if p.Pins == nil || p.Titles == nil {
		return nil, nil
	}
	pins := p.Pins()
	if len(pins) == 0 {
		return nil, nil
	}
	keys := make([]core.RatingKey, 0, len(pins))
	for _, pin := range pins {
		keys = append(keys, pin.Item)
	}
	titles, err := p.Titles(ctx, keys)
	if err != nil {
		return nil, err
	}
	out := make([]ReadyEntry, 0, len(pins))
	for _, pin := range pins {
		t, ok := titles[pin.Item]
		if !ok || pin.ReleaseID == "" || pin.Size <= 0 {
			continue
		}
		e := ReadyEntry{Item: pin.Item, ReleaseID: pin.ReleaseID, Size: pin.Size, CheckedAt: pin.CheckedAt}
		switch t.Type {
		case core.TypeMovie:
			e.Key, e.Title, e.Year = pin.Item, t.Title, t.Year
		case core.TypeEpisode:
			if !t.ShowKey.Valid() || t.ShowTitle == "" {
				continue
			}
			e.Key, e.Show, e.Title, e.Year = t.ShowKey, true, t.ShowTitle, t.ShowYear
			e.Season, e.Episode = t.Season, t.Episode
		default:
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

// ReadyGroups lists the owner's bounded libraries (collection libraries and
// catalogue libraries with their own sources) with the pinned titles that
// belong to each. Built-in, plugin, hidden and whole-TMDB libraries are left
// to the Movies and TV roots.
func (p PinnedReady) ReadyGroups(ctx context.Context) ([]ReadyGroup, error) {
	if p.Libraries == nil || p.Members == nil {
		return nil, nil
	}
	entries, err := p.ReadyEntries(ctx)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	return ReadyGroupsFor(ctx, entries, p.Libraries, p.Members)
}

// ReadyGroupsFor lists the owner's bounded libraries with the entries whose
// key belongs to each. Every read is local persisted membership, one batched
// members read per library rather than one per entry.
func ReadyGroupsFor(ctx context.Context, entries []ReadyEntry, libraries func(context.Context) ([]core.Library, error), members func(context.Context, core.Library, []core.RatingKey) (map[core.RatingKey]bool, error)) ([]ReadyGroup, error) {
	if libraries == nil || members == nil || len(entries) == 0 {
		return nil, nil
	}
	libs, err := libraries(ctx)
	if err != nil {
		return nil, err
	}
	keys := make([]core.RatingKey, 0, len(entries))
	seen := make(map[core.RatingKey]struct{}, len(entries))
	for _, e := range entries {
		if _, dup := seen[e.Key]; !dup {
			seen[e.Key] = struct{}{}
			keys = append(keys, e.Key)
		}
	}
	var out []ReadyGroup
	for _, lib := range libs {
		if !boundedLibrary(lib) {
			continue
		}
		g := ReadyGroup{ID: int64(lib.ID), Name: lib.Name, Keys: map[core.RatingKey]struct{}{}}
		switch lib.MediaType {
		case core.TypeMovie:
			show := false
			g.Show = &show
		case core.TypeShow:
			show := true
			g.Show = &show
		}
		in, err := members(ctx, lib, keys)
		if err != nil {
			return nil, err
		}
		for _, k := range keys {
			if in[k] {
				g.Keys[k] = struct{}{}
			}
		}
		out = append(out, g)
	}
	return out, nil
}

func boundedLibrary(lib core.Library) bool {
	if lib.Hidden {
		return false
	}
	switch lib.Source {
	case core.LibraryCollection:
		return lib.CollectionID != 0
	case core.LibraryCatalog:
		if len(lib.Sources) == 0 {
			return false
		}
		for _, id := range lib.Sources {
			if id == "tmdb-movies" || id == "tmdb-tv" {
				return false
			}
		}
		return true
	}
	return false
}
