package aiolib

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/container/ebml"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const (
	// ProbeCacheNamespace is the default blobcache namespace under /cache for
	// cached release head/tail byte windows.
	ProbeCacheNamespace = "aiolib-probe"

	// DefaultHeadBytes is the default head window fetched and cached from the
	// start of the primary media file (2 MiB).
	DefaultHeadBytes int64 = 2 << 20

	// DefaultTailBytes is the default tail window fetched and cached from the
	// end of the primary media file (2 MiB).
	DefaultTailBytes int64 = 2 << 20

	// MaxWindowBytes caps a single configured head or tail window (16 MiB).
	MaxWindowBytes int64 = 16 << 20

	defaultProbeFallbackBudget int64 = 8 << 20
	maxPersistedProbeBytes           = 128 << 10
	maxPersistedSeekPoints           = 4096
	maxPersistedProbeStreams         = 256
	maxPersistedProbeChapters        = 1024
	maxSeekIndexEntries              = 1_000_000
	seekIndexBudget                  = 8 << 20
)

// RejectReason classifies why a release failed container probe validation and
// should be blocklisted rather than marked ready.
type RejectReason string

const (
	RejectEncrypted   RejectReason = "encrypted"
	RejectCorrupt     RejectReason = "corrupt"
	RejectNonVideo    RejectReason = "non_video"
	RejectUnsupported RejectReason = "unsupported"
)

// RejectionError is returned when a release fails probe validation for a
// release-inherent reason (encrypted archive/track, corrupt container,
// non-video payload, or unsupported archive layout), as opposed to a transient
// network, context, or cache error. It unwraps to core.ErrReleaseRejected.
type RejectionError struct {
	Reason RejectReason
	Detail string
	Err    error
}

func (e *RejectionError) Error() string {
	if e == nil {
		return ""
	}
	if e.Detail != "" && e.Err != nil {
		return fmt.Sprintf("aiolib: release rejected (%s): %s: %v", e.Reason, e.Detail, e.Err)
	}
	if e.Detail != "" {
		return fmt.Sprintf("aiolib: release rejected (%s): %s", e.Reason, e.Detail)
	}
	if e.Err != nil {
		return fmt.Sprintf("aiolib: release rejected (%s): %v", e.Reason, e.Err)
	}
	return fmt.Sprintf("aiolib: release rejected (%s)", e.Reason)
}

func (e *RejectionError) Unwrap() []error {
	if e == nil {
		return nil
	}
	if e.Err != nil {
		return []error{core.ErrReleaseRejected, e.Err}
	}
	return []error{core.ErrReleaseRejected}
}

// AsRejection extracts a structured RejectionError from err, if present.
func AsRejection(err error) (*RejectionError, bool) {
	var rej *RejectionError
	if errors.As(err, &rej) {
		return rej, true
	}
	return nil, false
}

// IsProbeRejection reports whether err represents a permanent release rejection
// (caller should blocklist the release instead of marking it ready).
func IsProbeRejection(err error) bool {
	_, ok := AsRejection(err)
	return ok
}

// MediaOpener opens the primary media file of an NZB as a seekable MediaSource.
// Both core.Engine and *stream.Engine satisfy MediaOpener directly.
type MediaOpener interface {
	Open(ctx context.Context, releaseID string, nzbData []byte) (core.MediaSource, error)
}

// FallbackProber optionally probes containers that Ether's native container
// prober defers (for example MPEG-TS or AVI via ffprobe). The passed MediaSource
// serves cached head/tail bytes from memory first.
type FallbackProber func(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error)

// ProbeCacheOptions configures a ProbeCacher. Zero fields take defaults.
type ProbeCacheOptions struct {
	// Namespace is the blobcache namespace under /cache. Defaults to
	// ProbeCacheNamespace ("aiolib-probe").
	Namespace string
	// Quota sets the namespace LRU byte cap and optional TTL. Zero inherits the
	// cache's defaults / unified /cache pool policy.
	Quota blobcache.Quota
	// HeadBytes is the number of leading bytes fetched and cached per release.
	// Defaults to DefaultHeadBytes (2 MiB).
	HeadBytes int64
	// TailBytes is the number of trailing bytes fetched and cached per release.
	// Defaults to DefaultTailBytes (2 MiB).
	TailBytes int64
	// FallbackBudget caps extra out-of-window reads if container metadata
	// straddles outside the head+tail windows (default 8 MiB).
	FallbackBudget int64
	// FallbackProber is called only when native container probing returns
	// transcode.ErrProbeIncomplete on a recognized video container.
	FallbackProber FallbackProber
	// Now overrides the clock used for timestamps and durations. Nil uses time.Now.
	Now func() time.Time
	// Logger overrides the logger. Nil uses slog.Default().
	Logger *slog.Logger
}

// CachedProbe is the versioned JSON payload stored in validated_releases.probe_json.
// It carries exact probed MediaInfo, the extracted container seek index (MKV Cues
// or MP4 sync-sample / sidx offsets), and the byte-range coordinates of the cached
// head and tail blobs so playback and Plex can reuse them without cold NNTP reads.
type CachedProbe struct {
	FactsVersion int                  `json:"factsVersion"`
	Info         core.MediaInfo       `json:"info"`
	SeekIndex    []core.KeyframePoint `json:"seekIndex,omitempty"`
	FileName     string               `json:"fileName,omitempty"`
	FileSize     int64                `json:"fileSize"`
	HeadLength   int64                `json:"headLength"`
	TailOffset   int64                `json:"tailOffset"`
	TailLength   int64                `json:"tailLength"`
}

// DecodeProbeJSON parses and validates a persisted validated_releases.probe_json
// payload. It rejects outdated probe generations, malformed JSON, and non-video
// payloads, and populates Probe.Info.Keyframes from SeekIndex.
func DecodeProbeJSON(raw string) (*CachedProbe, error) {
	if raw == "" || len(raw) > maxPersistedProbeBytes {
		return nil, errors.New("aiolib: invalid cached probe json")
	}
	var p CachedProbe
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return nil, fmt.Errorf("aiolib: decode probe json: %w", err)
	}
	if p.FactsVersion != core.ProbeFactsVersion {
		return nil, fmt.Errorf("aiolib: stale probe version %d (want %d)", p.FactsVersion, core.ProbeFactsVersion)
	}
	sanitized, ok := sanitizeProbeInfo(p.Info, p.FileSize)
	if !ok {
		return nil, errors.New("aiolib: cached probe lacks playable video facts")
	}
	p.Info = sanitized
	if len(p.SeekIndex) > 0 {
		p.Info.Keyframes = append([]core.KeyframePoint(nil), p.SeekIndex...)
	}
	return &p, nil
}

// ProbeResult is the outcome of a successful head/tail fetch, container probe,
// and blobcache store.
type ProbeResult struct {
	Probe       CachedProbe
	ProbeJSON   string
	HeadBlobKey string
	TailBlobKey string
	FileName    string
	FileSize    int64
	HeadBytes   int64
	TailBytes   int64
	ProbedAt    time.Time
	Duration    time.Duration
}

// ApplyTo writes the probe JSON, head/tail blob keys, and file size (when unset)
// onto rel prior to persisting it via Store.UpsertValidatedRelease.
func (r ProbeResult) ApplyTo(rel *ValidatedRelease) {
	if rel == nil {
		return
	}
	rel.ProbeJSON = r.ProbeJSON
	rel.HeadBlobKey = r.HeadBlobKey
	rel.TailBlobKey = r.TailBlobKey
	if rel.SizeBytes <= 0 && r.FileSize > 0 {
		rel.SizeBytes = r.FileSize
	}
}

// ProbeCacher fetches head/tail windows of a validated release's primary media
// file, parses container metadata and seek indexes, rejects encrypted, corrupt,
// or non-video payloads, and stores head/tail slices in an LRU-evictable
// blobcache namespace under /cache.
type ProbeCacher struct {
	opener MediaOpener
	ns     *blobcache.Namespace
	opts   ProbeCacheOptions
	log    *slog.Logger
}

