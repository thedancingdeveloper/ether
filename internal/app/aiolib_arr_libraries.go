package app

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
)

func arrLibraryPresentations(mediaType core.MediaType) core.Presentations {
	if mediaType == core.TypeShow {
		return core.Presentations{
			Vela:         &core.VelaPresentation{Type: "shows"},
			Plex:         &core.PlexPresentation{Base: "show"},
			MediaBrowser: &core.MediaBrowserPresentation{CollectionType: "tvshows"},
			Stremio:      &core.StremioPresentation{Type: "series"},
			Xtream:       &core.XtreamPresentation{Category: "series"},
			Silo:         &core.SiloPresentation{Type: "tvshows"},
		}
	}
	return core.Presentations{
		Vela:         &core.VelaPresentation{Type: "movies"},
		Plex:         &core.PlexPresentation{Base: "movie"},
		MediaBrowser: &core.MediaBrowserPresentation{CollectionType: "movies"},
		Stremio:      &core.StremioPresentation{Type: "movie"},
		Xtream:       &core.XtreamPresentation{Category: "movie"},
		Silo:         &core.SiloPresentation{Type: "movies"},
	}
}

func arrSourceMediaTypeAndName(src aiolib.ArrSyncSourceConfig) (core.MediaType, string, bool) {
	appType := strings.ToLower(strings.TrimSpace(src.Type))
	name := strings.TrimSpace(src.Name)
	switch appType {
	case aiolib.ArrTypeSonarr:
		if name == "" {
			name = "Sonarr"
		}
		return core.TypeShow, name, true
	case aiolib.ArrTypeRadarr:
		if name == "" {
			name = "Radarr"
		}
		return core.TypeMovie, name, true
	default:
		return "", "", false
	}
}

// syncArrSourceLibrary ensures each synced Sonarr/Radarr source is backed by a
// managed collection and frontend library containing ONLY titles with at least
// one ready validated release, so Plex never shows unplayable/unvalidated
// titles even when default TMDB Discover libraries are disabled.
func (a *App) syncArrSourceLibrary(ctx context.Context, src aiolib.ArrSyncSourceConfig, res aiolib.ArrImportResult) {
	if a == nil || a.db == nil || a.libraries == nil || a.users == nil || a.aiolibStore == nil {
		return
	}
	mediaType, name, ok := arrSourceMediaTypeAndName(src)
	if !ok {
		return
	}
	owner, err := a.users.Owner(ctx)
	if err != nil || owner == nil || owner.ID <= 0 {
		return
	}

	sourceID := aiolib.ArrSyncKey(src)
	allKeys := make([]int64, 0, len(res.Items))
	for _, item := range res.Items {
		if item.CatalogKey != 0 {
			allKeys = append(allKeys, item.CatalogKey)
		}
	}
	if rerr := a.aiolibStore.ReplaceArrSourceItems(ctx, sourceID, allKeys); rerr != nil {
		a.log.Warn("aiolib: persist arr source items failed", "source_id", sourceID, "err", rerr)
		return
	}

	readyRaw, rerr := a.aiolibStore.ReadyKeysForArrSource(ctx, sourceID)
	if rerr != nil {
		a.log.Warn("aiolib: query ready arr keys failed", "source_id", sourceID, "err", rerr)
		return
	}
	keys := make([]core.RatingKey, 0, len(readyRaw))
	for _, ck := range readyRaw {
		k := core.RatingKey(ck)
		if k.Valid() {
			keys = append(keys, k)
		}
	}

	var existingCollID, existingLibID int64
	if rec, gerr := a.aiolibStore.GetArrSourceLibrary(ctx, sourceID); gerr == nil {
		existingCollID = rec.CollectionID
		existingLibID = rec.LibraryID
	}

	collID, err := a.importArrCollection(ctx, existingCollID, owner.ID, name, keys)
	if err != nil {
		a.log.Warn("aiolib: sync arr collection failed", "source_id", sourceID, "err", err)
		return
	}

	profile := strings.TrimSpace(src.QualityProfile)
	wantHidden := !src.Enabled

	var lib core.Library
	var haveLib bool
	if existingLibID > 0 {
		if existing, lerr := a.libraries.Get(ctx, core.LibraryID(existingLibID)); lerr == nil && existing.Source == core.LibraryCollection && existing.CollectionID == collID {
			lib = existing
			haveLib = true
		}
	}

	if haveLib {
		if lib.Name != name {
			if rerr := a.libraries.Rename(ctx, lib.ID, name); rerr != nil {
				a.log.Warn("aiolib: rename arr library failed", "source_id", sourceID, "library_id", lib.ID, "err", rerr)
			}
		}
		if lib.QualityProfile != profile {
			if qerr := a.libraries.SetQualityProfile(ctx, lib.ID, profile); qerr != nil {
				a.log.Warn("aiolib: set arr library profile failed", "source_id", sourceID, "library_id", lib.ID, "err", qerr)
			}
		}
		if lib.Hidden != wantHidden {
			if herr := a.libraries.SetHidden(ctx, lib.ID, wantHidden); herr != nil {
				a.log.Warn("aiolib: set arr library visibility failed", "source_id", sourceID, "library_id", lib.ID, "err", herr)
			}
		}
	} else {
		created, cerr := a.libraries.CreateCollection(ctx, name, collID, mediaType, arrLibraryPresentations(mediaType))
		if cerr != nil {
			a.log.Warn("aiolib: create arr library failed", "source_id", sourceID, "err", cerr)
			return
		}
		lib = created
		if profile != "" {
			if qerr := a.libraries.SetQualityProfile(ctx, lib.ID, profile); qerr != nil {
				a.log.Warn("aiolib: set arr library profile failed", "source_id", sourceID, "library_id", lib.ID, "err", qerr)
			}
		}
		if wantHidden {
			if herr := a.libraries.SetHidden(ctx, lib.ID, true); herr != nil {
				a.log.Warn("aiolib: hide disabled arr library failed", "source_id", sourceID, "library_id", lib.ID, "err", herr)
			}
		}
	}

	if uerr := a.aiolibStore.UpsertArrSourceLibrary(ctx, sourceID, collID, int64(lib.ID)); uerr != nil {
		a.log.Warn("aiolib: persist arr library mapping failed", "source_id", sourceID, "err", uerr)
	}
	a.publishLibrarySections()
}

