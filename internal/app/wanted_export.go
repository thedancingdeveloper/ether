package app

import (
	"context"
	"os"
	"strings"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/wantedexport"
)

// wantedExport backs the read-only wanted export with the shared database,
// the owner's libraries and the in-memory playback pins. It does no
// network or background work.
func (a *App) wantedExport() admin.WantedExporter {
	if a.db == nil {
		return nil
	}
	return &wantedexport.Service{
		DB: a.db,
		Libraries: func(ctx context.Context) ([]core.Library, error) {
			if a.libraries == nil {
				return nil, nil
			}
			return a.libraries.List(ctx)
		},
		Pins: func() []core.RatingKey {
			if a.resolver == nil {
				return nil
			}
			pins := a.resolver.Pins()
			out := make([]core.RatingKey, 0, len(pins))
			for _, p := range pins {
				out = append(out, p.TitleKey)
			}
			return out
		},
	}
}

// wantedExportToken reads the scoped export token from the environment.
func wantedExportToken() string {
	return strings.TrimSpace(os.Getenv(admin.WantedExportEnv))
}
