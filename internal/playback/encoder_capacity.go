package playback

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// preferVideoCopy holds the primary while verifying compatible alternatives
// within the existing alternate preparation budget.
func (m *Manager) preferVideoCopy(ctx context.Context, s *session, profile core.QualityProfile, primary *generation, tried []string) *generation {
	mode, videoOff := m.config().Resolver.PreferDirectVersions, m.videoOff(s.caps)
	if mode == "off" && !videoOff {
		return nil
	}
	// A disc open keeps the authored disc it resolved. A video file that copies
	// video has no menus: swapping one in fails the disc session as
	// feature_unavailable. Phone and tablet viewports cap the height below the
	// disc's 1080p (an iPad sends 1366x1024), so the disc always "needs" a video
	// encode there; the BD-J and menu paths scale their own output instead.
	if core.DiscNavigation(ctx) {
		return nil
	}
	selection, explicit := core.PlaybackSourceDecision(ctx)
	opts := selection.Options
	if !explicit || (!opts.DirectPlay && !opts.DirectStream) {
		return nil
	}
	// Source-specific track selections cannot be applied to another file.
	if opts.SubtitleStream >= 0 || opts.AudioStream >= 0 {
		return nil
	}
	if m.deps.Transcoder == nil || m.deps.FetchNZB == nil || primary.res == nil ||
		s.exact || !isAutoVersionSelector(s.prefer) ||
		s.caps.Download || s.caps.BroadcastBitrateKbps > 0 || core.IsBackgroundAnalysis(ctx) {
		return nil
	}

	decide := selection.Decide
	if decide == nil {
		decide = func(info core.MediaInfo, _ *core.Resolution) core.Decision {
			return m.deps.Transcoder.Decide(info, s.caps, opts)
		}
	}
	info := primary.infoSnapshot()
	d := decide(info, primary.res)
	// Subtitle burn-in is part of the requested output. Keep the selected
	// source when the encoder is needed to render its subtitle track.
	// A strict pin, or a preferred release that is playing, is not replaced.
	if d.Kind == "" || d.Kind == core.DecisionDirectPlay || d.BurnSubtitles || !d.EncodesVideo(info) || m.ownerChoiceCovers(s, primary.releaseID()) {
		return nil
	}
	if !videoOff {
		budget, _ := m.deps.Transcoder.(interface{ VideoEncoderBusy(string) bool })
		if budget == nil || !budget.VideoEncoderBusy(s.caps.MultiviewGroup) {
			releaseID := primary.releaseID()
			if reader, ok := m.deps.Resolver.(viewerChoiceReader); ok && releaseID != "" &&
				reader.ActiveViewerChoiceRelease(core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user, Prefer: s.prefer}) == releaseID {
				return nil
			}
			if mode == "only" && s.caps.PreferredSourceHeight < 720 {
				// An output cap can require encoding even when the device
				// supports the source. Use the negotiated device capabilities
				// with the delivery limits cleared to distinguish the two.
				compatOpts := opts
				compatOpts.MaxBitrateKbps, compatOpts.MaxHeight, compatOpts.MaxWidth = 0, 0, 0
				compat := transcode.Decide(info, s.caps.SourceCompatibilityCaps(), compatOpts, transcode.Policy{})
				if compat.Kind != "" && !compat.EncodesVideo(info) {
					return nil
				}
			}
		}
	}
	canCopy := func(info core.MediaInfo, res *core.Resolution) bool {
		if v := info.Video(); v == nil || v.Codec == "" ||
			profile.MinHeight > 0 && warmResolutionHeight(v.Width, v.Height) < profile.MinHeight {
			return false
		}
		d := decide(info, res)
		return (opts.DirectPlay && d.Kind == core.DecisionDirectPlay) ||
			(opts.DirectStream && d.Kind != "" && d.Kind != core.DecisionDirectPlay && d.VideoCopy)
	}

	ctx, cancel := context.WithTimeout(withDeferredGenerationFills(ctx), 3*time.Second)
	defer cancel()
	ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
	estimator, _ := m.deps.Resolver.(interface {
		EstimateReleaseMedia(*core.Title, core.Release, []string) core.MediaInfo
	})
	alternates := primary.res.Alternates
	if ranked, ok := m.deps.Resolver.(interface {
		PlaybackAlternates(context.Context, core.ResolveRequest, core.QualityProfile, *core.Resolution) []core.Release
	}); ok {
		user := m.effectiveResolveUser(ctx, s.user)
		req := core.ResolveRequest{Title: s.title, Client: s.caps, User: &user, Exclude: tried}
		alternates = ranked.PlaybackAlternates(ctx, req, profile, primary.res)
	}
	attempts := 0
	for _, alt := range alternates {
		if ctx.Err() != nil || attempts >= 3 {
			break
		}
		if alt.ID == "" || alt.ID == primary.releaseID() || slices.Contains(tried, alt.ID) ||
			alt.Info.Edition != primary.res.Release.Info.Edition {
			continue
		}
		m.mu.Lock()
		failed := m.openFailures[s.ident.key][alt.ID]
		m.mu.Unlock()
		if failed {
			continue
		}
		facts, probed := m.cachedReleaseProbe(ctx, alt)
		if !probed {
			if estimator == nil {
				continue
			}
			facts = estimator.EstimateReleaseMedia(s.title, alt, s.user.AudioLanguages)
		}
		if !canCopy(facts, &core.Resolution{Release: alt}) || !releaseMatchesTitle(alt, s.title) {
			continue
		}
		if m.releaseBlocked(ctx, alt.ID) || m.titleReleaseRejected(ctx, s.ident.key, alt) ||
			m.releaseNamesakeRejected(ctx, s, alt) {
			continue
		}
		attempts++
		payload, err := m.deps.FetchNZB(ctx, alt)
		if err != nil || len(payload) == 0 {
			continue
		}
		res := core.Resolution{
			Title: primary.res.Title, VersionSelector: primary.res.VersionSelector,
			Release: alt, NZB: payload, ResolvedAt: m.now(),
			Alternates: []core.Release{primary.res.Release},
		}
		for _, candidate := range primary.res.Alternates {
			if candidate.ID != alt.ID {
				res.Alternates = append(res.Alternates, candidate)
			}
		}
		g, err := m.openGeneration(ctx, s, &res, func(size int64) core.MediaInfo {
			facts.Size = size
			return facts
		}, m.persistedProbe(ctx, s.ident.userID, s.ident.key, alt.ID, payload))
		if err != nil {
			continue
		}
		verified := g.infoSnapshot()
		if ctx.Err() == nil && !verified.Estimated && canCopy(verified, g.res) && !m.knownHardSubbed(ctx, g) &&
			probedRequiredAudioRejection(profile, s.title, alt, verified, false) == "" &&
			m.probedAudioAcceptable(s, profile, verified) {
			m.log.Info("selected alternate that copies video", "session", s.id, "release", alt.ID)
			return g
		}
		m.dropGeneration(g)
	}
	return nil
}
