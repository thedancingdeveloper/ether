package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/webdav"
)

// webdavReady adapts the AIO Library to the WebDAV /ready tree. It reads the
// library lazily so the tree follows aiolib being enabled or disabled.
type webdavReady struct{ app *App }

func (a *App) webdavReadyLibrary() webdav.ReadyLibrary { return webdavReady{app: a} }

func (w webdavReady) lib() *aiolib.Library {
	if w.app == nil {
		return nil
	}
	return w.app.aiolibLibrary
}

func (w webdavReady) ReadyEntries(ctx context.Context) ([]webdav.ReadyEntry, error) {
	lib := w.lib()
	if lib == nil {
		return nil, nil
	}
	entries, err := lib.ReadyEntries(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]webdav.ReadyEntry, 0, len(entries))
	for _, e := range entries {
		key := core.RatingKey(e.CatalogKey)
		if !key.Valid() {
			continue
		}
		out = append(out, webdav.ReadyEntry{
			Key:       key,
			Show:      e.MediaType == aiolib.MediaShow,
			Title:     e.Title,
			Year:      e.Year,
			Season:    e.Season,
			Episode:   e.Episode,
			ReleaseID: e.ReleaseID,
			Size:      e.Size,
			CheckedAt: e.CheckedAt,
		})
	}
	return out, nil
}

// ReadyGroups lists the owner's bounded Ether libraries (collection and
// explicit-source catalogue libraries) so /ready/<Library>/ can show the
// intersection of their members with the ready entries. Built-in, plugin and
// whole-catalogue libraries are covered by the Movies and TV roots. Without a
// libraries service it lists nothing, leaving only those roots.
func (w webdavReady) ReadyGroups(ctx context.Context) ([]webdav.ReadyGroup, error) {
	if w.app == nil || w.app.libraries == nil {
		return nil, nil
	}
	libs, err := w.app.libraries.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []webdav.ReadyGroup
	for _, lib := range libs {
		if lib.Hidden {
			continue
		}
		keys, bounded, err := w.app.libraries.MemberKeys(ctx, lib)
		if err != nil {
			return nil, err
		}
		if !bounded {
			continue
		}
		g := webdav.ReadyGroup{ID: int64(lib.ID), Name: lib.Name, Keys: make(map[core.RatingKey]struct{}, len(keys))}
		switch lib.MediaType {
		case core.TypeMovie:
			show := false
			g.Show = &show
		case core.TypeShow:
			show := true
			g.Show = &show
		}
		for _, k := range keys {
			g.Keys[k] = struct{}{}
		}
		out = append(out, g)
	}
	return out, nil
}

func (w webdavReady) OpenHeadTail(ctx context.Context, releaseID string, fileSize int64) (core.HeadTailWindow, error) {
	lib := w.lib()
	if lib == nil {
		return nil, nil
	}
	return lib.OpenHeadTail(ctx, releaseID, fileSize)
}
