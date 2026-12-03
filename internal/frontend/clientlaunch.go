package frontend

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
)

// ClientLaunch opens a declared client runtime for an authenticated item.
type ClientLaunch interface {
	http.Handler
	Scoped(path string) bool
	Launch(ctx context.Context, viewer *Viewer, key RatingKey, titleID string, origin clientnet.RequestOrigin, parent string) (descriptor json.RawMessage, status int, code, message string)
}