// NewProbeCacher creates a ProbeCacher backed by opener and cache.
func NewProbeCacher(opener MediaOpener, cache *blobcache.Cache, opts ProbeCacheOptions) (*ProbeCacher, error) {
	if opener == nil {
		return nil, errors.New("aiolib: media opener required")
	}
	if cache == nil {
		return nil, errors.New("aiolib: blob cache required")
	}
	if strings.TrimSpace(opts.Namespace) == "" {
		opts.Namespace = ProbeCacheNamespace
	}
	if opts.HeadBytes <= 0 {
		opts.HeadBytes = DefaultHeadBytes
	}
	if opts.HeadBytes > MaxWindowBytes {
		opts.HeadBytes = MaxWindowBytes
	}
	if opts.TailBytes <= 0 {
		opts.TailBytes = DefaultTailBytes
	}
	if opts.TailBytes > MaxWindowBytes {
		opts.TailBytes = MaxWindowBytes
	}
	if opts.FallbackBudget <= 0 {
		opts.FallbackBudget = defaultProbeFallbackBudget
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	ns := cache.Namespace(opts.Namespace, opts.Quota)
	return &ProbeCacher{opener: opener, ns: ns, opts: opts, log: log}, nil
}

// Namespace returns the underlying LRU-managed blobcache namespace.
func (p *ProbeCacher) Namespace() *blobcache.Namespace { return p.ns }

// OpenBlob opens a cached head or tail blob by its stored blob key ("blob:<sha256>").
// Returns blobcache.ErrNotFound when the blob has been evicted by LRU policy.
func (p *ProbeCacher) OpenBlob(key string) (blobcache.ByteSource, error) {
	return p.ns.Open(blobcache.Ref(key))
}

// Probe implements ReleaseProber so *ProbeCacher plugs directly into
// QueueWorker and RSSSyncer.
func (p *ProbeCacher) Probe(ctx context.Context, rel core.Release, nzbData []byte, _ Verdict) (ProbeResult, error) {
	return p.ProbeAndCache(ctx, releaseIDFor(rel), nzbData)
}

// ValidateAndCache runs full STAT/PAR2 validation via v and, only when the
// verdict is playable (Complete or Repairable), probes and caches the release's
// head/tail windows and container metadata.
func (p *ProbeCacher) ValidateAndCache(ctx context.Context, v *Validator, releaseID string, nzbData []byte) (Verdict, ProbeResult, error) {
	if v == nil {
		return Verdict{}, ProbeResult{}, errors.New("aiolib: validator required")
	}
	verdict, err := v.Validate(ctx, nzbData)
	if err != nil {
		return verdict, ProbeResult{}, err
	}
	if !verdict.Playable() {
		return verdict, ProbeResult{}, nil
	}
	res, err := p.ProbeAndCache(ctx, releaseID, nzbData)
	return verdict, res, err
}

// CacheAndPersist probes and caches head/tail + metadata for rel and persists
// the resulting probe_json, head_blob_key, and tail_blob_key onto
// validated_releases. On any rejection or transient error, rel is NOT persisted
// as ready.
func (p *ProbeCacher) CacheAndPersist(ctx context.Context, store *Store, rel ValidatedRelease, nzbData []byte) (ValidatedRelease, ProbeResult, error) {
	if store == nil {
		return ValidatedRelease{}, ProbeResult{}, errors.New("aiolib: store required")
	}
	res, err := p.ProbeAndCache(ctx, rel.ReleaseID, nzbData)
	if err != nil {
		return ValidatedRelease{}, ProbeResult{}, err
	}
	res.ApplyTo(&rel)
	if rel.Status == "" {
		rel.Status = ReleaseReady
	}
	saved, err := store.UpsertValidatedRelease(ctx, rel)
	if err != nil {
		return ValidatedRelease{}, ProbeResult{}, err
	}
	return saved, res, nil
}

// UpdateReleaseProbe updates the persisted probe metadata and head/tail blob
// keys on an existing validated_releases row.
func (s *Store) UpdateReleaseProbe(ctx context.Context, id int64, probeJSON, headBlobKey, tailBlobKey string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE validated_releases SET probe_json=?, head_blob_key=?, tail_blob_key=? WHERE id=?`,
		probeJSON, headBlobKey, tailBlobKey, id)
	return affected(res, err)
}

// ProbeAndCache opens the primary media file for nzbData at background priority,
// fetches its head and tail byte windows, parses container metadata and seek
// index, rejects encrypted/corrupt/non-video payloads, and caches head/tail in
// blobcache.
func (p *ProbeCacher) ProbeAndCache(ctx context.Context, releaseID string, nzbData []byte) (ProbeResult, error) {
	if err := ctx.Err(); err != nil {
		return ProbeResult{}, err
	}
	if len(nzbData) == 0 {
		return ProbeResult{}, &RejectionError{Reason: RejectCorrupt, Detail: "empty nzb", Err: nzb.ErrInvalid}
	}
	ctx = withBackgroundContext(ctx)

	if strings.TrimSpace(releaseID) == "" {
		sum := sha256.Sum256(nzbData)
		releaseID = hex.EncodeToString(sum[:12])
	}

	src, err := p.opener.Open(ctx, releaseID, nzbData)
	if err != nil {
		cerr := classifyOpenError(ctx, err)
		p.log.Debug("aiolib: probe open failed", "release_id", releaseID, "err", cerr)
		return ProbeResult{}, cerr
	}
	defer func() { _ = src.Close() }()

	return p.ProbeSourceAndCache(ctx, releaseID, src)
}

// ProbeSourceAndCache probes an already-opened MediaSource, caching its head
// and tail byte windows in blobcache only after container validation succeeds.
func (p *ProbeCacher) ProbeSourceAndCache(ctx context.Context, releaseID string, src core.MediaSource) (ProbeResult, error) {
	started := p.opts.Now()
	if err := ctx.Err(); err != nil {
		return ProbeResult{}, err
	}
	if src == nil {
		return ProbeResult{}, errors.New("aiolib: media source required")
	}
	if _, isRawArchive := src.(core.ArchiveVolumeSource); isRawArchive {
		return ProbeResult{}, &RejectionError{Reason: RejectNonVideo, Detail: "raw archive volume source is not a streamable video"}
	}
	fileSize := src.Size()
	if fileSize <= 0 {
		return ProbeResult{}, &RejectionError{Reason: RejectCorrupt, Detail: "empty primary media file"}
	}
	ctx = withBackgroundContext(ctx)

	// 1. Fetch head window [0, headLen).
	headLen := min(fileSize, p.opts.HeadBytes)
	head := make([]byte, headLen)
	if err := readFullSourceAt(ctx, src, head, 0); err != nil {
		rerr := classifyReadError(ctx, err, "head")
		p.log.Debug("aiolib: probe head read failed", "release_id", releaseID, "head_bytes", headLen, "err", rerr)
		return ProbeResult{}, rerr
	}

	// Fast fail before fetching tail when the leading bytes already prove an
	// encrypted/disguised archive or clearly non-video payload.
	if rej := inspectHeadSignature(ctx, head, src, fileSize); rej != nil {
		p.log.Debug("aiolib: probe rejected by head signature", "release_id", releaseID, "reason", rej.Reason, "detail", rej.Detail)
		return ProbeResult{}, rej
	}

	// 2. Fetch tail window [tailOffset, fileSize) without duplicating head bytes.
	var (
		tail           []byte
		tailOffset     int64
		tailReusesHead bool
	)
	if fileSize <= headLen {
		tail = head
		tailOffset = 0
		tailReusesHead = true
	} else {
		tailOffset = max(headLen, fileSize-p.opts.TailBytes)
		tailLen := fileSize - tailOffset
		tail = make([]byte, tailLen)
		if err := readFullSourceAt(ctx, src, tail, tailOffset); err != nil {
			rerr := classifyReadError(ctx, err, "tail")
			p.log.Debug("aiolib: probe tail read failed", "release_id", releaseID, "tail_offset", tailOffset, "tail_bytes", tailLen, "err", rerr)
			return ProbeResult{}, rerr
		}
	}

	// 3. Probe container metadata and seek index using cached head/tail in RAM,
	// falling back to bounded reads on src only if an element straddles outside.
	win := &windowedReaderAt{
		ctx:        ctx,
		src:        src,
		size:       fileSize,
		head:       head,
		tailOffset: tailOffset,
		tail:       tail,
		budget:     p.opts.FallbackBudget,
	}

	info, err := transcode.ProbeSource(ctx, win, fileSize)
	if err != nil {
		if ctx.Err() != nil {
			return ProbeResult{}, ctx.Err()
		}
		if !errors.Is(err, transcode.ErrProbeIncomplete) {
			return ProbeResult{}, classifyReadError(ctx, err, "probe")
		}
		if rej := classifyIncompleteProbe(ctx, head, win, fileSize, err); rej != nil {
			return ProbeResult{}, rej
		}
		if p.opts.FallbackProber == nil {
			return ProbeResult{}, &RejectionError{
				Reason: RejectCorrupt,
				Detail: "native container probe failed",
				Err:    err,
			}
		}
		fbSrc := &windowedMediaSource{windowedReaderAt: win, name: src.Name(), releaseID: releaseID}
		info, err = p.opts.FallbackProber(ctx, fbSrc)
		if err != nil {
			if ctx.Err() != nil {
				return ProbeResult{}, ctx.Err()
			}
			return ProbeResult{}, classifyFallbackProbeError(err)
		}
	}
	if info == nil {
		return ProbeResult{}, &RejectionError{Reason: RejectCorrupt, Detail: "probe returned no media info"}
	}
	if info.Video() == nil {
		return ProbeResult{}, &RejectionError{Reason: RejectNonVideo, Detail: "container has no video stream"}
	}

	// Enrich MKV tail chapters/tags directly from the cached tail window.
	if info.Container == "mkv" || info.Container == "webm" {
		transcode.ProbeTrailer(ctx, win, fileSize, info)
	}

	sanitized, ok := sanitizeProbeInfo(*info, fileSize)
	if !ok {
		if info.Video() == nil {
			return ProbeResult{}, &RejectionError{Reason: RejectNonVideo, Detail: "container has no playable video stream"}
		}
		return ProbeResult{}, &RejectionError{Reason: RejectCorrupt, Detail: "container metadata incomplete or invalid"}
	}

	seekIndex := extractContainerSeekIndex(ctx, win, fileSize)
	if err := ctx.Err(); err != nil {
		return ProbeResult{}, err
	}

	cached := CachedProbe{
		FactsVersion: core.ProbeFactsVersion,
		Info:         sanitized,
		SeekIndex:    downsampleSeekIndex(seekIndex, maxPersistedSeekPoints),
		FileName:     src.Name(),
		FileSize:     fileSize,
		HeadLength:   int64(len(head)),
		TailOffset:   tailOffset,
		TailLength:   int64(len(tail)),
	}
	probeJSON, err := marshalBoundedProbe(cached)
	if err != nil {
		return ProbeResult{}, err
	}
	if len(cached.SeekIndex) > 0 {
		cached.Info.Keyframes = append([]core.KeyframePoint(nil), cached.SeekIndex...)
	}

	// 4. Store head and tail byte slices in blobcache (LRU-evictable under /cache).
	keyBase := probeBlobKeyBase(releaseID, head, tail)
	headRef, err := p.ns.Put(ctx, keyBase+"/head", bytes.NewReader(head), int64(len(head)))
	if err != nil {
		p.log.Debug("aiolib: probe cache head write failed", "release_id", releaseID, "err", err)
		return ProbeResult{}, fmt.Errorf("aiolib: cache head blob: %w", err)
	}
	tailRef := headRef
	if !tailReusesHead {
		tailRef, err = p.ns.Put(ctx, keyBase+"/tail", bytes.NewReader(tail), int64(len(tail)))
		if err != nil {
			p.log.Debug("aiolib: probe cache tail write failed", "release_id", releaseID, "err", err)
			return ProbeResult{}, fmt.Errorf("aiolib: cache tail blob: %w", err)
		}
	}

	finished := p.opts.Now()
	dur := finished.Sub(started)
	if dur < 0 {
		dur = 0
	}
	p.log.Debug("aiolib: probe cached",
		"release_id", releaseID,
		"container", sanitized.Container,
		"file_size", fileSize,
		"head_bytes", len(head),
		"tail_bytes", len(tail),
		"shared_tail", tailReusesHead,
		"seek_points", len(cached.SeekIndex),
		"head_blob_key", headRef.String(),
		"tail_blob_key", tailRef.String(),
		"duration", dur,
	)
	return ProbeResult{
		Probe:       cached,
		ProbeJSON:   probeJSON,
		HeadBlobKey: headRef.String(),
		TailBlobKey: tailRef.String(),
		FileName:    src.Name(),
		FileSize:    fileSize,
		HeadBytes:   int64(len(head)),
		TailBytes:   int64(len(tail)),
		ProbedAt:    finished,
		Duration:    dur,
	}, nil
}

func withBackgroundContext(ctx context.Context) context.Context {
	if !core.IsBackgroundCheck(ctx) {
		ctx = core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })
	}
	if core.ProviderMissHintFrom(ctx) == nil {
		ctx = core.WithProviderMissHint(ctx, &core.ProviderMissHint{})
	}
	return ctx
}

func probeBlobKeyBase(releaseID string, head, tail []byte) string {
	id := strings.TrimSpace(releaseID)
	if id == "" {
		h := sha256.New()
		_, _ = h.Write(head[:min(len(head), 4096)])
		_, _ = h.Write(tail[:min(len(tail), 4096)])
		id = hex.EncodeToString(h.Sum(nil)[:12])
	}
	var b strings.Builder
	b.WriteString("probe/")
	for _, r := range id {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func readSourceAt(ctx context.Context, src io.ReaderAt, buf []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if pr, ok := src.(core.PrefetchReaderAt); ok {
		return pr.ReadAtPrefetchContext(ctx, buf, off)
	}
	if mr, ok := src.(core.MetadataReaderAt); ok {
		return mr.ReadMetadataAtContext(ctx, buf, off)
	}
	if cr, ok := src.(core.ContextReaderAt); ok {
		return cr.ReadAtContext(ctx, buf, off)
	}
	return src.ReadAt(buf, off)
}

func readFullSourceAt(ctx context.Context, src io.ReaderAt, buf []byte, off int64) error {
	var done int
	for done < len(buf) {
		n, err := readSourceAt(ctx, src, buf[done:], off+int64(done))
		done += n
		if err != nil {
			if errors.Is(err, io.EOF) && done == len(buf) {
				return nil
			}
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

// windowedReaderAt serves reads within [0, len(head)) and
// [tailOffset, tailOffset+len(tail)) directly from memory and falls back to
// bounded reads on src for any out-of-window byte range.
type windowedReaderAt struct {
	ctx        context.Context
	src        io.ReaderAt
	size       int64
	head       []byte
	tailOffset int64
	tail       []byte
	budget     int64
}

func (w *windowedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return w.readAt(w.ctx, p, off)
}

func (w *windowedReaderAt) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	return w.readAt(ctx, p, off)
}

func (w *windowedReaderAt) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	return w.readAt(ctx, p, off)
}

func (w *windowedReaderAt) readAt(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, errors.New("aiolib: negative offset")
	}
	if off >= w.size {
		return 0, io.EOF
	}
	want := len(p)
	eof := false
	if rem := w.size - off; int64(want) > rem {
		want = int(rem)
		eof = true
	}
	written := 0
	for written < want {
		cur := off + int64(written)
		if cur < int64(len(w.head)) {
			n := copy(p[written:want], w.head[cur:])
			written += n
			continue
		}
		tailEnd := w.tailOffset + int64(len(w.tail))
		if cur >= w.tailOffset && cur < tailEnd {
			n := copy(p[written:want], w.tail[cur-w.tailOffset:])
			written += n
			continue
		}
		// Uncached middle gap: compute contiguous gap span and read from src.
		gapEnd := off + int64(want)
		if cur < w.tailOffset && gapEnd > w.tailOffset {
			gapEnd = w.tailOffset
		}
		need := int(gapEnd - cur)
		if int64(need) > w.budget {
			return written, fmt.Errorf("%w: fallback read budget exhausted", transcode.ErrProbeIncomplete)
		}
		w.budget -= int64(need)
		if err := readFullSourceAt(ctx, w.src, p[written:written+need], cur); err != nil {
			return written, err
		}
		written += need
	}
	if eof {
		return written, io.EOF
	}
	return written, nil
}

type windowedMediaSource struct {
	*windowedReaderAt
	name      string
	releaseID string
}

func (s *windowedMediaSource) Size() int64       { return s.size }
func (s *windowedMediaSource) Name() string      { return s.name }
func (s *windowedMediaSource) ReleaseID() string { return s.releaseID }
func (s *windowedMediaSource) Close() error      { return nil }

// ---- rejection classification ----

func classifyOpenError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if rej, ok := AsRejection(err); ok {
		return rej
	}
	switch {
	case errors.Is(err, archive.ErrEncrypted):
		return &RejectionError{Reason: RejectEncrypted, Detail: "password-protected archive", Err: err}
	case errors.Is(err, core.ErrNoUsableFile):
		return &RejectionError{Reason: RejectNonVideo, Detail: "no playable video file in release", Err: err}
	case errors.Is(err, archive.ErrCompressed), errors.Is(err, archive.ErrSolid), errors.Is(err, archive.ErrUnsupported):
		return &RejectionError{Reason: RejectUnsupported, Detail: "unsupported archive format or compression", Err: err}
	case errors.Is(err, archive.ErrCorrupt), errors.Is(err, archive.ErrMissingVolume), errors.Is(err, nzb.ErrInvalid):
		return &RejectionError{Reason: RejectCorrupt, Detail: "corrupt archive or release layout", Err: err}
	case errors.Is(err, core.ErrArticleMissing):
		return &RejectionError{Reason: RejectCorrupt, Detail: "missing articles while opening release", Err: err}
	case errors.Is(err, core.ErrReleaseRejected):
		return &RejectionError{Reason: RejectCorrupt, Detail: "release rejected while opening", Err: err}
	default:
		return err
	}
}

func classifyReadError(ctx context.Context, err error, phase string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if rej, ok := AsRejection(err); ok {
		return rej
	}
	switch {
	case errors.Is(err, archive.ErrEncrypted):
		return &RejectionError{Reason: RejectEncrypted, Detail: "encrypted payload during " + phase + " read", Err: err}
	case errors.Is(err, archive.ErrCorrupt), errors.Is(err, core.ErrArticleMissing), errors.Is(err, io.ErrUnexpectedEOF):
		return &RejectionError{Reason: RejectCorrupt, Detail: "corrupt or truncated payload during " + phase + " read", Err: err}
	case errors.Is(err, core.ErrNoUsableFile):
		return &RejectionError{Reason: RejectNonVideo, Detail: "non-video payload", Err: err}
	case errors.Is(err, core.ErrReleaseRejected):
		return &RejectionError{Reason: RejectCorrupt, Detail: "release rejected during " + phase + " read", Err: err}
	default:
		return err
	}
}

func classifyFallbackProbeError(err error) error {
	if rej, ok := AsRejection(err); ok {
		return rej
	}
	return &RejectionError{Reason: RejectCorrupt, Detail: "fallback container probe failed", Err: err}
}

// inspectHeadSignature catches disguised archives (especially password-protected
// archives posted under a video filename) and obviously non-video payloads
// before paying for a tail fetch.
func inspectHeadSignature(ctx context.Context, head []byte, src io.ReaderAt, fileSize int64) *RejectionError {
	if len(head) == 0 {
		return &RejectionError{Reason: RejectCorrupt, Detail: "empty media header"}
	}
	if af := archive.Detect(head); af != archive.FormatUnknown {
		if isArchiveEncrypted(ctx, af, head, src, fileSize) {
			return &RejectionError{Reason: RejectEncrypted, Detail: "password-protected " + af.String() + " archive disguised as media", Err: archive.ErrEncrypted}
		}
		return &RejectionError{Reason: RejectCorrupt, Detail: "unexpected " + af.String() + " archive payload instead of video container"}
	}
	if kind := sniffNonVideoPayload(head); kind != "" {
		return &RejectionError{Reason: RejectNonVideo, Detail: "non-video payload (" + kind + ")"}
	}
	return nil
}

type prefetchReaderAt struct {
	ctx context.Context
	src io.ReaderAt
}

func (r prefetchReaderAt) ReadAt(p []byte, off int64) (int, error) {
	return readSourceAt(r.ctx, r.src, p, off)
}

func isArchiveEncrypted(ctx context.Context, format archive.Format, head []byte, src io.ReaderAt, fileSize int64) bool {
	r := bytes.NewReader(head)
	sz := int64(len(head))
	bgSrc := prefetchReaderAt{ctx: ctx, src: src}
	switch format {
	case archive.FormatRAR4, archive.FormatRAR5:
		vol, err := archive.ReadRARVolume(r, sz, &archive.RAROptions{Context: ctx})
		if errors.Is(err, archive.ErrEncrypted) {
			return true
		}
		if err == nil && vol != nil {
			for _, f := range vol.Files {
				if f.Encrypted {
					return true
				}
			}
		}
	case archive.Format7z:
		members, err := archive.List7zWithPassword(ctx, bgSrc, fileSize, "")
		if errors.Is(err, archive.ErrEncrypted) {
			return true
		}
		if err == nil {
			for _, m := range members {
				if m.Encrypted {
					return true
				}
			}
		}
	case archive.FormatZIP:
		entries, err := archive.ReadZIPDirectory([]archive.Volume{{R: bgSrc, Size: fileSize}})
		if errors.Is(err, archive.ErrEncrypted) {
			return true
		}
		if err == nil {
			for _, e := range entries {
				if e.Encrypted {
					return true
				}
			}
		}
	}
	return false
}

// sniffNonVideoPayload recognises common non-video file formats so they are
// rejected as RejectNonVideo rather than generic corruption.
func sniffNonVideoPayload(head []byte) string {
	if isVideoContainerHeader(head) {
		return ""
	}
	switch {
	case len(head) >= 4 && string(head[:4]) == "fLaC":
		return "flac audio"
	case len(head) >= 3 && string(head[:3]) == "ID3":
		return "mp3 audio"
	case len(head) >= 2 && head[0] == 0xff && (head[1]&0xe0) == 0xe0 && (head[1]&0x06) != 0:
		return "mpeg audio"
	case len(head) >= 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WAVE":
		return "wav audio"
	case len(head) >= 4 && string(head[:4]) == "%PDF":
		return "pdf document"
	case len(head) >= 8 && bytes.Equal(head[:8], []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}):
		return "png image"
	case len(head) >= 3 && head[0] == 0xff && head[1] == 0xd8 && head[2] == 0xff:
		return "jpeg image"
	case len(head) >= 6 && (string(head[:6]) == "GIF87a" || string(head[:6]) == "GIF89a"):
		return "gif image"
	case len(head) >= 4 && bytes.Equal(head[:4], []byte{0x7f, 'E', 'L', 'F'}):
		return "elf binary"
	case len(head) >= 2 && head[0] == 'M' && head[1] == 'Z':
		return "pe executable"
	case len(head) >= 12 && string(head[4:8]) == "ftyp":
		switch string(head[8:12]) {
		case "M4A ", "M4B ", "M4P ":
			return "mp4 audio"
		case "heic", "heix", "mif1", "msf1", "avif":
			return "heif/avif image"
		}
	}
	if looksLikePlainText(head[:min(len(head), 512)]) {
		return "text/markup"
	}
	return ""
}

func looksLikePlainText(b []byte) bool {
	if len(b) < 8 || !utf8.Valid(b) {
		return false
	}
	for _, c := range b {
		if c == 0 || (c < 0x20 && c != '\n' && c != '\r' && c != '\t') {
			return false
		}
	}
	return true
}

func isVideoContainerHeader(b []byte) bool {
	switch {
	case len(b) >= 4 && binary.BigEndian.Uint32(b[:4]) == mkvIDEBML:
		return true
	case len(b) >= 8 && isISOBMFFBoxType(string(b[4:8])):
		if len(b) >= 12 && string(b[4:8]) == "ftyp" {
			switch string(b[8:12]) {
			case "M4A ", "M4B ", "M4P ", "heic", "heix", "mif1", "msf1", "avif":
				return false
			}
		}
		return true
	case len(b) >= 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "AVI ":
		return true
	case len(b) >= 4 && (bytes.Equal(b[:4], []byte{0x00, 0x00, 0x01, 0xba}) || bytes.Equal(b[:4], []byte{0x00, 0x00, 0x01, 0xb3})):
		return true
	case len(b) >= 9 && string(b[:3]) == "FLV" && b[3] == 1 && b[4]&^byte(5) == 0 && binary.BigEndian.Uint32(b[5:9]) >= 9:
		return true
	case len(b) >= 27 && string(b[:4]) == "OggS" && b[4] == 0 && b[5]&^byte(7) == 0:
		return true
	case len(b) >= 16 && bytes.Equal(b[:8], []byte{0x30, 0x26, 0xb2, 0x75, 0x8e, 0x66, 0xcf, 0x11}):
		return true
	case len(b) > 376 && b[0] == 0x47 && b[188] == 0x47 && b[376] == 0x47:
		return true
	case len(b) > 392 && b[4] == 0x47 && b[196] == 0x47 && b[388] == 0x47:
		return true
	}
	return false
}

func isISOBMFFBoxType(typ string) bool {
	switch typ {
	case "ftyp", "moov", "mdat", "free", "skip", "wide", "pnot":
		return true
	}
	return false
}

// classifyIncompleteProbe determines whether a transcode.ErrProbeIncomplete
// already establishes a definitive rejection (DRM/encrypted tracks, audio-only
// container, or unrecognized/corrupt bytes) before invoking an optional
// FallbackProber. Returning nil allows a configured FallbackProber to run.
func classifyIncompleteProbe(ctx context.Context, head []byte, win *windowedReaderAt, fileSize int64, err error) *RejectionError {
	msg := err.Error()
	if strings.Contains(msg, "no video stream") {
		return &RejectionError{Reason: RejectNonVideo, Detail: "container has no video stream", Err: err}
	}
	if len(head) >= 4 && binary.BigEndian.Uint32(head[:4]) == mkvIDEBML {
		if hasEncryptedMKVTrack(ctx, win, fileSize) {
			return &RejectionError{Reason: RejectEncrypted, Detail: "matroska track uses content encryption", Err: err}
		}
		if isMKVStructuralCorruption(msg) {
			return &RejectionError{Reason: RejectCorrupt, Detail: "corrupt matroska container", Err: err}
		}
		return nil
	}
	if len(head) >= 8 && isISOBMFFBoxType(string(head[4:8])) {
		if hasEncryptedMP4Track(ctx, win, fileSize) {
			return &RejectionError{Reason: RejectEncrypted, Detail: "mp4 track uses DRM/content encryption", Err: err}
		}
		if isMP4StructuralCorruption(msg) {
			return &RejectionError{Reason: RejectCorrupt, Detail: "corrupt mp4 container", Err: err}
		}
		return nil
	}
	if !isVideoContainerHeader(head) {
		return &RejectionError{Reason: RejectCorrupt, Detail: "unrecognized or corrupt media container", Err: err}
	}
	return nil
}

func isMKVStructuralCorruption(msg string) bool {
	for _, s := range []string{
		"bad EBML header",
		"unsupported doctype",
		"no segment",
		"bad element",
		"element header past end",
		"element overruns parent",
		"element loop",
		"Info/Tracks not located",
		"bad Info",
		"bad Tracks",
		"bad TrackEntry",
		"bad Video",
		"bad Audio",
		"missing duration",
		"invalid duration",
		"bad avcC",
		"bad hvcC",
		"read outside file",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

func isMP4StructuralCorruption(msg string) bool {
	for _, s := range []string{
		"truncated box header",
		"bad top-level box size",
		"no moov",
		"bad moov",
		"no mvhd",
		"no movie duration",
		"bad movie duration",
		"track without handler",
		"track without mdhd",
		"track without sample table",
		"track without sample description",
		"bad sample description",
		"bad avcC",
		"bad hvcC",
		"read outside file",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// ---- Probe sanitization & JSON sizing ----

func sanitizeProbeInfo(info core.MediaInfo, fileSize int64) (core.MediaInfo, bool) {
	if info.Estimated || info.Duration <= 0 || len(info.Streams) == 0 {
		return core.MediaInfo{}, false
	}
	if fileSize > 0 {
		if info.Size <= 0 {
			info.Size = fileSize
		}
		if info.FileSize <= 0 {
			info.FileSize = fileSize
		}
	}
	if info.Size <= 0 {
		return core.MediaInfo{}, false
	}
	if len(info.Streams) > maxPersistedProbeStreams || len(info.Chapters) > maxPersistedProbeChapters {
		return core.MediaInfo{}, false
	}
	out := info
	out.Keyframes = nil
	out.Streams = make([]core.StreamInfo, 0, len(info.Streams))
	for _, s := range info.Streams {
		if s.External {
			continue
		}
		s.ExternalURL = ""
		out.Streams = append(out.Streams, s)
	}
	if out.Video() == nil {
		return core.MediaInfo{}, false
	}
	out.Chapters = append([]core.Chapter(nil), info.Chapters...)
	return out, true
}

func downsampleSeekIndex(pts []core.KeyframePoint, maxPts int) []core.KeyframePoint {
	if maxPts <= 0 || len(pts) <= maxPts {
		return append([]core.KeyframePoint(nil), pts...)
	}
	if maxPts == 1 {
		return []core.KeyframePoint{pts[0]}
	}
	out := make([]core.KeyframePoint, maxPts)
	last := len(pts) - 1
	for i := 0; i < maxPts; i++ {
		idx := int(int64(i) * int64(last) / int64(maxPts-1))
		out[i] = pts[idx]
	}
	return out
}

func marshalBoundedProbe(p CachedProbe) (string, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("aiolib: marshal probe json: %w", err)
	}
	if len(b) <= maxPersistedProbeBytes {
		return string(b), nil
	}
	for capPts := len(p.SeekIndex) / 2; capPts >= 64; capPts /= 2 {
		p.SeekIndex = downsampleSeekIndex(p.SeekIndex, capPts)
		b, err = json.Marshal(p)
		if err != nil {
			return "", fmt.Errorf("aiolib: marshal probe json: %w", err)
		}
		if len(b) <= maxPersistedProbeBytes {
			return string(b), nil
		}
	}
	p.SeekIndex = nil
	b, err = json.Marshal(p)
	if err != nil {
		return "", fmt.Errorf("aiolib: marshal probe json: %w", err)
	}
	if len(b) > maxPersistedProbeBytes {
		return "", fmt.Errorf("aiolib: probe json exceeds %d bytes", maxPersistedProbeBytes)
	}
	return string(b), nil
}

// ---- Container encryption inspection & seek index extraction ----

const (
	mkvIDEBML        = 0x1a45dfa3
	mkvIDSegment     = 0x18538067
	mkvIDSeekHead    = 0x114d9b74
	mkvIDSeek        = 0x4dbb
	mkvIDSeekID      = 0x53ab
	mkvIDSeekPos     = 0x53ac
	mkvIDInfo        = 0x1549a966
	mkvIDTimecodeScl = 0x2ad7b1
	mkvIDTracks      = 0x1654ae6b
	mkvIDTrackEntry  = 0xae
	mkvIDTrackNum    = 0xd7
	mkvIDTrackType   = 0x83
	mkvIDEncodings   = 0x6d80
	mkvIDEncoding    = 0x6240
	mkvIDEncType     = 0x5033
	mkvIDCluster     = 0x1f43b675
	mkvIDCues        = 0x1c53bb6b
	mkvIDCuePoint    = 0xbb
	mkvIDCueTime     = 0xb3
	mkvIDCueTrackPos = 0xb7
	mkvIDCueTrack    = 0xf7
	mkvIDCueCluster  = 0xf1
)

var errSeekIndex = errors.New("aiolib: unsupported or invalid container index")

type probeIndexReader struct {
	ctx  context.Context
	src  io.ReaderAt
	size int64
	left int
}

func (r *probeIndexReader) read(off int64, n int) ([]byte, error) {
	if err := r.ctx.Err(); err != nil {
		return nil, err
	}
	if off < 0 || n < 0 || off > r.size-int64(n) || n > r.left {
		return nil, errSeekIndex
	}
	r.left -= n
	b := make([]byte, n)
	if err := readFullSourceAt(r.ctx, r.src, b, off); err != nil {
		return nil, err
	}
	return b, nil
}

type ebmlSpan struct {
	id         uint64
	start, end int64
}

func readEBMLVint(b []byte, isID bool) (uint64, int, error) {
	v, n := ebml.Vint(b, isID)
	if n == 0 || (isID && n > 4) {
		return 0, 0, errSeekIndex
	}
	return v, n, nil
}

func (r *probeIndexReader) ebmlElement(off, end int64) (ebmlSpan, error) {
	n := int(min(int64(12), end-off))
	if n <= 1 {
		return ebmlSpan{}, errSeekIndex
	}
	b, err := r.read(off, n)
	if err != nil {
		return ebmlSpan{}, err
	}
	id, ni, err := readEBMLVint(b, true)
	if err != nil {
		return ebmlSpan{}, err
	}
	size, ns, err := readEBMLVint(b[ni:], false)
	if err != nil {
		return ebmlSpan{}, err
	}
	start := off + int64(ni+ns)
	if ebml.Unknown(size, ns) {
		size = uint64(end - start)
	}
	if size > uint64(end-start) {
		return ebmlSpan{}, errSeekIndex
	}
	return ebmlSpan{id: id, start: start, end: start + int64(size)}, nil
}

type ebmlChild struct {
	id uint64
	b  []byte
}

func parseEBMLChildren(b []byte) ([]ebmlChild, error) {
	var out []ebmlChild
	for len(b) > 0 {
		id, ni, err := readEBMLVint(b, true)
		if err != nil {
			return nil, err
		}
		size, ns, err := readEBMLVint(b[ni:], false)
		if err != nil || size > uint64(len(b)-ni-ns) {
			return nil, errSeekIndex
		}
		out = append(out, ebmlChild{id: id, b: b[ni+ns : ni+ns+int(size)]})
		b = b[ni+ns+int(size):]
		if len(out) > maxSeekIndexEntries {
			return nil, errSeekIndex
		}
	}
	return out, nil
}

func ebmlUint(b []byte) uint64 {
	if len(b) > 8 {
		return 0
	}
	var v uint64
	for _, x := range b {
		v = v<<8 | uint64(x)
	}
	return v
}

func hasEncryptedMKVTrack(ctx context.Context, src io.ReaderAt, size int64) bool {
	r := &probeIndexReader{ctx: ctx, src: src, size: size, left: 2 << 20}
	var seg ebmlSpan
	for off, n := int64(0), 0; off < size && n < 16; n++ {
		e, err := r.ebmlElement(off, size)
		if err != nil {
			return false
		}
		if e.id == mkvIDSegment {
			seg = e
			break
		}
		off = e.end
	}
	if seg.id == 0 {
		return false
	}
	var tracks []byte
	targets := map[uint64]int64{}
	for off, n := seg.start, 0; off < seg.end && n < 64; n++ {
		e, err := r.ebmlElement(off, seg.end)
		if err != nil || e.end <= off {
			break
		}
		if e.id == mkvIDCluster {
			break
		}
		if e.id == mkvIDSeekHead || e.id == mkvIDTracks {
			b, err := r.read(e.start, int(e.end-e.start))
			if err != nil {
				break
			}
			if e.id == mkvIDSeekHead {
				collectMKVSeekTargets(b, seg, targets)
			} else {
				tracks = b
				break
			}
		}
		off = e.end
	}
	if tracks == nil {
		if off, ok := targets[mkvIDTracks]; ok {
			if e, err := r.ebmlElement(off, seg.end); err == nil && e.id == mkvIDTracks {
				tracks, _ = r.read(e.start, int(e.end-e.start))
			}
		}
	}
	if tracks == nil {
		return false
	}
	entries, err := parseEBMLChildren(tracks)
	if err != nil {
		return false
	}
	for _, te := range entries {
		if te.id != mkvIDTrackEntry {
			continue
		}
		fields, err := parseEBMLChildren(te.b)
		if err != nil {
			continue
		}
		for _, f := range fields {
			if f.id != mkvIDEncodings {
				continue
			}
			encs, err := parseEBMLChildren(f.b)
			if err != nil {
				continue
			}
			for _, enc := range encs {
				if enc.id != mkvIDEncoding {
					continue
				}
				ef, err := parseEBMLChildren(enc.b)
				if err != nil {
					continue
				}
				for _, item := range ef {
					if item.id == mkvIDEncType && ebmlUint(item.b) == 1 {
						return true
					}
				}
			}
		}
	}
	return false
}

func collectMKVSeekTargets(b []byte, seg ebmlSpan, targets map[uint64]int64) {
	children, err := parseEBMLChildren(b)
	if err != nil {
		return
	}
	for _, c := range children {
		if c.id != mkvIDSeek {
			continue
		}
		fields, err := parseEBMLChildren(c.b)
		if err != nil {
			continue
		}
		var id, pos uint64
		for _, f := range fields {
			if f.id == mkvIDSeekID {
				id = ebmlUint(f.b)
			}
			if f.id == mkvIDSeekPos {
				pos = ebmlUint(f.b)
			}
		}
		if pos < uint64(seg.end-seg.start) {
			targets[id] = seg.start + int64(pos)
		}
	}
}

func hasEncryptedMP4Track(ctx context.Context, src io.ReaderAt, size int64) bool {
	r := &probeIndexReader{ctx: ctx, src: src, size: size, left: 4 << 20}
	for off, n := int64(0), 0; off < size && n < 256; n++ {
		h, err := r.read(off, 8)
		if err != nil {
			return false
		}
		boxSize, hdr := int64(binary.BigEndian.Uint32(h)), int64(8)
		if boxSize == 1 {
			x, err := r.read(off+8, 8)
			if err != nil {
				return false
			}
			u := binary.BigEndian.Uint64(x)
			if u > uint64(size) {
				return false
			}
			boxSize, hdr = int64(u), 16
		} else if boxSize == 0 {
			boxSize = size - off
		}
		if boxSize < hdr || boxSize > size-off {
			return false
		}
		if string(h[4:8]) == "moov" {
			b, err := r.read(off+hdr, int(boxSize-hdr))
			if err != nil {
				return false
			}
			as, err := mp4Atoms(b)
			if err != nil {
				return false
			}
			for _, a := range as {
				if a.kind != "trak" {
					continue
				}
				stsd := mp4Child(mp4Child(mp4Child(mp4Child(a.data, "mdia"), "minf"), "stbl"), "stsd")
				if len(stsd) < 8 {
					continue
				}
				entries, err := mp4Atoms(stsd[8:])
				if err != nil {
					continue
				}
				for _, e := range entries {
					if e.kind == "encv" || e.kind == "enca" || e.kind == "enct" || e.kind == "encs" {
						return true
					}
					if bytes.Contains(e.data, []byte("sinf")) {
						return true
					}
				}
			}
			return false
		}
		off += boxSize
	}
	return false
}

// extractContainerSeekIndex parses Matroska Cues or MP4 sync-sample / sidx
// tables from src without reading media payloads.
func extractContainerSeekIndex(ctx context.Context, src io.ReaderAt, size int64) []core.KeyframePoint {
	r := &probeIndexReader{ctx: ctx, src: src, size: size, left: seekIndexBudget}
	b, err := r.read(0, 4)
	if err != nil {
		return nil
	}
	var pts []core.KeyframePoint
	if binary.BigEndian.Uint32(b) == mkvIDEBML {
		pts, _ = r.matroskaSeekIndex()
	} else {
		pts, _ = r.mp4SeekIndex()
	}
	sort.Slice(pts, func(i, j int) bool {
		if pts[i].Offset == pts[j].Offset {
			return pts[i].Time < pts[j].Time
		}
		return pts[i].Offset < pts[j].Offset
	})
	out := pts[:0]
	for _, pt := range pts {
		if pt.Offset < 0 || pt.Offset >= size || pt.Time < 0 {
			continue
		}
		if len(out) > 0 && (pt.Offset <= out[len(out)-1].Offset || pt.Time < out[len(out)-1].Time) {
			continue
		}
		out = append(out, pt)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (r *probeIndexReader) matroskaSeekIndex() ([]core.KeyframePoint, error) {
	var seg ebmlSpan
	for off, n := int64(0), 0; off < r.size && n < 32; n++ {
		e, err := r.ebmlElement(off, r.size)
		if err != nil {
			return nil, err
		}
		if e.id == mkvIDSegment {
			seg = e
			break
		}
		off = e.end
	}
	if seg.id == 0 {
		return nil, errSeekIndex
	}
	scale := uint64(1_000_000)
	video := uint64(0)
	var cues []byte
	seenInfo, seenTracks := false, false
	targets := map[uint64]int64{}
	visited := map[int64]bool{}

	inspect := func(e ebmlSpan) error {
		if e.id != mkvIDSeekHead && e.id != mkvIDInfo && e.id != mkvIDTracks && e.id != mkvIDCues {
			return nil
		}
		b, err := r.read(e.start, int(e.end-e.start))
		if err != nil {
			return err
		}
		children, err := parseEBMLChildren(b)
		if err != nil {
			return err
		}
		switch e.id {
		case mkvIDCues:
			cues = b
		case mkvIDInfo:
			seenInfo = true
			for _, c := range children {
				if c.id == mkvIDTimecodeScl {
					scale = ebmlUint(c.b)
				}
			}
		case mkvIDTracks:
			seenTracks = true
			for _, c := range children {
				if c.id != mkvIDTrackEntry {
					continue
				}
				cs, _ := parseEBMLChildren(c.b)
				var num, typ uint64
				for _, v := range cs {
					if v.id == mkvIDTrackNum {
						num = ebmlUint(v.b)
					}
					if v.id == mkvIDTrackType {
						typ = ebmlUint(v.b)
					}
				}
				if typ == 1 && video == 0 {
					video = num
				}
			}
		case mkvIDSeekHead:
			collectMKVSeekTargets(b, seg, targets)
		}
		return nil
	}

	clusters := 0
	for off, n := seg.start, 0; off < seg.end && n < 8192; n++ {
		e, err := r.ebmlElement(off, seg.end)
		if err != nil {
			return nil, err
		}
		visited[off] = true
		if e.id == mkvIDCluster {
			clusters++
			if targets[mkvIDCues] > 0 || cues != nil || clusters > 64 {
				break
			}
		}
		if err := inspect(e); err != nil {
			return nil, err
		}
		if cues != nil && seenInfo && seenTracks {
			break
		}
		if e.end <= off {
			return nil, errSeekIndex
		}
		off = e.end
	}

	for _, id := range []uint64{mkvIDInfo, mkvIDTracks, mkvIDCues} {
		off, ok := targets[id]
		if !ok || visited[off] {
			continue
		}
		e, err := r.ebmlElement(off, seg.end)
		if err != nil || e.id != id {
			return nil, errSeekIndex
		}
		if err := inspect(e); err != nil {
			return nil, err
		}
	}
	if cues == nil || scale == 0 {
		return nil, errSeekIndex
	}
	cs, err := parseEBMLChildren(cues)
	if err != nil {
		return nil, err
	}
	var pts []core.KeyframePoint
	for _, c := range cs {
		if c.id != mkvIDCuePoint {
			continue
		}
		fields, err := parseEBMLChildren(c.b)
		if err != nil {
			return nil, err
		}
		var stamp uint64
		hasTime := false
		for _, v := range fields {
			if v.id == mkvIDCueTime {
				stamp = ebmlUint(v.b)
				hasTime = true
			}
		}
		if !hasTime {
			continue
		}
		for _, v := range fields {
			if v.id != mkvIDCueTrackPos {
				continue
			}
			ps, err := parseEBMLChildren(v.b)
			if err != nil {
				return nil, err
			}
			var track, pos uint64
			hasPos := false
			for _, p := range ps {
				if p.id == mkvIDCueTrack {
					track = ebmlUint(p.b)
				}
				if p.id == mkvIDCueCluster {
					pos = ebmlUint(p.b)
					hasPos = true
				}
			}
			if hasPos && (video == 0 || track == video) && pos < uint64(seg.end-seg.start) && stamp <= uint64(1<<63-1)/scale {
				pts = append(pts, core.KeyframePoint{
					Offset: seg.start + int64(pos),
					Time:   time.Duration(stamp * scale),
				})
			}
		}
	}
	return pts, nil
}

type mp4Atom struct {
	kind string
	data []byte
}

func mp4Atoms(b []byte) ([]mp4Atom, error) {
	var out []mp4Atom
	for len(b) > 0 {
		if len(b) < 8 {
			return nil, errSeekIndex
		}
		n := uint64(binary.BigEndian.Uint32(b))
		h := 8
		if n == 1 {
			if len(b) < 16 {
				return nil, errSeekIndex
			}
			n = binary.BigEndian.Uint64(b[8:])
			h = 16
		}
		if n == 0 {
			n = uint64(len(b))
		}
		if n < uint64(h) || n > uint64(len(b)) {
			return nil, errSeekIndex
		}
		out = append(out, mp4Atom{kind: string(b[4:8]), data: b[h:int(n)]})
		b = b[int(n):]
		if len(out) > maxSeekIndexEntries {
			return nil, errSeekIndex
		}
	}
	return out, nil
}

func mp4Child(b []byte, kind string) []byte {
	as, err := mp4Atoms(b)
	if err != nil {
		return nil
	}
	for _, a := range as {
		if a.kind == kind {
			return a.data
		}
	}
	return nil
}

func mp4U32(b []byte, off int) uint32 { return binary.BigEndian.Uint32(b[off : off+4]) }

func mp4TableCount(b []byte, width int) (int, error) {
	if len(b) < 8 {
		return 0, errSeekIndex
	}
	n := uint64(mp4U32(b, 4))
	if n > maxSeekIndexEntries || n*uint64(width) > uint64(len(b)-8) {
		return 0, errSeekIndex
	}
	return int(n), nil
}

func mp4MovieScale(mvhd []byte) uint32 {
	if len(mvhd) < 16 {
		return 0
	}
	off := 12
	if mvhd[0] == 1 {
		off = 20
	}
	if len(mvhd) < off+4 {
		return 0
	}
	return mp4U32(mvhd, off)
}

func mp4TrackEditOffset(trak []byte, scale, movieScale uint32) (float64, error) {
	b := mp4Child(mp4Child(trak, "edts"), "elst")
	if b == nil {
		return 0, nil
	}
	if len(b) < 8 || b[0] > 1 {
		return 0, errSeekIndex
	}
	width := 12
	if b[0] == 1 {
		width = 20
	}
	n, err := mp4TableCount(b, width)
	if err != nil || n > 8 {
		return 0, errSeekIndex
	}
	var delay, offset float64
	found := false
	for i := 0; i < n; i++ {
		v := b[8+i*width:]
		var duration uint64
		var media int64
		rateOff := 8
		if b[0] == 1 {
			duration = binary.BigEndian.Uint64(v)
			media = int64(binary.BigEndian.Uint64(v[8:]))
			rateOff = 16
		} else {
			duration = uint64(mp4U32(v, 0))
			media = int64(int32(mp4U32(v, 4)))
		}
		if mp4U32(v, rateOff) != 0x10000 {
			return 0, errSeekIndex
		}
		if media == -1 && !found {
			if movieScale == 0 {
				return 0, errSeekIndex
			}
			delay += float64(duration) * float64(scale) / float64(movieScale)
		} else if media >= 0 && !found {
			offset = delay - float64(media)
			found = true
		} else {
			return 0, errSeekIndex
		}
	}
	return offset, nil
}

func (r *probeIndexReader) mp4SeekIndex() ([]core.KeyframePoint, error) {
	var sidxPts []core.KeyframePoint
	for off, n := int64(0), 0; off < r.size && n < 1024; n++ {
		h, err := r.read(off, 8)
		if err != nil {
			return nil, err
		}
		size := int64(binary.BigEndian.Uint32(h))
		head := int64(8)
		if size == 1 {
			x, err := r.read(off+8, 8)
			if err != nil {
				return nil, err
			}
			u := binary.BigEndian.Uint64(x)
			if u > uint64(r.size) {
				return nil, errSeekIndex
			}
			size = int64(u)
			head = 16
		}
		if size == 0 {
			size = r.size - off
		}
		if size < head || size > r.size-off {
			return nil, errSeekIndex
		}
		kind := string(h[4:8])
		if kind == "moov" {
			b, err := r.read(off+head, int(size-head))
			if err != nil {
				return nil, err
			}
			as, err := mp4Atoms(b)
			if err != nil {
				return nil, err
			}
			mScale := mp4MovieScale(mp4Child(b, "mvhd"))
			for _, a := range as {
				if a.kind == "trak" {
					if pts, err := mp4TrackSeekPoints(a.data, r.size, mScale); err == nil && len(pts) > 0 {
						return pts, nil
					}
				}
			}
		}
		if kind == "sidx" && sidxPts == nil && size-head <= 1<<20 {
			b, err := r.read(off+head, int(size-head))
			if err != nil {
				return nil, err
			}
			sidxPts, _ = parseMP4Sidx(b, off+size, r.size)
		}
		off += size
	}
	if len(sidxPts) > 0 {
		return sidxPts, nil
	}
	return nil, errSeekIndex
}

func parseMP4Sidx(b []byte, base, fileSize int64) ([]core.KeyframePoint, error) {
	if len(b) < 12 {
		return nil, errSeekIndex
	}
	version := b[0]
	timescale := mp4U32(b, 8)
	if timescale == 0 {
		return nil, errSeekIndex
	}
	var ept, first uint64
	pos := 12
	if version == 0 {
		if len(b) < pos+12 {
			return nil, errSeekIndex
		}
		ept = uint64(mp4U32(b, pos))
		first = uint64(mp4U32(b, pos+4))
		pos += 8
	} else if version == 1 {
		if len(b) < pos+20 {
			return nil, errSeekIndex
		}
		ept = binary.BigEndian.Uint64(b[pos:])
		first = binary.BigEndian.Uint64(b[pos+8:])
		pos += 16
	} else {
		return nil, errSeekIndex
	}
	count := int(binary.BigEndian.Uint16(b[pos+2:]))
	pos += 4
	if count == 0 || count > maxSeekIndexEntries || pos+count*12 > len(b) {
		return nil, errSeekIndex
	}
	off := base + int64(first)
	stamp := ept
	var pts []core.KeyframePoint
	for i := 0; i < count; i++ {
		ref := b[pos+i*12:]
		size := mp4U32(ref, 0) & 0x7fffffff
		dur := mp4U32(ref, 4)
		if off < 0 || off >= fileSize {
			return nil, errSeekIndex
		}
		seconds := float64(stamp) / float64(timescale)
		if seconds < float64(time.Duration(1<<63-1)/time.Second) {
			pts = append(pts, core.KeyframePoint{Offset: off, Time: time.Duration(seconds * float64(time.Second))})
		}
		off += int64(size)
		stamp += uint64(dur)
	}
	return pts, nil
}

func mp4TrackSeekPoints(trak []byte, fileSize int64, movieScale uint32) ([]core.KeyframePoint, error) {
	mdia := mp4Child(trak, "mdia")
	hdlr := mp4Child(mdia, "hdlr")
	if len(hdlr) < 12 || string(hdlr[8:12]) != "vide" {
		return nil, errSeekIndex
	}
	mdhd := mp4Child(mdia, "mdhd")
	if len(mdhd) < 16 {
		return nil, errSeekIndex
	}
	tsOff := 12
	if mdhd[0] == 1 {
		tsOff = 20
	}
	if len(mdhd) < tsOff+4 {
		return nil, errSeekIndex
	}
	scale := mp4U32(mdhd, tsOff)
	if scale == 0 {
		return nil, errSeekIndex
	}
	edit, err := mp4TrackEditOffset(trak, scale, movieScale)
	if err != nil {
		return nil, err
	}
	stbl := mp4Child(mp4Child(mdia, "minf"), "stbl")
	sz := mp4Child(stbl, "stsz")
	if len(sz) < 12 {
		return nil, errSeekIndex
	}
	fixed, count := mp4U32(sz, 4), mp4U32(sz, 8)
	if count == 0 || count > maxSeekIndexEntries {
		return nil, errSeekIndex
	}
	if fixed == 0 && uint64(count)*4 > uint64(len(sz)-12) {
		return nil, errSeekIndex
	}
	sizes := make([]uint32, count)
	for i := range sizes {
		sizes[i] = fixed
		if fixed == 0 {
			sizes[i] = mp4U32(sz, 12+i*4)
		}
	}
	chunks := mp4Child(stbl, "stco")
	wide := false
	if chunks == nil {
		chunks = mp4Child(stbl, "co64")
		wide = true
	}
	w := 4
	if wide {
		w = 8
	}
	nc, err := mp4TableCount(chunks, w)
	if err != nil {
		return nil, err
	}
	sc := mp4Child(stbl, "stsc")
	ns, err := mp4TableCount(sc, 12)
	if err != nil || ns == 0 || mp4U32(sc, 8) != 1 {
		return nil, errSeekIndex
	}
	for i := 0; i < ns; i++ {
		at := 8 + i*12
		if mp4U32(sc, at+4) == 0 || mp4U32(sc, at) > uint32(nc) || (i > 0 && mp4U32(sc, at) <= mp4U32(sc, at-12)) {
			return nil, errSeekIndex
		}
	}
	timing := mp4Child(stbl, "stts")
	nt, err := mp4TableCount(timing, 8)
	if err != nil {
		return nil, err
	}
	times := make([]uint64, count)
	sample := 0
	var clock uint64
	for i := 0; i < nt; i++ {
		at := 8 + i*8
		n, delta := mp4U32(timing, at), mp4U32(timing, at+4)
		if n > count-uint32(sample) {
			return nil, errSeekIndex
		}
		for j := uint32(0); j < n; j++ {
			times[sample] = clock
			clock += uint64(delta)
			sample++
		}
	}
	if sample != int(count) {
		return nil, errSeekIndex
	}
	composition := mp4Child(stbl, "ctts")
	cto := make([]int64, count)
	if composition != nil {
		n, err := mp4TableCount(composition, 8)
		if err != nil || composition[0] > 1 {
			return nil, errSeekIndex
		}
		sample = 0
		for i := 0; i < n; i++ {
			at := 8 + i*8
			run := mp4U32(composition, at)
			v := int64(mp4U32(composition, at+4))
			if composition[0] == 1 {
				v = int64(int32(v))
			}
			if run > count-uint32(sample) {
				return nil, errSeekIndex
			}
			for j := uint32(0); j < run; j++ {
				cto[sample] = v
				sample++
			}
		}
		if sample != int(count) {
			return nil, errSeekIndex
		}
	}
	syncBox := mp4Child(stbl, "stss")
	keys := map[uint32]bool{}
	if syncBox != nil {
		n, err := mp4TableCount(syncBox, 4)
		if err != nil {
			return nil, err
		}
		for i := 0; i < n; i++ {
			k := mp4U32(syncBox, 8+i*4)
			if k == 0 || k > count {
				return nil, errSeekIndex
			}
			keys[k] = true
		}
	}
	var pts []core.KeyframePoint
	sample = 0
	scRow := 0
	for chunk := 1; chunk <= nc; chunk++ {
		for scRow+1 < ns && int(mp4U32(sc, 8+(scRow+1)*12)) <= chunk {
			scRow++
		}
		n := mp4U32(sc, 8+scRow*12+4)
		if n > count-uint32(sample) {
			return nil, errSeekIndex
		}
		var off uint64
		if wide {
			off = binary.BigEndian.Uint64(chunks[8+(chunk-1)*8:])
		} else {
			off = uint64(mp4U32(chunks, 8+(chunk-1)*4))
		}
		for j := uint32(0); j < n; j++ {
			if off > uint64(fileSize) || uint64(sizes[sample]) > uint64(fileSize)-off {
				return nil, errSeekIndex
			}
			stamp := float64(times[sample]) + float64(cto[sample]) + edit
			if (syncBox == nil || keys[uint32(sample+1)]) && stamp >= 0 {
				seconds := stamp / float64(scale)
				if seconds < float64(time.Duration(1<<63-1)/time.Second) {
					pts = append(pts, core.KeyframePoint{Offset: int64(off), Time: time.Duration(seconds * float64(time.Second))})
				}
			}
			off += uint64(sizes[sample])
			sample++
		}
	}
	if sample != int(count) {
		return nil, errSeekIndex
	}
	return pts, nil
}
