package aiolib

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func mustBuildProbeJSON(t *testing.T, p CachedProbe) string {
	t.Helper()
	if p.FactsVersion == 0 {
		p.FactsVersion = core.ProbeFactsVersion
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal CachedProbe: %v", err)
	}
	return string(b)
}

func TestLibraryReadyProbeLookupAndFiltering(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestStore(t)
	lib := &Library{Store: st}

	probe := CachedProbe{
		FactsVersion: core.ProbeFactsVersion,
		Info: core.MediaInfo{
			Container: "mkv",
			Duration:  2*time.Hour + 19*time.Minute,
			Size:      4 << 30,
			FileSize:  4 << 30,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, FrameRate: 23.976},
				{Index: 1, Type: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true},
				{Index: 2, Type: "audio", Codec: "eac3", Channels: 6, Language: "jpn"},
				{Index: 3, Type: "subtitle", Codec: "srt", Language: "eng", Default: true},
				{Index: 4, Type: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "jpn"},
			},
		},
		SeekIndex: []core.KeyframePoint{
			{Time: 0, Offset: 4096},
			{Time: 5 * time.Second, Offset: 1048576},
		},
		FileName: "Movie.2024.2160p.mkv",
		FileSize: 4 << 30,
	}
	probeJSON := mustBuildProbeJSON(t, probe)

	// Persist ready movie release under profile "4K".
	saved, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey:     550,
		ReleaseID:      "rel-4k",
		ReleaseTitle:   "Fight.Club.1999.2160p.REMUX",
		Indexer:        "nzbgeek",
		QualityProfile: "4K",
		SizeBytes:      4 << 30,
		NZBBlobKey:     "blob:nzb-4k",
		Status:         ReleaseReady,
		ProbeJSON:      probeJSON,
	})
	if err != nil {
		t.Fatalf("UpsertValidatedRelease: %v", err)
	}

	// Exact profile match succeeds and derives bitrate when omitted.
	info, relID, ok := lib.ReadyProbeForTitle(ctx, 550, 0, 0, "4K")
	if !ok || relID != "rel-4k" {
		t.Fatalf("ReadyProbeForTitle(4K) = (%v, %q, %v), want hit rel-4k", info.Container, relID, ok)
	}
	if info.Estimated || info.Container != "mkv" || info.BitrateKbps <= 0 {
		t.Fatalf("unexpected info: estimated=%v container=%q bitrate=%d", info.Estimated, info.Container, info.BitrateKbps)
	}
	if len(info.Streams) != 5 || len(info.Keyframes) != 2 {
		t.Fatalf("streams=%d keyframes=%d, want 5/2", len(info.Streams), len(info.Keyframes))
	}

	// Non-matching profile must not leak a different profile's probe.
	if _, _, ok := lib.ReadyProbeForTitle(ctx, 550, 0, 0, "1080p"); ok {
		t.Fatalf("ReadyProbeForTitle(1080p) unexpectedly matched 4K release")
	}

	// Empty profile falls back to the ready row for the slot.
	if _, relID, ok := lib.ReadyProbeForTitle(ctx, 550, 0, 0, ""); !ok || relID != "rel-4k" {
		t.Fatalf("ReadyProbeForTitle(empty profile) = (%q, %v), want rel-4k/true", relID, ok)
	}

	// Lookup by release ID returns the same probe with SeekIndex populated.
	byID, ok := lib.ReadyProbeByReleaseID(ctx, "rel-4k")
	if !ok || len(byID.Streams) != 5 || len(byID.Keyframes) != 2 {
		t.Fatalf("ReadyProbeByReleaseID = (ok=%v streams=%d keyframes=%d), want true/5/2", ok, len(byID.Streams), len(byID.Keyframes))
	}

	// Decayed releases must NOT be served.
	if err := st.SetReleaseStatus(ctx, saved.ID, ReleaseDecayed); err != nil {
		t.Fatalf("SetReleaseStatus: %v", err)
	}
	if _, _, ok := lib.ReadyProbeForTitle(ctx, 550, 0, 0, "4K"); ok {
		t.Fatalf("decayed release still served by ReadyProbeForTitle")
	}
	if _, ok := lib.ReadyProbeByReleaseID(ctx, "rel-4k"); ok {
		t.Fatalf("decayed release still served by ReadyProbeByReleaseID")
	}

	// Corrupt or stale probe_json is treated as a miss.
	if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey:     551,
		ReleaseID:      "rel-corrupt",
		ReleaseTitle:   "Corrupt.Release",
		Indexer:        "nzbgeek",
		QualityProfile: "1080p",
		NZBBlobKey:     "blob:nzb-corrupt",
		Status:         ReleaseReady,
		ProbeJSON:      `{"factsVersion":0,"info":{}}`,
	}); err != nil {
		t.Fatalf("UpsertValidatedRelease corrupt: %v", err)
	}
	if _, _, ok := lib.ReadyProbeForTitle(ctx, 551, 0, 0, "1080p"); ok {
		t.Fatalf("stale/corrupt probe_json unexpectedly returned hit")
	}
}

