package plugins

import (
	"context"
	"encoding/json"
	"strings"
)

type screenViewerKey struct{}

type screenViewer struct {
	pluginID string
	viewerID int64
}

// WithScreenViewer binds a trusted viewer resolved by the screen service.
func WithScreenViewer(ctx context.Context, pluginID string, viewerID int64) context.Context {
	return context.WithValue(ctx, screenViewerKey{}, screenViewer{pluginID, viewerID})
}

func (h *host) ownItemHistory(ctx context.Context, r Record, g Grants, viewerID int64, limit, offset int) (json.RawMessage, error) {
	scope, _ := ctx.Value(screenViewerKey{}).(screenViewer)
	returnPath := strings.TrimPrefix(callPathFromContext(ctx), "/ether/v1/screens/")
	_, source, isSource := strings.Cut(returnPath, "/sources/")
	if err := h.deny(r, g, "viewers.watch_history", "own_items", func(string) bool {
		return viewerID > 0 && scope.pluginID == r.ID && scope.viewerID == viewerID &&
			isViewerScreenPath(callPathFromContext(ctx)) && isSource && source != "" && !strings.Contains(source, "/")
	}); err != nil {
		return nil, err
	}
	if h.m.deps.Backends.OwnItemHistory == nil {
		return nil, ErrUnavailable
	}
	return h.m.deps.Backends.OwnItemHistory(ctx, r.ID, viewerID, limit, offset)
}
