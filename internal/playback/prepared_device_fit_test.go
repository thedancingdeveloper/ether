package playback

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type preparedDeviceResolver struct {
	*fakeResolver
	ranker *resolver.Service
}

func (r preparedDeviceResolver) BetterPreparedReleases(ctx context.Context, req core.ResolveRequest, profile core.QualityProfile, primary *core.Resolution) []core.Release {
	return r.ranker.BetterPreparedReleases(ctx, req, profile, primary)
}

func TestPreparedAutoRanksRokuFitBeforeOpenAndAdoptsEchoedRelease(t *testing.T) {
	const runtime = 136 * time.Minute
	remux := mkv("uhd", 81<<30, runtime)
	remux.Height, remux.Codec, remux.DV = 2160, "hevc", true
	hd := mkv("hd", 3<<30, runtime)
	hd.BitrateKbps = 3200
	h := newHarness(t, []*fakeRelease{remux, hd}, []string{remux.ID, hd.ID})
	profile := core.QualityProfile{MaxHeight: 2160, AllowHDR: true, AllowDolbyVision: true}
	h.m.deps.SelectProfile = func(core.ClientCaps, *core.User, string) core.QualityProfile { return profile }
	ranker := resolver.New(nil, nil, nil, h.cfg, resolver.Options{})
	t.Cleanup(func() { _ = ranker.Close() })
	h.m.deps.Resolver = preparedDeviceResolver{h.resolver, ranker}
	for i, name := range []string{"The.Signal.1999.2160p.BluRay.REMUX.DV.HEVC-GRP", "The.Signal.1999.1080p.WEB-DL.H264-GRP"} {
		r := &h.resolver.candidates[i]
		r.Name, r.Info, r.Size = name, releaseparse.Parse(name), h.engine.releases[r.ID].Size
	}
	h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
		return []byte("nzb-" + r.ID), nil
	}
	caps := defaultCaps("roku")
	caps.Protocol, caps.Product, caps.Containers = "plex", "Plex for Roku", []string{"mkv"}
	warmCaps := caps
	warmCaps.MaxHeight, warmCaps.VideoCodecs, warmCaps.DolbyVision = 2160, []string{"h264", "hevc"}, true
	if !h.m.Prewarm(t.Context(), owner, movieKey, warmCaps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("warmup skipped")
	}
	waitWarm(t, h, owner.ID, caps.ClientID, movieKey)
	before := h.engine.openCount()
	prep, err := h.m.PrepareSurface(t.Context(), owner, movieKey, caps, core.KindAutoVersionID, false)
	if err != nil {
		t.Fatal(err)
	}
	if prep.Resolution.Release.ID != hd.ID {
		t.Fatalf("prepared %s, want %s", prep.Resolution.Release.ID, hd.ID)
	}
	h.engine.mu.Lock()
	opened := slices.Clone(h.engine.opens[before:])
	h.engine.mu.Unlock()
	if !slices.Equal(opened, []string{hd.ID}) {
		t.Fatalf("opened %v after prewarm, want just %s", opened, hd.ID)
	}
	if h.resolver.callCount() != 1 {
		t.Fatal("play repeated live discovery")
	}

	// The next request names the concrete release that preparation chose.
	part := sessions.PartSources{Playback: h.m}
	started, err := part.Prepare(t.Context(), owner, movieKey, caps, hd.ID, false, 0)
	if err != nil || started.ID != prep.ID || h.engine.openCount() != before+1 {
		t.Fatalf("echoed release rebuilt source: prepared=%s started=%v opens=%d err=%v", prep.ID, started, h.engine.openCount()-before, err)
	}
	opts := core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}
	if d := transcode.Decide(started.Info, caps, opts, transcode.Policy{}); d.Kind != core.DecisionDirectPlay {
		t.Fatalf("fitting H.264 should direct play: %+v", d)
	}
	caps.MaxHeight, caps.MaxBitrateKbps = 720, 4000
	if d := transcode.Decide(started.Info, caps, opts, transcode.Policy{}); !d.EncodesVideo(started.Info) {
		t.Fatalf("1080p must encode under the 720p limit: %+v", d)
	}
}

func TestRememberedSourceWithLowerBitrateCapDoesNotSearchAgain(t *testing.T) {
	release := mkv("hd", 2<<30, 2*time.Hour)
	release.BitrateKbps = 5000
	h := newHarness(t, []*fakeRelease{release}, []string{release.ID})
	ps := h.prepare(owner, movieKey, "roku")
	h.m.Stop(ps.ID)
	caps := defaultCaps("roku")
	caps.MaxBitrateKbps = 4000
	ps, err := h.m.Prepare(t.Context(), owner, movieKey, caps)
	if err != nil || ps.Resolution.Release.ID != release.ID || h.resolver.callCount() != 1 {
		t.Fatalf("remembered release = %v, resolves = %d, err = %v", ps, h.resolver.callCount(), err)
	}
}
