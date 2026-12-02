package core

import (
	"context"
	"io"

	"github.com/braedonsaunders/ether/internal/disc"
)

// DiscMedia retains the exact analysed disc version while the menu runs.
type DiscMedia interface {
	disc.Source
	io.Closer
	Select(context.Context, disc.PlaybackTarget) (MediaSource, error)
}

type DiscMediaSource interface {
	OpenDisc(operation, lifetime context.Context) (DiscMedia, error)
}

// DiscNavigation marks a trusted broker request to inspect a disc or deliver
// an authored segment, whose runtime does not describe the catalogue title.
type discNavigationKey struct{}
type discPrewarmKey struct{}

func WithDiscNavigation(ctx context.Context) context.Context {
	return context.WithValue(ctx, discNavigationKey{}, true)
}

func DiscNavigation(ctx context.Context) bool {
	return ctx.Value(discNavigationKey{}) == true
}

// WithDiscPrewarm marks speculative menu preparation so stream fetches use the
// lowest-priority lane and yield to both playback and read-ahead work.
func WithDiscPrewarm(ctx context.Context) context.Context {
	return context.WithValue(ctx, discPrewarmKey{}, true)
}

func DiscPrewarm(ctx context.Context) bool { return ctx.Value(discPrewarmKey{}) == true }
