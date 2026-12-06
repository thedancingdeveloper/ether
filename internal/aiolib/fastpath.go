package aiolib

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// NZBLoadFunc reads a stored .nzb by its validated_releases.nzb_blob_key.
type NZBLoadFunc func(ctx context.Context, blobKey string) ([]byte, error)

// Library is the play-time view of the validated library: the resolver
// fast-path reads ready releases and reports playback misses through it,
// Plex reads cached probe metadata from it, and playback/stream startup reads
// cached head/tail windows from ProbeBlobs when present.
type Library struct {
	Store      *Store
	Load       NZBLoadFunc
	ProbeBlobs *blobcache.Namespace
	// NZBs, when set, reports whether a release's .nzb is still stored
	// (normally the durable *FileNZBStore). ReadyEntries skips releases
	// whose .nzb is gone; ProbeBlobs is a speed cache and never gates it.
	NZBs NZBPresence
}

// ReadyRelease returns the slot's ready release, or ErrNotFound.
func (l *Library) ReadyRelease(ctx context.Context, catalogKey int64, season, episode int, profile string) (ValidatedRelease, error) {
	return l.Store.ReadyRelease(ctx, catalogKey, season, episode, profile)
}

// ReadyReleaseByID returns the ready row holding releaseID, or ErrNotFound.
// It lets a caller that already knows the exact validated release (the
// WebDAV /ready tree) play it without a slot or profile lookup.
func (l *Library) ReadyReleaseByID(ctx context.Context, releaseID string) (ValidatedRelease, error) {
	return l.Store.ReadyReleaseByReleaseID(ctx, releaseID)
}

// LoadNZB reads the stored .nzb for a release.
func (l *Library) LoadNZB(ctx context.Context, blobKey string) ([]byte, error) {
	if l.Load == nil {
		return nil, fmt.Errorf("aiolib: no nzb loader configured")
	}
	return l.Load(ctx, blobKey)
}

// DecayRelease marks every ready row holding releaseID decayed and enqueues a
// decay_replace job for its slot. caller names the call site and reason the
// playback or validation finding; both are logged. It reports whether any row
// changed.
func (l *Library) DecayRelease(ctx context.Context, releaseID, caller, reason string) (bool, error) {
	return l.Store.DecayByReleaseID(ctx, releaseID, caller, reason)
}

// logDecayed records one validated release leaving the ready set. The release
// is identified by a fingerprint; caller and reason say why it was decayed.
func logDecayed(log *slog.Logger, releaseID string, catalogKey int64, reason, caller string) {
	if log == nil {
		log = slog.Default()
	}
	log.Info("aiolib: validated release decayed", "component", "aiolib", "release_ref", logredact.Fingerprint(releaseID), "catalog_key", catalogKey, "reason", reason, "caller", caller)
}

// DecayByReleaseID is the playback-miss feedback path: a stored release that
// hit an all-provider missing article is marked decayed and its slot queued
// for replacement. Unknown or already-decayed releases are a no-op.
func (s *Store) DecayByReleaseID(ctx context.Context, releaseID, caller, reason string) (bool, error) {
	if releaseID == "" {
		return false, nil
	}
	rows, err := s.queryReleases(ctx, `SELECT `+releaseCols+` FROM validated_releases WHERE release_id=? AND status=?`, releaseID, ReleaseReady)
	if err != nil {
		return false, err
	}
	for _, v := range rows {
		if err := s.SetReleaseStatus(ctx, v.ID, ReleaseDecayed); err != nil {
			return false, err
		}
		logDecayed(nil, v.ReleaseID, v.CatalogKey, reason, caller)
		if _, _, err := s.Enqueue(ctx, v.CatalogKey, v.Season, v.Episode, ReasonDecayReplace, 0); err != nil {
			return false, err
		}
	}
	return len(rows) > 0, nil
}
