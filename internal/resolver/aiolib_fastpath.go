package resolver

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
)

// ValidatedLibrary is the AIO library view the play-time resolver consults
// before searching. *aiolib.Library implements it.
type ValidatedLibrary interface {
	ReadyRelease(ctx context.Context, catalogKey int64, season, episode int, profile string) (aiolib.ValidatedRelease, error)
	LoadNZB(ctx context.Context, blobKey string) ([]byte, error)
	DecayRelease(ctx context.Context, releaseID string) (bool, error)
}

// SetValidatedLibrary wires the pre-validated release fast-path. nil disables it.
func (s *Service) SetValidatedLibrary(l ValidatedLibrary) {
	if s == nil {
		return
	}
	s.cfgMu.Lock()
	s.validated = l
	s.cfgMu.Unlock()
}

func (s *Service) validatedLibrary() ValidatedLibrary {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.validated
}

// resolveValidated returns a resolution for a ready validated release with no
// indexer search and no health check, or nil to fall back to the normal
// resolver (no library, no ready row, explicit choice, failover, blocklisted
// release or an unreadable stored NZB).
func (s *Service) resolveValidated(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile) *core.Resolution {
	lib := s.validatedLibrary()
	if lib == nil || req.Title == nil {
		return nil
	}
	if pinned := req.Client.PinnedReadyRelease; pinned != "" && req.Prefer == pinned && len(req.Exclude) == 0 && len(req.ExcludeReleases) == 0 {
		return s.resolvePinnedValidated(ctx, lib, req.Title, pinned)
	}
	if req.Prefer != "" || req.PreferredOnly || len(req.Exclude) > 0 || len(req.ExcludeReleases) > 0 {
		s.logger().Debug("resolver: fast-path skipped", "title_key", req.Title.Key, "reason", "explicit_or_failover")
		return nil
	}
	t := req.Title
	v, err := lib.ReadyRelease(ctx, int64(t.Key), t.Season, t.Episode, profile.Name)
	if err != nil {
		if !errors.Is(err, aiolib.ErrNotFound) {
			s.logger().Warn("validated release lookup failed", "title", t.Key, "err", err)
		} else {
			s.logger().Debug("resolver: fast-path miss", "title_key", t.Key, "profile", profile.Name, "reason", "not_found")
		}
		return nil
	}
	if s.isBad(v.ReleaseID) {
		s.logger().Debug("resolver: fast-path miss", "title_key", t.Key, "profile", profile.Name, "release", v.ReleaseID, "reason", "marked_bad")
		return nil
	}
	nzb, err := lib.LoadNZB(ctx, v.NZBBlobKey)
	if err != nil || len(nzb) == 0 {
		s.logger().Warn("validated release nzb unreadable; falling back", "title", t.Key, "release", v.ReleaseID, "err", err)
		return nil
	}
	return &core.Resolution{
		Title: t.Key,
		Release: core.Release{
			ID: v.ReleaseID, Name: v.ReleaseTitle, Indexer: v.Indexer, Size: v.SizeBytes,
		},
		NZB:            nzb,
		HealthVerified: true,
		ResolvedAt:     time.Now(),
	}
}

// validatedByID is the optional exact-release lookup of a ValidatedLibrary.
// *aiolib.Library implements it.
type validatedByID interface {
	ReadyReleaseByID(ctx context.Context, releaseID string) (aiolib.ValidatedRelease, error)
}

// resolvePinnedValidated serves the exact ready release a caller pinned, when
// it still belongs to this title's slot. nil falls back to the normal
// exact-release resolve.
func (s *Service) resolvePinnedValidated(ctx context.Context, lib ValidatedLibrary, t *core.Title, releaseID string) *core.Resolution {
	byID, ok := lib.(validatedByID)
	if !ok || s.isBad(releaseID) {
		return nil
	}
	v, err := byID.ReadyReleaseByID(ctx, releaseID)
	if err != nil {
		if !errors.Is(err, aiolib.ErrNotFound) {
			s.logger().Warn("pinned validated release lookup failed", "title", t.Key, "release", releaseID, "err", err)
		}
		return nil
	}
	if v.ReleaseID != releaseID || v.Season != t.Season || v.Episode != t.Episode ||
		(v.CatalogKey != int64(t.Key) && (t.ShowKey == 0 || v.CatalogKey != int64(t.ShowKey))) {
		return nil
	}
	nzb, err := lib.LoadNZB(ctx, v.NZBBlobKey)
	if err != nil || len(nzb) == 0 {
		s.logger().Warn("pinned validated release nzb unreadable; falling back", "title", t.Key, "release", releaseID, "err", err)
		return nil
	}
	return &core.Resolution{
		Title:          t.Key,
		Release:        core.Release{ID: v.ReleaseID, Name: v.ReleaseTitle, Indexer: v.Indexer, Size: v.SizeBytes},
		NZB:            nzb,
		HealthVerified: true,
		ResolvedAt:     time.Now(),
	}
}

// decayValidated reports a playback miss on a stored release so it stops being
// served and a replacement is queued.
func (s *Service) decayValidated(ctx context.Context, releaseID string) {
	lib := s.validatedLibrary()
	if lib == nil {
		return
	}
	if _, err := lib.DecayRelease(ctx, releaseID); err != nil {
		s.log.Warn("decay validated release failed", "release", releaseID, "err", err)
	}
}