func TestHeadTailWindowCacheHitPartialAndEvictedFallback(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestStore(t)
	cache := newTestBlobCache(t, blobcache.Options{})
	ns := cache.Namespace(ProbeCacheNamespace, blobcache.Quota{})

	const fileSize int64 = 100 << 10 // 100 KiB
	const headLen int64 = 16 << 10   // 16 KiB
	const tailLen int64 = 16 << 10   // 16 KiB
	const tailOffset = fileSize - tailLen

	full := make([]byte, fileSize)
	for i := range full {
		full[i] = byte((i*31 + (i>>8)*7 + (i>>16)*13 + 17) & 0xff)
	}

	headRef, err := ns.Put(ctx, "rel-1/head", bytes.NewReader(full[:headLen]), headLen)
	if err != nil {
		t.Fatalf("Put head: %v", err)
	}
	tailRef, err := ns.Put(ctx, "rel-1/tail", bytes.NewReader(full[tailOffset:]), tailLen)
	if err != nil {
		t.Fatalf("Put tail: %v", err)
	}

	probeJSON := mustBuildProbeJSON(t, CachedProbe{
		FactsVersion: core.ProbeFactsVersion,
		Info: core.MediaInfo{
			Container: "mkv",
			Duration:  time.Minute,
			Size:      fileSize,
			FileSize:  fileSize,
			Streams:   []core.StreamInfo{{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080}},
		},
		FileSize:   fileSize,
		HeadLength: headLen,
		TailOffset: tailOffset,
		TailLength: tailLen,
	})

	if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey:     101,
		ReleaseID:      "rel-1",
		ReleaseTitle:   "Movie.1080p",
		Indexer:        "geek",
		QualityProfile: "1080p",
		SizeBytes:      fileSize,
		NZBBlobKey:     "blob:nzb-1",
		Status:         ReleaseReady,
		ProbeJSON:      probeJSON,
		HeadBlobKey:    headRef.String(),
		TailBlobKey:    tailRef.String(),
	}); err != nil {
		t.Fatalf("UpsertValidatedRelease: %v", err)
	}

	lib := &Library{Store: st, ProbeBlobs: ns}

	// Mismatched file size must return nil window (never serve mismatched bytes).
	if win, err := lib.OpenHeadTail(ctx, "rel-1", fileSize+1); err != nil || win != nil {
		t.Fatalf("OpenHeadTail(mismatched size) = (%v, %v), want (nil, nil)", win, err)
	}

	win, err := lib.OpenHeadTail(ctx, "rel-1", fileSize)
	if err != nil || win == nil {
		t.Fatalf("OpenHeadTail = (%v, %v), want non-nil window", win, err)
	}

	var fetchCalls [][2]int64
	fetch := func(_ context.Context, dst []byte, off int64) (int, error) {
		fetchCalls = append(fetchCalls, [2]int64{off, int64(len(dst))})
		return copy(dst, full[off:]), nil
	}

	// 1. Pure head hit: 0 backing fetches.
	buf := make([]byte, 4096)
	n, cacheOnly, err := win.ReadThrough(ctx, buf, 0, fetch)
	if err != nil || n != len(buf) || !cacheOnly || len(fetchCalls) != 0 {
		t.Fatalf("head hit: n=%d cacheOnly=%v err=%v fetches=%v", n, cacheOnly, err, fetchCalls)
	}
	if !bytes.Equal(buf, full[:4096]) {
		t.Fatalf("head bytes mismatch")
	}

	// 2. Pure tail hit: 0 backing fetches.
	n, cacheOnly, err = win.ReadThrough(ctx, buf, fileSize-4096, fetch)
	if err != nil || n != len(buf) || !cacheOnly || len(fetchCalls) != 0 {
		t.Fatalf("tail hit: n=%d cacheOnly=%v err=%v fetches=%v", n, cacheOnly, err, fetchCalls)
	}
	if !bytes.Equal(buf, full[fileSize-4096:]) {
		t.Fatalf("tail bytes mismatch")
	}

	// 3. Straddling head boundary: only uncovered suffix hits backing fetch.
	span := make([]byte, 8192)
	off := headLen - 2048
	n, cacheOnly, err = win.ReadThrough(ctx, span, off, fetch)
	if err != nil || n != len(span) || cacheOnly {
		t.Fatalf("head straddle: n=%d cacheOnly=%v err=%v", n, cacheOnly, err)
	}
	if len(fetchCalls) != 1 || fetchCalls[0] != [2]int64{headLen, 6144} {
		t.Fatalf("head straddle fetches = %v, want [[%d 6144]]", fetchCalls, headLen)
	}
	if !bytes.Equal(span, full[off:off+8192]) {
		t.Fatalf("head straddle bytes mismatch")
	}

	// 4. Straddling tail boundary: only uncovered prefix hits backing fetch.
	fetchCalls = nil
	off = tailOffset - 3072
	n, cacheOnly, err = win.ReadThrough(ctx, span, off, fetch)
	if err != nil || n != len(span) || cacheOnly {
		t.Fatalf("tail straddle: n=%d cacheOnly=%v err=%v", n, cacheOnly, err)
	}
	if len(fetchCalls) != 1 || fetchCalls[0] != [2]int64{off, 3072} {
		t.Fatalf("tail straddle fetches = %v, want [[%d 3072]]", fetchCalls, off)
	}
	if !bytes.Equal(span, full[off:off+8192]) {
		t.Fatalf("tail straddle bytes mismatch")
	}

	if err := win.Close(); err != nil {
		t.Fatalf("win.Close: %v", err)
	}

	// 5. Partial eviction: evict ONLY head blob; tail must still serve from cache
	// while head transparently falls back to fetch.
	if _, err := cache.EvictFile(ProbeCacheNamespace, headRef); err != nil {
		t.Fatalf("EvictFile(head): %v", err)
	}
	win2, err := lib.OpenHeadTail(ctx, "rel-1", fileSize)
	if err != nil || win2 == nil {
		t.Fatalf("OpenHeadTail after head eviction = (%v, %v), want tail-only window", win2, err)
	}
	fetchCalls = nil
	n, cacheOnly, err = win2.ReadThrough(ctx, buf, 0, fetch)
	if err != nil || n != len(buf) || cacheOnly || len(fetchCalls) != 1 {
		t.Fatalf("evicted head fallback: n=%d cacheOnly=%v err=%v fetches=%v", n, cacheOnly, err, fetchCalls)
	}
	if !bytes.Equal(buf, full[:4096]) {
		t.Fatalf("evicted head bytes mismatch")
	}
	fetchCalls = nil
	n, cacheOnly, err = win2.ReadThrough(ctx, buf, fileSize-4096, fetch)
	if err != nil || n != len(buf) || !cacheOnly || len(fetchCalls) != 0 {
		t.Fatalf("surviving tail hit: n=%d cacheOnly=%v err=%v fetches=%v", n, cacheOnly, err, fetchCalls)
	}
	if err := win2.Close(); err != nil {
		t.Fatalf("win2.Close: %v", err)
	}

	// 6. Full eviction: evict tail as well; OpenHeadTail returns (nil, nil).
	if _, err := cache.ClearFiles(); err != nil {
		t.Fatalf("ClearFiles: %v", err)
	}
	if win3, err := lib.OpenHeadTail(ctx, "rel-1", fileSize); err != nil || win3 != nil {
		t.Fatalf("OpenHeadTail after full eviction = (%v, %v), want (nil, nil)", win3, err)
	}
}

