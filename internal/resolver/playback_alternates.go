package resolver

import (
	"context"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// PlaybackAlternates ranks candidates already known for this title. A warm
// or remembered source can have no alternates attached to its resolution.
func (s *Service) PlaybackAlternates(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, primary *core.Resolution) []core.Release {
	const maxPool = 128
	search := s.cachedSearchRequest(req.Title)
	cached, _ := s.peekSearchCache(searchCacheKey(search))
	libraryReq := req
	libraryReq.Exclude = nil
	library, _, _, _ := s.libraryCandidates(ctx, libraryReq, search, profile, "", nil, true)

	pool := []core.Release{primary.Release}
	seen := map[string]bool{primary.Release.ID: true}
	for _, releases := range [][]core.Release{primary.Alternates, library, cached} {
		for _, r := range releases {
			if ctx.Err() != nil || len(pool) >= maxPool {
				break
			}
			if r.ID == "" || seen[r.ID] || r.Info.Edition != primary.Release.Info.Edition || slices.Contains(req.Exclude, r.ID) {
				continue
			}
			seen[r.ID] = true
			pool = append(pool, r)
		}
	}
	ranked, _, err := s.rankCandidatesLocal(core.WithLocalResponse(ctx), req, search, profile, pool, nil, "", false)
	if err != nil {
		return nil
	}

	baseline := candidate{langOK: true}
	for _, c := range ranked {
		if c.rel.ID == primary.Release.ID {
			baseline = c
			break
		}
	}
	var alternates []core.Release
	for _, c := range ranked {
		if c.rel.ID == primary.Release.ID || c.fallback || c.belowScore || c.identityWeak && !baseline.identityWeak ||
			c.policy.Fallback > baseline.policy.Fallback || !c.langOK && baseline.langOK || c.trackPreference < baseline.trackPreference {
			continue
		}
		alternates = append(alternates, c.rel)
	}
	return alternates
}