func (a *App) importArrCollection(ctx context.Context, existingCollID, ownerID int64, name string, keys []core.RatingKey) (int64, error) {
	now := time.Now().UTC()
	if clock := parityClock(); clock != nil {
		now = clock()
	}
	run := func(collID int64) (int64, error) {
		tx, terr := a.db.BeginTx(ctx, nil)
		if terr != nil {
			return 0, terr
		}
		defer func() { _ = tx.Rollback() }()
		id, ierr := collections.ImportTitlesTx(ctx, tx, collID, ownerID, name, keys, now)
		if ierr != nil {
			return 0, ierr
		}
		if cerr := tx.Commit(); cerr != nil {
			return 0, cerr
		}
		return id, nil
	}
	collID, err := run(existingCollID)
	if err != nil && existingCollID > 0 && errors.Is(err, sql.ErrNoRows) {
		collID, err = run(0)
	}
	return collID, err
}

// onAIOLibReleaseValidated refreshes any Arr-managed library collection that
// monitors rel.CatalogKey so newly validated titles appear in Plex immediately.
func (a *App) onAIOLibReleaseValidated(ctx context.Context, rel aiolib.ValidatedRelease) {
	if a == nil || a.db == nil || a.libraries == nil || a.users == nil || a.aiolibStore == nil || rel.CatalogKey == 0 {
		return
	}
	sourceIDs, err := a.aiolibStore.ArrSourceIDsForCatalogKey(ctx, rel.CatalogKey)
	if err != nil || len(sourceIDs) == 0 {
		return
	}
	owner, err := a.users.Owner(ctx)
	if err != nil || owner == nil || owner.ID <= 0 {
		return
	}
	refreshed := false
	for _, sourceID := range sourceIDs {
		rec, gerr := a.aiolibStore.GetArrSourceLibrary(ctx, sourceID)
		if gerr != nil || rec.CollectionID <= 0 || rec.LibraryID <= 0 {
			continue
		}
		lib, lerr := a.libraries.Get(ctx, core.LibraryID(rec.LibraryID))
		if lerr != nil {
			continue
		}
		readyRaw, rerr := a.aiolibStore.ReadyKeysForArrSource(ctx, sourceID)
		if rerr != nil {
			continue
		}
		keys := make([]core.RatingKey, 0, len(readyRaw))
		for _, ck := range readyRaw {
			k := core.RatingKey(ck)
			if k.Valid() {
				keys = append(keys, k)
			}
		}
		if _, ierr := a.importArrCollection(ctx, rec.CollectionID, owner.ID, lib.Name, keys); ierr != nil {
			a.log.Warn("aiolib: refresh arr collection after validation failed", "source_id", sourceID, "err", ierr)
			continue
		}
		refreshed = true
	}
	if refreshed {
		a.publishLibrarySections()
	}
}

// readyEpisodesForShow returns the (season, episode) pairs for showKey that
// currently have a ready validated release in AIO Library.
func (a *App) readyEpisodesForShow(ctx context.Context, showKey core.RatingKey) (map[[2]int]bool, error) {
	if a == nil || a.aiolibStore == nil || showKey == 0 {
		return nil, nil
	}
	return a.aiolibStore.ReadyEpisodesForShow(ctx, int64(showKey))
}

// reconcileArrSourceLibraries hides managed Arr libraries whose sync source was
// disabled or removed, and updates names/profiles/visibility for enabled ones.
func (a *App) reconcileArrSourceLibraries(ctx context.Context, sources []aiolib.ArrSyncSourceConfig) {
	if a == nil || a.libraries == nil || a.aiolibStore == nil {
		return
	}
	mappings, err := a.aiolibStore.ListArrSourceLibraries(ctx)
	if err != nil || len(mappings) == 0 {
		return
	}
	byID := make(map[string]aiolib.ArrSyncSourceConfig, len(sources))
	for _, src := range sources {
		byID[aiolib.ArrSyncKey(src)] = src
	}

	changed := false
	for _, rec := range mappings {
		lib, lerr := a.libraries.Get(ctx, core.LibraryID(rec.LibraryID))
		if lerr != nil {
			continue
		}
		src, ok := byID[rec.SourceID]
		wantHidden := !ok || !src.Enabled
		if lib.Hidden != wantHidden {
			if herr := a.libraries.SetHidden(ctx, lib.ID, wantHidden); herr == nil {
				changed = true
			}
		}
		if ok && src.Enabled {
			if _, name, valid := arrSourceMediaTypeAndName(src); valid && lib.Name != name {
				if rerr := a.libraries.Rename(ctx, lib.ID, name); rerr == nil {
					changed = true
				}
			}
			profile := strings.TrimSpace(src.QualityProfile)
			if lib.QualityProfile != profile {
				if qerr := a.libraries.SetQualityProfile(ctx, lib.ID, profile); qerr == nil {
					changed = true
				}
			}
		}
	}
	if changed {
		a.publishLibrarySections()
	}
}
