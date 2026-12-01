package playback

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Compile-time check that *Manager satisfies core.ValidatedProbeSource so
// frontends (such as Plex) can query cached AIO library probe metadata via
// their existing Playback reference.
var _ core.ValidatedProbeSource = (*Manager)(nil)

// SetValidatedProbes wires the AIO library cached probe metadata source.
// Passing nil disables validated probe lookups.
func (m *Manager) SetValidatedProbes(p core.ValidatedProbeCache) {
	if m == nil {
		return
	}
	m.cfgMu.Lock()
	m.validatedProbes = p
	m.cfgMu.Unlock()
}

// SetHeadTailCache wires the AIO library cached head/tail byte window source
// for playback startup reads. Passing nil disables head/tail caching.
func (m *Manager) SetHeadTailCache(c core.HeadTailCache) {
	if m == nil {
		return
	}
	m.cfgMu.Lock()
	m.headTailCache = c
	m.cfgMu.Unlock()
}

func (m *Manager) getValidatedProbes() core.ValidatedProbeCache {
	if m == nil {
		return nil
	}
	m.cfgMu.RLock()
	p := m.validatedProbes
	m.cfgMu.RUnlock()
	if p != nil {
		return p
	}
	return m.deps.ValidatedProbes
}

func (m *Manager) getHeadTailCache() core.HeadTailCache {
	if m == nil {
		return nil
	}
	m.cfgMu.RLock()
	c := m.headTailCache
	m.cfgMu.RUnlock()
	if c != nil {
		return c
	}
	return m.deps.HeadTailCache
}

// ValidatedProbeInfo implements core.ValidatedProbeSource. It returns cached
// container probe facts (codecs, audio tracks, subtitles, duration, bitrate)
// for a title with a ready validated release without touching indexers or NNTP.
func (m *Manager) ValidatedProbeInfo(ctx context.Context, user *core.User, title *core.Title, caps core.ClientCaps) (core.MediaInfo, string, bool) {
	vp := m.getValidatedProbes()
	if vp == nil || title == nil || title.Key == 0 {
		return core.MediaInfo{}, "", false
	}
	profileName := ""
	if m.deps.SelectTitleProfile != nil || m.deps.SelectProfile != nil {
		profileName = m.selectProfile(caps, user, title.Key).Name
	}
	info, releaseID, ok := vp.ReadyProbeForTitle(ctx, int64(title.Key), title.Season, title.Episode, profileName)
	if !ok || releaseID == "" || info.Estimated || !info.HasPlayableMedia() || len(info.Streams) == 0 {
		return core.MediaInfo{}, "", false
	}
	if m.titleReleaseRejected(ctx, title.Key, core.Release{ID: releaseID}) {
		return core.MediaInfo{}, "", false
	}
	if blocked, found := preloadedReleaseBlocked(ctx, releaseID); found {
		if blocked {
			return core.MediaInfo{}, "", false
		}
	} else if checker, ok := m.deps.Resolver.(core.ReleaseBlockChecker); ok {
		if blocked, err := checker.ReleaseBlocked(ctx, releaseID); err == nil && blocked {
			return core.MediaInfo{}, "", false
		}
	}
	out := core.CloneMediaInfo(info)
	out.Keyframes = nil
	return out, releaseID, true
}

func (m *Manager) validatedProbeByReleaseID(ctx context.Context, releaseID string) (core.MediaInfo, bool) {
	vp := m.getValidatedProbes()
	if vp == nil || releaseID == "" {
		return core.MediaInfo{}, false
	}
	info, ok := vp.ReadyProbeByReleaseID(ctx, releaseID)
	if !ok || info.Estimated || !info.HasPlayableMedia() || len(info.Streams) == 0 {
		return core.MediaInfo{}, false
	}
	out := core.CloneMediaInfo(info)
	out.Keyframes = nil
	return out, true
}

// validatedProbeForGeneration builds a probeCache from validated_releases.probe_json
// when the opened release matches a ready validated release with the same file
// size, allowing playback startup to skip cold NativeProbe/ffprobe round-trips
// and reuse the cached container seek index.
func (m *Manager) validatedProbeForGeneration(ctx context.Context, s *session, res *core.Resolution, size int64) *probeCache {
	vp := m.getValidatedProbes()
	if vp == nil || res == nil || res.Release.ID == "" || size <= 0 {
		return nil
	}
	info, ok := vp.ReadyProbeByReleaseID(ctx, res.Release.ID)
	if !ok || info.Estimated || !info.HasPlayableMedia() || len(info.Streams) == 0 {
		return nil
	}
	if info.Size != size {
		return nil
	}
	if s != nil && s.caps.Protocol == "vela" && info.Duration <= 0 {
		return nil
	}
	points := indexPointsOf(info.Keyframes)
	cloned := core.CloneMediaInfo(info)
	cloned.Keyframes = nil
	return &probeCache{
		releaseID:     res.Release.ID,
		info:          cloned,
		points:        points,
		needsAugment:  true,
		fromValidated: true,
	}
}

