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

func (w webdavReady) OpenHeadTail(ctx context.Context, releaseID string, fileSize int64) (core.HeadTailWindow, error) {
	lib := w.lib()
	if lib == nil {
		return nil, nil
	}
	return lib.OpenHeadTail(ctx, releaseID, fileSize)
}
