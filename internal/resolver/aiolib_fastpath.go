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
	DecayRelease(ctx context.Context, releaseID, caller, reason string) (bool, error)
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
	if pinnedValidatedRequest(req) {
		return s.resolvePinnedValidated(ctx, lib, req.Title, req.Prefer)
	}
	if req.Prefer != "" || req.PreferredOnly || len(req.Exclude) > 0 || len(req.ExcludeReleases) > 0 {
		return nil
	}
	t := req.Title
	v, err := lib.ReadyRelease(ctx, int64(t.Key), t.Season, t.Episode, profile.Name)
	if err != nil {
		if !errors.Is(err, aiolib.ErrNotFound) {
			s.log.Warn("validated release lookup failed", "title", t.Key, "err", err)
		}
		return nil
	}
	if s.isBad(v.ReleaseID) {
		return nil
	}
	nzb, err := lib.LoadNZB(ctx, v.NZBBlobKey)
	if err != nil || len(nzb) == 0 {
		s.log.Warn("validated release nzb unreadable; falling back", "title", t.Key, "release", v.ReleaseID, "err", err)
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

// pinnedValidatedRequest reports whether req is the exact pick of a pinned
// ready release (the WebDAV /ready tree) with no failover exclusions.
func pinnedValidatedRequest(req core.ResolveRequest) bool {
	pinned := req.Client.PinnedReadyRelease
	return pinned != "" && req.Prefer == pinned && len(req.Exclude) == 0 && len(req.ExcludeReleases) == 0
}

// declinePinned logs why the validated fast path left a pinned release to the
// normal resolver, so a pinned play that searches is never silent.
func (s *Service) declinePinned(t *core.Title, releaseID, reason string, err error) {
	s.logger().Debug("pinned validated release not served from store", "component", "resolver",
		"title", t.Key, "release", releaseID, "reason", reason, "err", err)
}

// resolvePinnedValidated serves the exact ready release a caller pinned, when
// it still belongs to this title's slot. nil falls back to the normal
// exact-release resolve.
func (s *Service) resolvePinnedValidated(ctx context.Context, lib ValidatedLibrary, t *core.Title, releaseID string) *core.Resolution {
	byID, ok := lib.(validatedByID)
	if !ok {
		s.declinePinned(t, releaseID, "library has no exact-release lookup", nil)
		return nil
	}
	if s.isBad(releaseID) {
		s.declinePinned(t, releaseID, "release is blocklisted", nil)
		return nil
	}
	v, err := byID.ReadyReleaseByID(ctx, releaseID)
	if err != nil {
		if !errors.Is(err, aiolib.ErrNotFound) && s.log != nil {
			s.log.Warn("pinned validated release lookup failed", "title", t.Key, "release", releaseID, "err", err)
		}
		s.declinePinned(t, releaseID, "no ready row for release", err)
		return nil
	}
	if v.ReleaseID != releaseID || v.Season != t.Season || v.Episode != t.Episode ||
		(v.CatalogKey != int64(t.Key) && (t.ShowKey == 0 || v.CatalogKey != int64(t.ShowKey))) {
		s.declinePinned(t, releaseID, "ready row does not match the title slot", nil)
		return nil
	}
	nzb, err := lib.LoadNZB(ctx, v.NZBBlobKey)
	if err != nil || len(nzb) == 0 {
		if s.log != nil {
			s.log.Warn("pinned validated release nzb unreadable; falling back", "title", t.Key, "release", releaseID, "err", err)
		}
		s.declinePinned(t, releaseID, "stored nzb unreadable", err)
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

// validatedAutoKey scopes an auto (non-pinned) playback that carries a broker
// source decision. Its full resolve keeps ranking and admission, but a candidate
// that is the aiolib-validated ready release of this slot skips the live
// Usenet health sample.
type validatedAutoKey struct{}

type validatedAutoScope struct {
	title   *core.Title
	profile string
}

// withValidatedAuto marks ctx for an auto playback whose candidates may be
// validated releases. Pinned, explicit and failover requests are not marked.
func withValidatedAuto(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile) context.Context {
	return context.WithValue(ctx, validatedAutoKey{}, validatedAutoScope{title: req.Title, profile: profile.Name})
}

// validatedAutoSkip reports whether releaseID is the ready, decodable stored
// release for the marked auto playback's slot. A decayed, blocklisted or
// unreadable row is not trusted and takes the live check.
func (s *Service) validatedAutoSkip(ctx context.Context, releaseID string) bool {
	scope, ok := ctx.Value(validatedAutoKey{}).(validatedAutoScope)
	if !ok || scope.title == nil || releaseID == "" {
		return false
	}
	lib := s.validatedLibrary()
	if lib == nil || s.isBad(releaseID) {
		return false
	}
	t := scope.title
	v, err := lib.ReadyRelease(ctx, int64(t.Key), t.Season, t.Episode, scope.profile)
	if err != nil || v.ReleaseID != releaseID {
		return false
	}
	nzb, err := lib.LoadNZB(ctx, v.NZBBlobKey)
	return err == nil && len(nzb) > 0
}

// decayValidated reports a playback miss on a stored release so it stops being
// served and a replacement is queued.
func (s *Service) decayValidated(ctx context.Context, releaseID, reason string) {
	lib := s.validatedLibrary()
	if lib == nil {
		return
	}
	if _, err := lib.DecayRelease(ctx, releaseID, "markbad", reason); err != nil {
		s.log.Warn("decay validated release failed", "release", releaseID, "err", err)
	}
}
