package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/webdav"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// webdavReadyLibrary picks the WebDAV /ready source from ETHER_READY_SOURCE:
// owner pins (the default), the nzbvault ready mirror, or both. The mirror's
// syncer is started by Run; listing never does network work.
func (a *App) webdavReadyLibrary() webdav.ReadyLibrary {
	pins := a.webdavPinnedReady()
	cfg, err := readySourceFromEnv()
	if err != nil {
		a.log.Warn("WebDAV ready source misconfigured; serving owner pins", "err", err)
		return pins
	}
	if cfg.Source == readySourcePins {
		return pins
	}
	vault := newNzbvaultReady(cfg, a.opts.DataDir, nil, a.log.With("component", "webdav-ready"))
	vault.Titles, vault.Libraries, vault.Members = pins.Titles, pins.Libraries, pins.Members
	// Background syncer only: maps mirrored titles the catalogue has not
	// cached yet. Listing never fetches. The catalogue is read lazily, like
	// the pin hooks.
	vault.Warm = func(ctx context.Context, key core.RatingKey) error {
		if a.catalog == nil {
			return nil
		}
		_, err := a.catalog.Get(ctx, key)
		return err
	}
	a.readyMirror = vault
	a.log.Info("WebDAV ready source", "source", cfg.Source)
	if cfg.Source == readySourceBoth {
		return compositeReady{vault: vault, pins: pins}
	}
	return vault
}

// webdavPinnedReady backs the WebDAV /ready tree with the owner's playback
// pins, the cached catalogue and persisted library membership. It reads the
// services lazily and does no network or background work.
func (a *App) webdavPinnedReady() webdav.PinnedReady {
	return webdav.PinnedReady{
		Pins: func() []webdav.ReadyPin {
			if a.resolver == nil {
				return nil
			}
			return readyPins(a.resolver.Pins())
		},
		Titles: func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
			if a.catalog == nil {
				return nil, nil
			}
			return a.catalog.CachedGetMany(ctx, keys)
		},
		Libraries: func(ctx context.Context) ([]core.Library, error) {
			if a.libraries == nil {
				return nil, nil
			}
			return a.libraries.List(ctx)
		},
		Members: func(ctx context.Context, lib core.Library, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
			if a.libraries == nil {
				return nil, nil
			}
			return a.libraries.SourceMembers(ctx, lib, keys)
		},
	}
}

// readyPins keeps the strict pins whose release was not found broken and has
// a recorded plan size: Auto playback opens exactly that release, so the size
// and ETag the tree advertises match the bytes served. Release.Size is the
// indexer or NZB total, which differs from the streamed length for RAR and
// obfuscated releases, so a pin is listed only once a play has recorded
// PlanSize. Fallback pins may play another release and are left out.
func readyPins(pins []resolver.Pin) []webdav.ReadyPin {
	out := make([]webdav.ReadyPin, 0, len(pins))
	for _, p := range pins {
		if p.Fallback || p.LastStatus == resolver.PinUnhealthy || p.Release.ID == "" || p.Release.PlanSize <= 0 {
			continue
		}
		// PinnedAt, not LastCheckedAt: Last-Modified must stay stable
		// while the pin stands, or scanners see a changed file per play.
		out = append(out, webdav.ReadyPin{Item: p.TitleKey, ReleaseID: p.Release.ID, Size: p.Release.PlanSize, CheckedAt: p.PinnedAt})
	}
	return out
}
