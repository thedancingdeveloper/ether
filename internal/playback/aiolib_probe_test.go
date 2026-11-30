package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func newTestAIOLib(t *testing.T) (*aiolib.Library, *aiolib.Store, *blobcache.Cache) {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st, err := aiolib.NewStore(db, nil)
	if err != nil {
		t.Fatalf("aiolib.NewStore: %v", err)
	}
	blobs, err := blobcache.Open(t.TempDir(), blobcache.Options{SweepPeriod: -1})
	if err != nil {
		t.Fatalf("blobcache.Open: %v", err)
	}
	t.Cleanup(func() { _ = blobs.Close() })
	ns := blobs.Namespace(aiolib.ProbeCacheNamespace, blobcache.Quota{})
	return &aiolib.Library{Store: st, ProbeBlobs: ns}, st, blobs
}

func TestPlaybackServesValidatedProbeAndHeadTailCacheWithEvictionFallback(t *testing.T) {
	ctx := context.Background()
	const fileSize int64 = 128 << 10 // 128 KiB
	const headLen int64 = 16 << 10
	const tailLen int64 = 16 << 10
	const tailOffset = fileSize - tailLen

	rel := mkv("rel-validated", fileSize, 2*time.Hour)
	rel.Content = expected(rel.ID, 0, fileSize)

	var nativeProbes atomic.Int64
	h := newHarness(t, []*fakeRelease{rel}, []string{rel.ID}, withNativeProbe(func(_ context.Context, _ core.MediaSource) (*core.MediaInfo, error) {
		nativeProbes.Add(1)
		return &core.MediaInfo{
			Container:   "mkv",
			Duration:    2 * time.Hour,
			Size:        fileSize,
			FileSize:    fileSize,
			BitrateKbps: 12000,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
				{Index: 1, Type: "audio", Codec: "aac", Channels: 2, Language: "eng"},
			},
		}, nil
	}, nil))

	lib, st, blobs := newTestAIOLib(t)

	headRef, err := lib.ProbeBlobs.Put(ctx, rel.ID+"/head", bytes.NewReader(rel.Content[:headLen]), headLen)
	if err != nil {
		t.Fatalf("Put head: %v", err)
	}
	tailRef, err := lib.ProbeBlobs.Put(ctx, rel.ID+"/tail", bytes.NewReader(rel.Content[tailOffset:]), tailLen)
	if err != nil {
		t.Fatalf("Put tail: %v", err)
	}

	// Determine the exact profile name the harness selects for defaultCaps.
	alice := core.User{ID: 1, Username: "alice"}
	caps := defaultCaps("client-1")
	profName := h.m.selectProfile(caps, &alice, movieKey).Name

	cachedProbe := aiolib.CachedProbe{
		FactsVersion: core.ProbeFactsVersion,
		Info: core.MediaInfo{
			Container:   "mkv",
			Duration:    2 * time.Hour,
			Size:        fileSize,
			FileSize:    fileSize,
			BitrateKbps: 18500,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, FrameRate: 23.976},
				{Index: 1, Type: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true},
				{Index: 2, Type: "audio", Codec: "eac3", Channels: 6, Language: "jpn"},
				{Index: 3, Type: "subtitle", Codec: "srt", Language: "eng", Default: true},
			},
		},
		SeekIndex: []core.KeyframePoint{
			{Time: 0, Offset: 1024},
			{Time: 10 * time.Second, Offset: 32768},
		},
		FileName:   rel.Name,
		FileSize:   fileSize,
		HeadLength: headLen,
		TailOffset: tailOffset,
		TailLength: tailLen,
	}
	probeBytes, err := json.Marshal(cachedProbe)
	if err != nil {
		t.Fatalf("marshal CachedProbe: %v", err)
	}

	saved, err := st.UpsertValidatedRelease(ctx, aiolib.ValidatedRelease{
		CatalogKey:     int64(movieKey),
		ReleaseID:      rel.ID,
		ReleaseTitle:   "Movie.2024.2160p.REMUX",
		Indexer:        "nzbgeek",
		QualityProfile: profName,
		SizeBytes:      fileSize,
		NZBBlobKey:     "blob:nzb-validated",
		Status:         aiolib.ReleaseReady,
		ProbeJSON:      string(probeBytes),
		HeadBlobKey:    headRef.String(),
		TailBlobKey:    tailRef.String(),
	})
	if err != nil {
		t.Fatalf("UpsertValidatedRelease: %v", err)
	}

	h.m.SetValidatedProbes(lib)
	h.m.SetHeadTailCache(lib)

	// 1. ValidatedProbeInfo returns exact cached probe facts without touching
	// resolver or engine.
	title, err := h.catalog.Get(ctx, movieKey)
	if err != nil {
		t.Fatalf("catalog.Get: %v", err)
	}
	vinfo, vrelID, ok := h.m.ValidatedProbeInfo(ctx, &alice, title, caps)
	if !ok || vrelID != rel.ID {
		t.Fatalf("ValidatedProbeInfo = (ok=%v rel=%q), want true/%q", ok, vrelID, rel.ID)
	}
	if vinfo.Estimated || vinfo.BitrateKbps != 18500 || len(vinfo.Streams) != 4 || vinfo.Video().Codec != "hevc" {
		t.Fatalf("unexpected ValidatedProbeInfo: %+v", vinfo)
	}

	// 2. Prepare reuses cached probe_json and SeekIndex -> ZERO NativeProbe and
	// ZERO Transcoder.Probe calls.
	ps := h.prepare(&alice, movieKey, "client-1")
	if got := nativeProbes.Load(); got != 0 {
		t.Fatalf("Prepare invoked NativeProbe %d times, want 0 (cached probe_json)", got)
	}
	h.tr.mu.Lock()
	trProbes := h.tr.probes
	h.tr.mu.Unlock()
	if trProbes != 0 {
		t.Fatalf("Prepare invoked Transcoder.Probe %d times, want 0 (cached probe_json)", trProbes)
	}
	if ps.Info.Estimated || ps.Info.BitrateKbps != 18500 || len(ps.Info.Streams) != 4 || ps.Info.Video().Codec != "hevc" {
		t.Fatalf("Prepare session info = %+v, want cached HEVC 4-stream probe", ps.Info)
	}
	if len(ps.Info.Keyframes) != 2 {
		t.Fatalf("Prepare keyframes = %d, want 2 from cached SeekIndex", len(ps.Info.Keyframes))
	}

	// 3. Initial head and tail reads via ServeRange hit local blobcache with
	// ZERO reads against the underlying fakeSource.
	h.engine.mu.Lock()
	openedSrc := h.engine.sources[0]
	h.engine.mu.Unlock()
	openedSrc.reads.Store(0)

	serveByteRange := func(sessID, rangeHeader string) []byte {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/media", nil)
		req.Header.Set("Range", rangeHeader)
		rec := httptest.NewRecorder()
		h.m.ServeRange(rec, req, sessID)
		if rec.Code != http.StatusPartialContent && rec.Code != http.StatusOK {
			t.Fatalf("ServeRange(%s) status = %d", rangeHeader, rec.Code)
		}
		return rec.Body.Bytes()
	}

	headGot := serveByteRange(ps.ID, "bytes=0-4095")
	if !bytes.Equal(headGot, rel.Content[:4096]) {
		t.Fatalf("head ServeRange bytes mismatch")
	}
	tailGot := serveByteRange(ps.ID, "bytes=126976-131071")
	if !bytes.Equal(tailGot, rel.Content[fileSize-4096:]) {
		t.Fatalf("tail ServeRange bytes mismatch")
	}
	if got := openedSrc.reads.Load(); got != 0 {
		t.Fatalf("head+tail cache hit issued %d backing source reads, want 0", got)
	}

	// Reading an uncached middle range falls through to the backing source.
	midGot := serveByteRange(ps.ID, "bytes=65536-69631")
	if !bytes.Equal(midGot, rel.Content[65536:69632]) {
		t.Fatalf("middle ServeRange bytes mismatch")
	}
	if got := openedSrc.reads.Load(); got == 0 {
		t.Fatalf("middle read expected backing source read, got 0")
	}

	h.m.Stop(ps.ID)

	// 4. Evict head/tail blobs from /cache and open a new session: reads
	// transparently fall back to the backing source with byte-exact output.
	if _, err := blobs.ClearFiles(); err != nil {
		t.Fatalf("ClearFiles: %v", err)
	}
	ps2 := h.prepare(&alice, movieKey, "client-2")
	h.engine.mu.Lock()
	openedSrc2 := h.engine.sources[len(h.engine.sources)-1]
	h.engine.mu.Unlock()
	openedSrc2.reads.Store(0)

	headEvicted := serveByteRange(ps2.ID, "bytes=0-4095")
	if !bytes.Equal(headEvicted, rel.Content[:4096]) {
		t.Fatalf("evicted head ServeRange bytes mismatch")
	}
	tailEvicted := serveByteRange(ps2.ID, "bytes=126976-131071")
	if !bytes.Equal(tailEvicted, rel.Content[fileSize-4096:]) {
		t.Fatalf("evicted tail ServeRange bytes mismatch")
	}
	if got := openedSrc2.reads.Load(); got == 0 {
		t.Fatalf("evicted head+tail reads expected backing source fallback, got 0")
	}
	h.m.Stop(ps2.ID)

	// 5. Decayed release stops serving validated probe_json and falls back to
	// NativeProbe on a fresh viewer without a resume row.
	if err := st.SetReleaseStatus(ctx, saved.ID, aiolib.ReleaseDecayed); err != nil {
		t.Fatalf("SetReleaseStatus: %v", err)
	}
	if _, _, ok := h.m.ValidatedProbeInfo(ctx, &alice, title, caps); ok {
		t.Fatalf("decayed release still returned by ValidatedProbeInfo")
	}
	bob := core.User{ID: 99, Username: "bob"}
	_ = h.prepare(&bob, movieKey, "client-3")
	if got := nativeProbes.Load(); got == 0 {
		t.Fatalf("decayed release expected NativeProbe fallback, got 0")
	}
}
