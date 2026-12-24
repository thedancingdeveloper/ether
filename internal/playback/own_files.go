package playback

import (
	"context"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// The resolver limits some titles to the viewer's local files. Playback also
// reuses sources without resolving, and applies the same limit to those.
type ownFilesResolver interface {
	OwnFiles(context.Context, core.ResolveRequest) []core.Release
}

func (m *Manager) ownFiles(ctx context.Context, s *session) []core.Release {
	r, ok := m.deps.Resolver.(ownFilesResolver)
	if !ok || s.title == nil {
		return nil
	}
	u := m.effectiveResolveUser(ctx, s.user)
	return r.OwnFiles(ctx, core.ResolveRequest{Title: s.title, Client: s.caps, User: &u})
}

func isOwnFile(r core.Release) bool {
	return strings.HasPrefix(r.GUID, "local-file:") || r.GrantedLocalFile()
}

func isOtherSource(r core.Release) bool { return !isOwnFile(r) }

// ownSource drops a reused source, or its fallbacks, that the limit excludes.
func (m *Manager) ownSource(ctx context.Context, s *session, res *core.Resolution) *core.Resolution {
	if res == nil || isOwnFile(res.Release) && !slices.ContainsFunc(res.Alternates, isOtherSource) {
		return res
	}
	if len(m.ownFiles(ctx, s)) == 0 {
		return res
	}
	if isOtherSource(res.Release) {
		return nil
	}
	own := *res
	own.Alternates = slices.DeleteFunc(slices.Clone(res.Alternates), isOtherSource)
	return &own
}

// keepOwnChoice treats a stored or listed choice of another source as Auto.
func (m *Manager) keepOwnChoice(ctx context.Context, s *session) {
	offered := s.offer.Release.ID != ""
	if !offered && (isAutoVersionSelector(s.prefer) ||
		s.prefer != core.MoreVersionsSelector && core.IsExplicitVersionSlotSelector(s.prefer)) {
		return
	}
	if offered && isOwnFile(s.offer.Release) {
		return
	}
	files := m.ownFiles(ctx, s)
	if len(files) == 0 || !offered && slices.ContainsFunc(files, func(r core.Release) bool { return r.ID == s.prefer }) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.offer = core.VersionOffer{}
	s.prefer, s.exact = "", false
}
