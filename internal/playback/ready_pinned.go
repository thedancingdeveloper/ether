package playback

import (
	"context"
	"errors"
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
)

// readySizeMismatchError is an opened ready source whose byte length is not
// the size the WebDAV tree advertised.
type readySizeMismatchError struct {
	advertised, actual int64
}

func (e *readySizeMismatchError) Error() string {
	return fmt.Sprintf("opened size %d differs from advertised size %d", e.actual, e.advertised)
}

// selectPinnedReady opens exactly the release and NZB a WebDAV ready file is
// bound to. It skips prepared, remembered and warm sources and alternates:
// the resolver fetches only that NZB, and any failure, including an opened
// size that differs from the advertised one, fails closed as a
// PinnedReleaseError and is reported to the ready source.
func (m *Manager) selectPinnedReady(ctx context.Context, s *session, profile core.QualityProfile, admit func(*generation) error) (*generation, error) {
	pin := s.caps.PinnedReady
	fail := func(reason string, actual int64, cause error) error {
		if ctx.Err() == nil {
			m.readyFailure(ctx, core.ReadyFeedback{ReleaseID: pin.ReleaseID, NZBSHA: pin.NZBSHA, Reason: reason, AdvertisedSize: pin.AdvertisedSize, ActualSize: actual})
		}
		var pinErr *core.PinnedReleaseError
		if errors.As(cause, &pinErr) {
			return pinErr
		}
		return &core.PinnedReleaseError{Release: pin.ReleaseID, Reason: OwnerError(cause), Cause: cause}
	}
	u := m.effectiveResolveUser(ctx, s.user)
	res, err := m.deps.Resolver.Resolve(core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback), core.ResolveRequest{Title: s.title, Client: s.caps, User: &u, Prefer: pin.ReleaseID, PreferredOnly: true})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err == nil && (res == nil || res.Release.ID != pin.ReleaseID) {
		err = fmt.Errorf("%w: resolver returned another release", core.ErrNotAvailable)
	}
	if err != nil {
		return nil, fail(core.ReadyFeedbackHealth, 0, err)
	}
	exact := *res
	exact.Alternates = nil
	fallback := func(size int64) core.MediaInfo {
		info := EstimateInfo(s.title, s.caps, profile)
		info.Size = size
		return info
	}
	g, err := m.openGeneration(withDeferredGenerationFills(core.WithOwnerPinnedRelease(ctx, pin.ReleaseID)), s, &exact, fallback)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var mismatch *readySizeMismatchError
		if errors.As(err, &mismatch) {
			m.log.Warn("ready source size differs from advertised size; not streaming", "session", s.id, "release", pin.ReleaseID, "advertised", mismatch.advertised, "actual", mismatch.actual)
			return nil, fail(core.ReadyFeedbackSizeMismatch, mismatch.actual, err)
		}
		return nil, fail(core.ReadyFeedbackHealth, 0, err)
	}
	if admit != nil {
		if err := admit(g); err != nil {
			m.dropGeneration(g)
			return nil, err
		}
	}
	m.startGenerationFills(g)
	return g, nil
}

// readyFailure reports a pinned ready failure through Deps.ReadyFailure.
func (m *Manager) readyFailure(ctx context.Context, fb core.ReadyFeedback) {
	if m.deps.ReadyFailure != nil {
		m.deps.ReadyFailure(context.WithoutCancel(ctx), fb)
	}
}