type headTailCachedMarker interface {
	HeadTailCached() bool
}

// wrapHeadTailSource overlays cached head/tail byte windows from blobcache onto
// src when the underlying engine did not already attach them. If the blobs were
// evicted or absent, src is returned unchanged so reads fall back to NNTP.
func (m *Manager) wrapHeadTailSource(ctx context.Context, res *core.Resolution, src core.MediaSource) core.MediaSource {
	htc := m.getHeadTailCache()
	if htc == nil || res == nil || res.Release.ID == "" || src == nil || src.Size() <= 0 {
		return src
	}
	if marker, ok := src.(headTailCachedMarker); ok && marker.HeadTailCached() {
		return src
	}
	if _, isArchive := src.(core.ArchiveVolumeSource); isArchive {
		return src
	}
	win, err := htc.OpenHeadTail(ctx, res.Release.ID, src.Size())
	if err != nil || win == nil {
		return src
	}
	return &headTailMediaSource{inner: src, win: win}
}

type headTailMediaSource struct {
	inner     core.MediaSource
	win       core.HeadTailWindow
	closeOnce sync.Once
	closeErr  error
}

func (s *headTailMediaSource) Size() int64       { return s.inner.Size() }
func (s *headTailMediaSource) Name() string      { return s.inner.Name() }
func (s *headTailMediaSource) ReleaseID() string { return s.inner.ReleaseID() }

func (s *headTailMediaSource) HeadTailCached() bool { return s.win != nil }

func (s *headTailMediaSource) Close() error {
	s.closeOnce.Do(func() {
		winErr := s.win.Close()
		innerErr := s.inner.Close()
		if innerErr != nil {
			s.closeErr = innerErr
		} else {
			s.closeErr = winErr
		}
	})
	return s.closeErr
}

func (s *headTailMediaSource) readWith(ctx context.Context, p []byte, off int64, fetch func(context.Context, []byte, int64) (int, error)) (int, error) {
	if off < 0 {
		return fetch(ctx, p, off)
	}
	size := s.inner.Size()
	if off >= size {
		return 0, io.EOF
	}
	want := p
	if rem := size - off; int64(len(want)) > rem {
		want = want[:rem]
	}
	n, _, err := s.win.ReadThrough(ctx, want, off, fetch)
	if err != nil {
		return n, err
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (s *headTailMediaSource) ReadAt(p []byte, off int64) (int, error) {
	return s.readWith(context.Background(), p, off, func(_ context.Context, dst []byte, foff int64) (int, error) {
		return s.inner.ReadAt(dst, foff)
	})
}

func (s *headTailMediaSource) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	return s.readWith(ctx, p, off, func(fctx context.Context, dst []byte, foff int64) (int, error) {
		if cr, ok := s.inner.(core.ContextReaderAt); ok {
			return cr.ReadAtContext(fctx, dst, foff)
		}
		return s.inner.ReadAt(dst, foff)
	})
}

func (s *headTailMediaSource) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	return s.readWith(ctx, p, off, func(fctx context.Context, dst []byte, foff int64) (int, error) {
		if mr, ok := s.inner.(core.MetadataReaderAt); ok {
			return mr.ReadMetadataAtContext(fctx, dst, foff)
		}
		if cr, ok := s.inner.(core.ContextReaderAt); ok {
			return cr.ReadAtContext(fctx, dst, foff)
		}
		return s.inner.ReadAt(dst, foff)
	})
}

func (s *headTailMediaSource) ReadAtPrefetchContext(ctx context.Context, p []byte, off int64) (int, error) {
	return s.readWith(ctx, p, off, func(fctx context.Context, dst []byte, foff int64) (int, error) {
		if pr, ok := s.inner.(core.PrefetchReaderAt); ok {
			return pr.ReadAtPrefetchContext(fctx, dst, foff)
		}
		if cr, ok := s.inner.(core.ContextReaderAt); ok {
			return cr.ReadAtContext(fctx, dst, foff)
		}
		return s.inner.ReadAt(dst, foff)
	})
}

func (s *headTailMediaSource) SetPlaybackDuration(d time.Duration) {
	if ps, ok := s.inner.(core.PlaybackDurationSetter); ok {
		ps.SetPlaybackDuration(d)
	}
}

func (s *headTailMediaSource) SetDamageHandler(fn func(int64, int64) bool) {
	if dr, ok := s.inner.(core.DamageReporter); ok {
		dr.SetDamageHandler(fn)
	}
}

func (s *headTailMediaSource) SetRepairHandler(fn func(core.RepairEvent) core.RepairWindow) {
	if rr, ok := s.inner.(core.RepairReporter); ok {
		rr.SetRepairHandler(fn)
	}
}

func (s *headTailMediaSource) Origin() string {
	if o, ok := s.inner.(core.OriginSource); ok {
		return o.Origin()
	}
	return ""
}

func (s *headTailMediaSource) ResolvedArchiveMember() bool {
	if r, ok := s.inner.(core.ResolvedMemberSource); ok {
		return r.ResolvedArchiveMember()
	}
	return false
}
