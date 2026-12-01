package aiolib

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"sync"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
)

// Compile-time assertions that *Library satisfies the play-time probe and
// head/tail cache contracts consumed by internal/playback and internal/stream.
var (
	_ core.ValidatedProbeCache = (*Library)(nil)
	_ core.HeadTailCache       = (*Library)(nil)
)

// ReadyReleaseByReleaseID returns the newest ready validated_releases row for
// releaseID, or ErrNotFound if absent, decayed, or failed.
func (s *Store) ReadyReleaseByReleaseID(ctx context.Context, releaseID string) (ValidatedRelease, error) {
	if s == nil || releaseID == "" {
		return ValidatedRelease{}, ErrNotFound
	}
	v, err := scanRelease(s.db.QueryRowContext(ctx,
		`SELECT `+releaseCols+` FROM validated_releases WHERE release_id=? AND status=? ORDER BY checked_at DESC, id DESC LIMIT 1`,
		releaseID, ReleaseReady))
	if errors.Is(err, sql.ErrNoRows) {
		return ValidatedRelease{}, ErrNotFound
	}
	return v, err
}

// ReadyReleaseForSlot returns a ready validated release for the given title/
// episode slot. When profile is non-empty it matches that exact quality profile
// (consistent with the resolver fast-path). When profile is empty it prefers an
// unprofiled ready row and otherwise returns the most recently checked ready
// row for the slot.
func (s *Store) ReadyReleaseForSlot(ctx context.Context, catalogKey int64, season, episode int, profile string) (ValidatedRelease, error) {
	if s == nil || catalogKey == 0 {
		return ValidatedRelease{}, ErrNotFound
	}
	if profile != "" {
		return s.ReadyRelease(ctx, catalogKey, season, episode, profile)
	}
	v, err := scanRelease(s.db.QueryRowContext(ctx,
		`SELECT `+releaseCols+` FROM validated_releases WHERE catalog_key=? AND season=? AND episode=? AND status=? ORDER BY CASE WHEN quality_profile='' THEN 0 ELSE 1 END, checked_at DESC, id DESC LIMIT 1`,
		catalogKey, season, episode, ReleaseReady))
	if errors.Is(err, sql.ErrNoRows) {
		return ValidatedRelease{}, ErrNotFound
	}
	return v, err
}

func probeInfoFromRelease(rel ValidatedRelease) (core.MediaInfo, bool) {
	if rel.Status != ReleaseReady || rel.ProbeJSON == "" {
		return core.MediaInfo{}, false
	}
	cached, err := DecodeProbeJSON(rel.ProbeJSON)
	if err != nil || cached == nil {
		return core.MediaInfo{}, false
	}
	info := cached.Info
	if info.BitrateKbps <= 0 && info.Size > 0 && info.Duration > 0 {
		info.BitrateKbps = int(float64(info.Size) * 8 / info.Duration.Seconds() / 1000)
	}
	return info, true
}

// ReadyProbeForTitle returns cached container probe metadata (with Keyframes
// populated from SeekIndex when present) and the release ID for a ready
// validated release matching (catalogKey, season, episode, profile).
func (l *Library) ReadyProbeForTitle(ctx context.Context, catalogKey int64, season, episode int, profile string) (core.MediaInfo, string, bool) {
	if l == nil || l.Store == nil || catalogKey == 0 {
		return core.MediaInfo{}, "", false
	}
	rel, err := l.Store.ReadyReleaseForSlot(ctx, catalogKey, season, episode, profile)
	if err != nil {
		l.logger().Debug("aiolib: probe metadata cache miss",
			"catalog_key", catalogKey,
			"season", season,
			"episode", episode,
			"profile", profile,
			"reason", "no_ready_release",
		)
		return core.MediaInfo{}, "", false
	}
	info, ok := probeInfoFromRelease(rel)
	if !ok {
		l.logger().Debug("aiolib: probe metadata cache miss",
			"catalog_key", catalogKey,
			"season", season,
			"episode", episode,
			"release_id", rel.ReleaseID,
			"reason", "probe_unavailable_or_stale",
		)
		return core.MediaInfo{}, "", false
	}
	l.logger().Debug("aiolib: probe metadata cache hit",
		"catalog_key", catalogKey,
		"season", season,
		"episode", episode,
		"release_id", rel.ReleaseID,
		"container", info.Container,
		"seek_points", len(info.Keyframes),
	)
	return info, rel.ReleaseID, true
}

// ReadyProbeByReleaseID returns cached container probe metadata (with Keyframes
// populated from SeekIndex when present) for a ready validated release matching
// releaseID.
func (l *Library) ReadyProbeByReleaseID(ctx context.Context, releaseID string) (core.MediaInfo, bool) {
	if l == nil || l.Store == nil || releaseID == "" {
		return core.MediaInfo{}, false
	}
	rel, err := l.Store.ReadyReleaseByReleaseID(ctx, releaseID)
	if err != nil {
		l.logger().Debug("aiolib: probe metadata cache miss",
			"release_id", releaseID,
			"reason", "no_ready_release",
		)
		return core.MediaInfo{}, false
	}
	info, ok := probeInfoFromRelease(rel)
	if !ok {
		l.logger().Debug("aiolib: probe metadata cache miss",
			"release_id", releaseID,
			"reason", "probe_unavailable_or_stale",
		)
		return core.MediaInfo{}, false
	}
	l.logger().Debug("aiolib: probe metadata cache hit",
		"release_id", releaseID,
		"container", info.Container,
		"seek_points", len(info.Keyframes),
	)
	return info, true
}

