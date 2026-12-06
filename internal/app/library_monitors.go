package app

import (
	"context"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
)

// libraryMonitorKeys lists the catalogue keys of the owner's monitored Library
// titles (aio_library.library_monitors). Plex uses it to show only Library
// titles unless plex.exposeTmdbDiscover is on.
func (a *App) libraryMonitorKeys(ctx context.Context) ([]core.RatingKey, error) {
	st := a.aiolibStore
	if st == nil {
		var err error
		st, err = aiolib.NewStore(a.db, nil)
		if err != nil {
			return nil, err
		}
	}
	monitors, err := st.ListMonitors(ctx, aiolib.MonitorFilter{})
	if err != nil {
		return nil, err
	}
	keys := make([]core.RatingKey, 0, len(monitors))
	for _, m := range monitors {
		keys = append(keys, core.RatingKey(m.CatalogKey))
	}
	return keys, nil
}
