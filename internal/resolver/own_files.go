package resolver

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// With resolver.localFilesOnly, a title the viewer holds in a local library is
// played from that library. Ether neither lists nor switches to another
// version of it, whether or not indexers or other sources are configured.

type ownFilesKey struct{}

func ownFilesOnly(ctx context.Context) bool {
	only, _ := ctx.Value(ownFilesKey{}).(bool)
	return only
}

func otherVersion(rel core.Release) bool { return !localVersionRelease(rel) }

// ownFileReleases keeps the local copies, including copies nested under a
// different release as fallbacks. It leaves the caller's slice intact.
func ownFileReleases(results []core.Release) []core.Release {
	return slices.DeleteFunc(slices.Clone(expandReleaseFallbacks(results)), otherVersion)
}

// onlyOwnFiles returns the viewer's local files of the title when the owner
// limits such titles to them, and nothing otherwise.
func (s *Service) onlyOwnFiles(ctx context.Context, req core.ResolveRequest) []core.Release {
	if !s.resolverCfg().LocalFilesOnly {
		return nil
	}
	return s.nativeLocalFilesFor(ctx, req)
}

// OwnFiles lets playback apply the same restriction to sources it reuses
// without resolving: warm, saved and replayed ones.
func (s *Service) OwnFiles(ctx context.Context, req core.ResolveRequest) []core.Release {
	return s.onlyOwnFiles(ctx, req)
}

// passedOver reports a release that a title limited to local files cannot use.
func (s *Service) passedOver(ctx context.Context, req core.ResolveRequest, rel core.Release) bool {
	return otherVersion(rel) && len(s.onlyOwnFiles(ctx, req)) > 0
}

// resolve restricts a title with a local file to local files, so a file that
// cannot be opened fails instead of being replaced by a fetched release.
func (s *Service) resolve(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, q config.Quality, dec profileDecision) (*core.Resolution, error) {
	if len(s.onlyOwnFiles(ctx, req)) == 0 {
		return s.resolveRouted(ctx, req, profile, q, dec)
	}
	// A client can still hold the on-demand choice from an earlier menu.
	if req.Prefer == core.MoreVersionsSelector {
		req.Prefer = ""
	}
	res, err := s.resolveRouted(context.WithValue(ctx, ownFilesKey{}, true), req, profile, q, dec)
	if res == nil {
		return res, err
	}
	if otherVersion(res.Release) {
		return nil, core.ErrNotAvailable
	}
	if slices.ContainsFunc(res.Alternates, otherVersion) {
		own := *res
		own.Alternates = slices.DeleteFunc(slices.Clone(res.Alternates), otherVersion)
		res = &own
	}
	return res, err
}

// ownFileVersions reduces the version menu of a title with a local file to the
// local copies, with one of them leading as Auto. It reports false, and leaves
// the menu alone, for every other title.
func (s *Service) ownFileVersions(ctx context.Context, req core.ResolveRequest, versions []core.ReleaseVariant) ([]core.ReleaseVariant, bool) {
	if !s.resolverCfg().LocalFilesOnly || req.Title == nil || len(versions) == 0 {
		return versions, false
	}
	files := s.nativeLocalFilesFor(ctx, req)
	if len(files) == 0 {
		return versions, false
	}
	own := slices.DeleteFunc(slices.Clone(versions), func(v core.ReleaseVariant) bool {
		return otherVersion(v.Release)
	})
	if !versions[0].Auto || !otherVersion(versions[0].Release) {
		return own, true
	}
	// A pin, a remembered choice or a cold placeholder led Auto.
	ctx = forVersionMenu(core.WithLocalResponse(ctx))
	search := s.cachedSearchRequest(req.Title)
	decision := decideProfile(s.qualityCfg(), req.Client, req.User, titleTarget(req.Title, s.membershipFor(ctx, req.Title)))
	req.Client = decision.caps
	best := files[0]
	ranked, _, err := s.rankCandidatesLocal(ctx, req, search, decision.profile, files, nil, "", false)
	if ranked = s.autoVersionCandidates(req.Client, decision.profile, ranked); err == nil && len(ranked) > 0 {
		best = ranked[0].rel
	}
	auto := s.moreVersionVariant(ctx, req, best)
	auto.ID, auto.Auto = core.KindAutoVersionID, true
	own = slices.DeleteFunc(own, func(v core.ReleaseVariant) bool { return v.Release.ID == best.ID })
	return append([]core.ReleaseVariant{auto}, own...), true
}