// OpenHeadTail opens the cached head and/or tail byte windows from ProbeBlobs
// for a ready validated release. If the release is absent, not ready, has a
// mismatched file size, or both blobs were evicted from /cache, OpenHeadTail
// returns (nil, nil) so callers transparently read from NNTP.
func (l *Library) OpenHeadTail(ctx context.Context, releaseID string, fileSize int64) (core.HeadTailWindow, error) {
	if l == nil || l.Store == nil || l.ProbeBlobs == nil || releaseID == "" || fileSize <= 0 {
		return nil, nil
	}
	rel, err := l.Store.ReadyReleaseByReleaseID(ctx, releaseID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			l.logger().Debug("aiolib: probe head/tail cache miss", "release_id", releaseID, "reason", "not_ready")
			return nil, nil
		}
		return nil, err
	}
	if rel.HeadBlobKey == "" && rel.TailBlobKey == "" {
		l.logger().Debug("aiolib: probe head/tail cache miss", "release_id", releaseID, "reason", "no_blob_keys")
		return nil, nil
	}

	var (
		hasProbe           bool
		expectedHeadLen    int64
		expectedTailOffset int64
		expectedTailLen    int64
	)
	if rel.ProbeJSON != "" {
		if cached, err := DecodeProbeJSON(rel.ProbeJSON); err == nil && cached != nil {
			if cached.FileSize > 0 && cached.FileSize != fileSize {
				// Do not serve cached bytes for a different file size.
				l.logger().Debug("aiolib: probe head/tail cache miss",
					"release_id", releaseID,
					"reason", "size_mismatch",
					"cached_size", cached.FileSize,
					"requested_size", fileSize,
				)
				return nil, nil
			}
			hasProbe = true
			expectedHeadLen = cached.HeadLength
			expectedTailOffset = cached.TailOffset
			expectedTailLen = cached.TailLength
		}
	}

	var (
		head       blobcache.ByteSource
		headLen    int64
		tail       blobcache.ByteSource
		tailOffset int64
		tailLen    int64
		sharedTail bool
	)

	if rel.HeadBlobKey != "" {
		src, err := l.ProbeBlobs.Open(blobcache.Ref(rel.HeadBlobKey))
		if err == nil && src != nil {
			sz := src.Size()
			if sz > 0 && sz <= fileSize && (!hasProbe || expectedHeadLen <= 0 || sz == expectedHeadLen) {
				head = src
				headLen = sz
			} else {
				_ = src.Close()
			}
		}
	}

	if rel.TailBlobKey != "" {
		if rel.TailBlobKey == rel.HeadBlobKey && head != nil {
			computedOff := fileSize - headLen
			if !hasProbe || (expectedTailLen == headLen && expectedTailOffset == computedOff) {
				tail = head
				tailOffset = computedOff
				tailLen = headLen
				sharedTail = true
			}
		} else {
			src, err := l.ProbeBlobs.Open(blobcache.Ref(rel.TailBlobKey))
			if err == nil && src != nil {
				sz := src.Size()
				computedOff := fileSize - sz
				if sz > 0 && sz <= fileSize && computedOff >= 0 && (!hasProbe || expectedTailLen <= 0 || (sz == expectedTailLen && expectedTailOffset == computedOff)) {
					tail = src
					tailOffset = computedOff
					tailLen = sz
				} else {
					_ = src.Close()
				}
			}
		}
	}

	if head == nil && tail == nil {
		l.logger().Debug("aiolib: probe head/tail cache miss", "release_id", releaseID, "reason", "evicted_or_missing")
		return nil, nil
	}
	l.logger().Debug("aiolib: probe head/tail cache hit",
		"release_id", releaseID,
		"head_bytes", headLen,
		"tail_bytes", tailLen,
		"shared_tail", sharedTail,
	)
	return &headTailWindow{
		releaseID:  releaseID,
		log:        l.logger(),
		fileSize:   fileSize,
		head:       head,
		headLen:    headLen,
		tail:       tail,
		tailOffset: tailOffset,
		tailLen:    tailLen,
		sharedTail: sharedTail,
	}, nil
}

type headTailWindow struct {
	releaseID string
	log       *slog.Logger
	fileSize  int64

	mu         sync.RWMutex
	closed     bool
	head       blobcache.ByteSource
	headLen    int64
	tail       blobcache.ByteSource
	tailOffset int64
	tailLen    int64
	sharedTail bool
}

