package core

import "context"

// HeadTailWindow serves cached leading (head) and/or trailing (tail) byte
// windows of a media file from local storage (such as internal/blobcache).
// Reads outside the cached windows, or reads whose backing blob has been
// evicted or fails, fall back transparently to fetch.
type HeadTailWindow interface {
	// ReadThrough fills p starting at file offset off, serving any bytes
	// covered by the cached head/tail windows from local storage and calling
	// fetch only for uncovered (or evicted) sub-ranges. fromCacheOnly is true
	// when every byte of p was served from local cache without invoking fetch.
	ReadThrough(ctx context.Context, p []byte, off int64, fetch func(context.Context, []byte, int64) (int, error)) (n int, fromCacheOnly bool, err error)
	Close() error
}

// HeadTailCache opens cached head/tail byte windows for a release (for example
// from validated_releases and internal/blobcache). Returning (nil, nil) means
// no cached windows are available and callers read from NNTP as normal.
type HeadTailCache interface {
	OpenHeadTail(ctx context.Context, releaseID string, fileSize int64) (HeadTailWindow, error)
}

// ValidatedProbeCache provides play-time access to cached container probe
// metadata (validated_releases.probe_json) for ready validated releases without
// touching indexers or NNTP.
type ValidatedProbeCache interface {
	// ReadyProbeForTitle returns the decoded MediaInfo (including Keyframes
	// from SeekIndex when present) and release ID for a ready validated release
	// matching (catalogKey, season, episode, profile).
	ReadyProbeForTitle(ctx context.Context, catalogKey int64, season, episode int, profile string) (MediaInfo, string, bool)
	// ReadyProbeByReleaseID returns the decoded MediaInfo (including Keyframes
	// from SeekIndex when present) for a ready validated release matching
	// releaseID.
	ReadyProbeByReleaseID(ctx context.Context, releaseID string) (MediaInfo, bool)
}

// ValidatedProbeSource returns cached container probe metadata for a title's
// ready validated release for frontend metadata/decision rendering without
// triggering indexer searches or NNTP probes.
type ValidatedProbeSource interface {
	ValidatedProbeInfo(ctx context.Context, user *User, title *Title, caps ClientCaps) (MediaInfo, string, bool)
}