// countingFetcher wraps core.ArticleFetcher to count NNTP Body calls so tests
// prove head/tail startup reads hit blobcache with zero NNTP fetches and fall
// back transparently to NNTP once evicted.
type countingFetcher struct {
	inner core.ArticleFetcher
	bodyN atomic.Int64
}

func (c *countingFetcher) Body(ctx context.Context, msgID string, groups []string, prio core.Priority) ([]byte, error) {
	c.bodyN.Add(1)
	return c.inner.Body(ctx, msgID, groups, prio)
}

func (c *countingFetcher) BodyPart(ctx context.Context, msgID string, groups []string, prio core.Priority) ([]byte, core.ArticlePart, error) {
	c.bodyN.Add(1)
	return c.inner.BodyPart(ctx, msgID, groups, prio)
}

func (c *countingFetcher) Stat(ctx context.Context, msgID string) (bool, error) {
	return c.inner.Stat(ctx, msgID)
}

func TestStreamEngineServesCachedHeadTailAndFallsBackToNNTPOnEviction(t *testing.T) {
	ctx := context.Background()
	raw := loadNativeProbeFixture(t, "h264_aac_srt_chapters.mkv")
	// Pad a valid MKV payload into a multi-article file so head, middle, and
	// tail live in distinct NNTP articles.
	payload := make([]byte, max(len(raw)+64<<10, 128<<10))
	copy(payload, raw)
	for i := len(raw); i < len(payload); i++ {
		payload[i] = byte((i*13 + 7) & 0xff)
	}

	srv := nntptest.Start(t, nntptest.Options{})
	post, err := srv.Post(map[string][]byte{"Movie.2024.1080p.mkv": payload}, 16<<10, nntptest.PostOptions{})
	if err != nil {
		t.Fatalf("srv.Post: %v", err)
	}
	nzbData := post.NZB

	pool := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})

	st, _ := newTestStore(t)
	blobs := newTestBlobCache(t, blobcache.Options{})

	// 1. Validate/cache head + tail + probe_json via ProbeCacher (WI-5032).
	probeEngine := newTestStreamEngine(t, pool)
	cacher, err := NewProbeCacher(probeEngine, blobs, ProbeCacheOptions{
		HeadBytes: 24 << 10,
		TailBytes: 24 << 10,
	})
	if err != nil {
		t.Fatalf("NewProbeCacher: %v", err)
	}
	saved, res, err := cacher.CacheAndPersist(ctx, st, ValidatedRelease{
		CatalogKey:     9001,
		ReleaseID:      "rel-nntp-1",
		ReleaseTitle:   "Movie.2024.1080p",
		Indexer:        "test",
		QualityProfile: "1080p",
		NZBBlobKey:     "blob:nzb-nntp-1",
		Status:         ReleaseReady,
	}, nzbData)
	if err != nil {
		t.Fatalf("CacheAndPersist: %v", err)
	}
	if saved.HeadBlobKey == "" || saved.TailBlobKey == "" || res.ProbeJSON == "" {
		t.Fatalf("expected non-empty head/tail keys and probe_json: %+v", saved)
	}

	lib := &Library{Store: st, ProbeBlobs: cacher.Namespace()}

	// 2. Open through a fresh stream.Engine wired with HeadTailCache.
	counter := &countingFetcher{inner: pool}
	eng := stream.New(counter, nil, stream.Options{
		ReadAheadMin:  1,
		ReadAheadMax:  1,
		Retries:       0,
		HeadTailCache: lib,
	}, nil)
	t.Cleanup(func() { _ = eng.Close() })

	src, err := eng.Open(ctx, "rel-nntp-1", nzbData)
	if err != nil {
		t.Fatalf("eng.Open: %v", err)
	}

	// Reset NNTP counter after Open (which resolves NZB plan) and verify
	// initial head and tail reads hit local blobcache with ZERO NNTP fetches.
	counter.bodyN.Store(0)

	headBuf := make([]byte, 16<<10)
	if n, err := src.ReadAt(headBuf, 0); err != nil || n != len(headBuf) {
		t.Fatalf("head ReadAt: n=%d err=%v", n, err)
	}
	if !bytes.Equal(headBuf, payload[:len(headBuf)]) {
		t.Fatalf("cached head bytes mismatch")
	}

	tailBuf := make([]byte, 16<<10)
	tailOff := int64(len(payload) - len(tailBuf))
	if n, err := src.ReadAt(tailBuf, tailOff); err != nil || n != len(tailBuf) {
		t.Fatalf("tail ReadAt: n=%d err=%v", n, err)
	}
	if !bytes.Equal(tailBuf, payload[tailOff:]) {
		t.Fatalf("cached tail bytes mismatch")
	}
	if got := counter.bodyN.Load(); got != 0 {
		t.Fatalf("head+tail cache hit triggered %d NNTP fetches, want 0", got)
	}

	// Reading the uncached middle transparently hits NNTP.
	midOff := int64(48 << 10)
	midBuf := make([]byte, 8<<10)
	if n, err := src.ReadAt(midBuf, midOff); err != nil || n != len(midBuf) {
		t.Fatalf("middle ReadAt: n=%d err=%v", n, err)
	}
	if !bytes.Equal(midBuf, payload[midOff:midOff+int64(len(midBuf))]) {
		t.Fatalf("middle bytes mismatch")
	}
	if got := counter.bodyN.Load(); got == 0 {
		t.Fatalf("middle read expected NNTP fetch, got 0")
	}
	if err := src.Close(); err != nil {
		t.Fatalf("src.Close: %v", err)
	}

	// 3. Evict /cache blobs and verify fresh Open transparently falls back to NNTP.
	if _, err := blobs.ClearFiles(); err != nil {
		t.Fatalf("ClearFiles: %v", err)
	}

	eng2 := stream.New(counter, nil, stream.Options{
		ReadAheadMin:  1,
		ReadAheadMax:  1,
		Retries:       0,
		HeadTailCache: lib,
	}, nil)
	t.Cleanup(func() { _ = eng2.Close() })

	src2, err := eng2.Open(ctx, "rel-nntp-1", nzbData)
	if err != nil {
		t.Fatalf("eng2.Open after eviction: %v", err)
	}
	defer func() { _ = src2.Close() }()

	counter.bodyN.Store(0)
	headEvicted := make([]byte, 16<<10)
	if n, err := src2.ReadAt(headEvicted, 0); err != nil || n != len(headEvicted) {
		t.Fatalf("evicted head ReadAt: n=%d err=%v", n, err)
	}
	if !bytes.Equal(headEvicted, payload[:len(headEvicted)]) {
		t.Fatalf("evicted head bytes mismatch")
	}
	tailEvicted := make([]byte, 16<<10)
	if n, err := src2.ReadAt(tailEvicted, tailOff); err != nil || n != len(tailEvicted) {
		t.Fatalf("evicted tail ReadAt: n=%d err=%v", n, err)
	}
	if !bytes.Equal(tailEvicted, payload[tailOff:]) {
		t.Fatalf("evicted tail bytes mismatch")
	}
	if got := counter.bodyN.Load(); got == 0 {
		t.Fatalf("evicted head+tail read expected NNTP fallback fetches, got 0")
	}
	// Verify errors.Is(io.EOF) past end of file still behaves per io.ReaderAt.
	if _, err := src2.ReadAt(make([]byte, 16), int64(len(payload))); !errors.Is(err, io.EOF) {
		t.Fatalf("past-EOF ReadAt err = %v, want io.EOF", err)
	}
}