func (w *headTailWindow) readHead(dst []byte, off int64) bool {
	w.mu.RLock()
	if w.closed || w.head == nil || off < 0 || off+int64(len(dst)) > w.headLen {
		w.mu.RUnlock()
		return false
	}
	src := w.head
	err := readFullBlobAt(src, dst, off)
	w.mu.RUnlock()
	if err == nil {
		return true
	}
	// Evicted/corrupted blob on disk: drop it and fall back to NNTP.
	w.dropHead(src)
	return false
}

func (w *headTailWindow) readTail(dst []byte, off int64) bool {
	w.mu.RLock()
	if w.closed || w.tail == nil || off < w.tailOffset || off+int64(len(dst)) > w.tailOffset+w.tailLen {
		w.mu.RUnlock()
		return false
	}
	src := w.tail
	relOff := off - w.tailOffset
	err := readFullBlobAt(src, dst, relOff)
	w.mu.RUnlock()
	if err == nil {
		return true
	}
	w.dropTail(src)
	return false
}

func (w *headTailWindow) dropHead(failed blobcache.ByteSource) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.head != failed {
		return
	}
	if w.log != nil {
		w.log.Debug("aiolib: probe head blob dropped on read error; falling back to nntp", "release_id", w.releaseID)
	}
	w.head = nil
	w.headLen = 0
	if w.sharedTail && w.tail == failed {
		w.tail = nil
		w.tailOffset = 0
		w.tailLen = 0
		w.sharedTail = false
	}
	_ = failed.Close()
}

func (w *headTailWindow) dropTail(failed blobcache.ByteSource) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.tail != failed {
		return
	}
	if w.log != nil {
		w.log.Debug("aiolib: probe tail blob dropped on read error; falling back to nntp", "release_id", w.releaseID)
	}
	w.tail = nil
	w.tailOffset = 0
	w.tailLen = 0
	if w.sharedTail && w.head == failed {
		w.head = nil
		w.headLen = 0
		w.sharedTail = false
	}
	_ = failed.Close()
}

func (w *headTailWindow) bounds() (hasHead bool, headLen int64, hasTail bool, tailOffset, tailEnd int64) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	if w.closed {
		return false, 0, false, 0, 0
	}
	hasHead = w.head != nil && w.headLen > 0
	headLen = w.headLen
	hasTail = w.tail != nil && w.tailLen > 0
	tailOffset = w.tailOffset
	tailEnd = w.tailOffset + w.tailLen
	return
}

func (w *headTailWindow) ReadThrough(ctx context.Context, p []byte, off int64, fetch func(context.Context, []byte, int64) (int, error)) (int, bool, error) {
	if len(p) == 0 {
		return 0, true, nil
	}
	if off < 0 {
		return 0, false, errors.New("aiolib: negative offset")
	}
	if off >= w.fileSize {
		return 0, true, io.EOF
	}
	end := min(off+int64(len(p)), w.fileSize)
	pos := off
	fromCacheOnly := true

	for pos < end {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return int(pos - off), fromCacheOnly, err
			}
		}
		bufOff := pos - off
		rem := end - pos
		hasHead, headLen, hasTail, tailOffset, tailEnd := w.bounds()

		if hasHead && pos < headLen {
			take := min(rem, headLen-pos)
			if w.readHead(p[bufOff:bufOff+take], pos) {
				pos += take
				continue
			}
			// Head failed/dropped; re-evaluate this position.
			continue
		}

		if hasTail && pos >= tailOffset && pos < tailEnd {
			take := min(rem, tailEnd-pos)
			if w.readTail(p[bufOff:bufOff+take], pos) {
				pos += take
				continue
			}
			// Tail failed/dropped; re-evaluate this position.
			continue
		}

		gapEnd := end
		if hasTail && pos < tailOffset && gapEnd > tailOffset {
			gapEnd = tailOffset
		}
		gapLen := gapEnd - pos
		fromCacheOnly = false
		if fetch == nil {
			return int(pos - off), false, io.ErrUnexpectedEOF
		}
		n, err := fetch(ctx, p[bufOff:bufOff+gapLen], pos)
		pos += int64(n)
		if err != nil {
			return int(pos - off), false, err
		}
		if int64(n) < gapLen {
			if n == 0 {
				return int(pos - off), false, io.EOF
			}
			return int(pos - off), false, nil
		}
	}

	return int(pos - off), fromCacheOnly, nil
}

func (w *headTailWindow) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	head, tail, shared := w.head, w.tail, w.sharedTail
	w.head, w.tail, w.sharedTail = nil, nil, false
	w.headLen, w.tailOffset, w.tailLen = 0, 0, 0
	w.mu.Unlock()

	var first error
	if head != nil {
		first = head.Close()
	}
	if tail != nil && !shared {
		if err := tail.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func readFullBlobAt(r io.ReaderAt, dst []byte, off int64) error {
	done := 0
	for done < len(dst) {
		n, err := r.ReadAt(dst[done:], off+int64(done))
		done += n
		if done == len(dst) {
			return nil
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}
