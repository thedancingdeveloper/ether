package frontend

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
)

// ClientLaunch opens a declared client runtime for an authenticated item.
type ClientLaunch interface {
	http.Handler
	Scoped(path string) bool
	Launch(ctx context.Context, viewer *Viewer, key RatingKey, titleID string, origin clientnet.RequestOrigin, parent string, intent ClientLaunchIntent) (descriptor json.RawMessage, status int, code, message string)
}

const ImageResume = "resume"

// ClientResume is the authenticated display projection of a committed checkpoint.
type ClientResume struct {
	SavedAt    time.Time
	DeviceName string
	Thumbnail  Image
}

type ClientResumeReader interface {
	ResumeDetails(ctx context.Context, viewer *Viewer, key RatingKey) (ClientResume, bool)
	RecentResumeTitles(ctx context.Context, viewer *Viewer, device Device, limit int) []Title
	ResumeRevision() uint64
}

// ClientResumeArtwork rechecks viewer and item authorization for signed images.
type ClientResumeArtwork interface {
	AuthorizeResumeArtwork(ctx context.Context, viewer *Viewer, item RatingKey, image Image) error
	ReadResumeArtwork(ctx context.Context, viewer *Viewer, item RatingKey, image Image) ([]byte, error)
}

type ClientLaunchIntent string

const (
	LaunchPlay     ClientLaunchIntent = "play"
	LaunchPrefetch ClientLaunchIntent = "prefetch"
)
