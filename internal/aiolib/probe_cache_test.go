package aiolib

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/archive"
	at "github.com/braedonsaunders/ether/internal/archive/archivetest"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/stream"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// Compile-time checks that Ether's real stream engine satisfies MediaOpener.
var (
	_ MediaOpener = (core.Engine)(nil)
	_ MediaOpener = (*stream.Engine)(nil)
)

func loadNativeProbeFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "transcode", "testdata", "nativeprobe", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func newTestBlobCache(t *testing.T, opts blobcache.Options) *blobcache.Cache {
	t.Helper()
	if opts.SweepPeriod == 0 {
		opts.SweepPeriod = -1
	}
	c, err := blobcache.Open(t.TempDir(), opts)
	if err != nil {
		t.Fatalf("blobcache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func newTestStreamEngine(t *testing.T, fetcher core.ArticleFetcher) *stream.Engine {
	t.Helper()
	e := stream.New(fetcher, nil, stream.Options{
		ReadAheadMin: 1,
		ReadAheadMax: 1,
		Retries:      0,
	}, nil)
	t.Cleanup(func() { _ = e.Close() })
	return e
}

func readAllBlob(t *testing.T, pc *ProbeCacher, key string) []byte {
	t.Helper()
	src, err := pc.OpenBlob(key)
	if err != nil {
		t.Fatalf("OpenBlob(%q): %v", key, err)
	}
	defer func() { _ = src.Close() }()
	b, err := io.ReadAll(src)
	if err != nil {
		t.Fatalf("read blob %q: %v", key, err)
	}
	return b
}

// memMediaSource is a minimal in-memory core.MediaSource with read tracking.
type memMediaSource struct {
	name      string
	releaseID string
	data      []byte
	reads     [][2]int64
	prefetchN atomic.Int64
	failAt    int64
	failErr   error
}

func (m *memMediaSource) Size() int64       { return int64(len(m.data)) }
func (m *memMediaSource) Name() string      { return m.name }
func (m *memMediaSource) ReleaseID() string { return m.releaseID }
func (m *memMediaSource) Close() error      { return nil }

func (m *memMediaSource) ReadAt(p []byte, off int64) (int, error) {
	return m.readAt(context.Background(), p, off)
}

func (m *memMediaSource) ReadAtPrefetchContext(ctx context.Context, p []byte, off int64) (int, error) {
	m.prefetchN.Add(1)
	return m.readAt(ctx, p, off)
}

func (m *memMediaSource) readAt(ctx context.Context, p []byte, off int64) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if m.failErr != nil && off >= m.failAt {
		return 0, m.failErr
	}
	m.reads = append(m.reads, [2]int64{off, int64(len(p))})
	if off >= int64(len(m.data)) {
		return 0, io.EOF
	}
	n := copy(p, m.data[off:])
	if off+int64(n) >= int64(len(m.data)) && n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

type funcOpener func(ctx context.Context, releaseID string, nzbData []byte) (core.MediaSource, error)

func (f funcOpener) Open(ctx context.Context, releaseID string, nzbData []byte) (core.MediaSource, error) {
	return f(ctx, releaseID, nzbData)
}

func TestProbeCacheValidMKVEndToEnd(t *testing.T) {
	mkvData := loadNativeProbeFixture(t, "h264_aac_srt_chapters.mkv")

	srv := nntptest.Start(t, nntptest.Options{})
	post, err := srv.Post(map[string][]byte{"Movie.2026.1080p.mkv": mkvData}, 1024, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}

	fetcher := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
	validator, err := NewValidator(fetcher, ValidatorOptions{})
	if err != nil {
		t.Fatal(err)
	}
	engine := newTestStreamEngine(t, fetcher)
	bc := newTestBlobCache(t, blobcache.Options{})
	pc, err := NewProbeCacher(engine, bc, ProbeCacheOptions{
		HeadBytes: 4096,
		TailBytes: 4096,
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Validate STAT/PAR2, then probe & cache.
	verdict, res, err := pc.ValidateAndCache(context.Background(), validator, "rel-mkv-1", post.NZB)
	if err != nil {
		t.Fatalf("ValidateAndCache: %v", err)
	}
	if verdict.Status != StatusComplete || !verdict.Playable() {
		t.Fatalf("expected Complete verdict, got %+v", verdict)
	}
	if res.HeadBlobKey == "" || res.TailBlobKey == "" || res.ProbeJSON == "" {
		t.Fatalf("expected populated probe/blob keys, got %+v", res)
	}
	// Fixture is 7543 bytes, HeadBytes=4096, TailBytes=4096 -> disjoint head [0,4096) and tail [4096,7543).
	if res.HeadBlobKey == res.TailBlobKey {
		t.Fatalf("expected distinct head/tail blobs for file larger than HeadBytes")
	}
	if res.HeadBytes != 4096 || res.TailBytes != int64(len(mkvData))-4096 {
		t.Fatalf("unexpected head/tail sizes: head=%d tail=%d total=%d", res.HeadBytes, res.TailBytes, len(mkvData))
	}

	gotHead := readAllBlob(t, pc, res.HeadBlobKey)
	gotTail := readAllBlob(t, pc, res.TailBlobKey)
	if !bytes.Equal(gotHead, mkvData[:4096]) {
		t.Fatal("cached head bytes mismatch")
	}
	if !bytes.Equal(gotTail, mkvData[4096:]) {
		t.Fatal("cached tail bytes mismatch")
	}

	// 2. Decode persisted JSON and check tracks, codecs, duration, bitrate, chapters.
	decoded, err := DecodeProbeJSON(res.ProbeJSON)
	if err != nil {
		t.Fatalf("DecodeProbeJSON: %v", err)
	}
	if decoded.FactsVersion != core.ProbeFactsVersion {
		t.Fatalf("FactsVersion = %d, want %d", decoded.FactsVersion, core.ProbeFactsVersion)
	}
	if decoded.Info.Container != "mkv" || decoded.Info.Duration <= 0 || decoded.Info.BitrateKbps <= 0 {
		t.Fatalf("unexpected MKV info: %+v", decoded.Info)
	}
	var hasVideo, hasAudio, hasSub bool
	for _, st := range decoded.Info.Streams {
		switch st.Type {
		case "video":
			hasVideo = st.Codec == "h264"
		case "audio":
			hasAudio = st.Codec == "aac"
		case "subtitle":
			hasSub = st.Codec != ""
		}
	}
	if !hasVideo || !hasAudio || !hasSub {
		t.Fatalf("expected h264 video + aac audio + subtitle streams, got %+v", decoded.Info.Streams)
	}
	if len(decoded.Info.Chapters) == 0 {
		t.Fatalf("expected chapters probed from MKV, got none")
	}
	if len(decoded.SeekIndex) == 0 || len(decoded.Info.Keyframes) != len(decoded.SeekIndex) {
		t.Fatalf("expected MKV Cues seek index, got seekIndex=%d keyframes=%d", len(decoded.SeekIndex), len(decoded.Info.Keyframes))
	}

	// 3. Persist onto validated_releases and read back via Store.ReadyRelease.
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st, err := NewStore(db, nil)
	if err != nil {
		t.Fatal(err)
	}

	saved, _, err := pc.CacheAndPersist(context.Background(), st, ValidatedRelease{
		CatalogKey:     42,
		ReleaseID:      "rel-mkv-1",
		ReleaseTitle:   "Movie.2026.1080p.mkv",
		Indexer:        "nzbgeek",
		QualityProfile: "1080p",
		NZBBlobKey:     "blob:nzb-1",
		NextCheckAt:    time.Now().Add(24 * time.Hour).Unix(),
	}, post.NZB)
	if err != nil {
		t.Fatalf("CacheAndPersist: %v", err)
	}
	ready, err := st.ReadyRelease(context.Background(), 42, 0, 0, "1080p")
	if err != nil {
		t.Fatalf("ReadyRelease: %v", err)
	}
	if ready.ID != saved.ID || ready.ProbeJSON == "" || ready.HeadBlobKey != res.HeadBlobKey || ready.TailBlobKey != res.TailBlobKey {
		t.Fatalf("persisted row mismatch: %+v", ready)
	}
	if ready.SizeBytes != int64(len(mkvData)) {
		t.Fatalf("SizeBytes = %d, want %d", ready.SizeBytes, len(mkvData))
	}
}

func TestProbeCacheValidMP4FaststartAndMoovAtTail(t *testing.T) {
	cases := []struct {
		name      string
		fixture   string
		headBytes int64
		tailBytes int64
		wantCodec string
		wantOpt   bool
	}{
		{
			name:      "faststart_mp4",
			fixture:   "h264_aac_movtext_faststart.mp4",
			headBytes: 16384,
			tailBytes: 8192,
			wantCodec: "h264",
			wantOpt:   true,
		},
		{
			name:      "moov_at_tail_mp4",
			fixture:   "hevc_hdr10_eac3_ac3_moovtail.mp4",
			headBytes: 4096,
			tailBytes: 24576,
			wantCodec: "hevc",
			wantOpt:   false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mp4Data := loadNativeProbeFixture(t, tc.fixture)

			srv := nntptest.Start(t, nntptest.Options{})
			post, err := srv.Post(map[string][]byte{"video.mp4": mp4Data}, 2048, nntptest.PostOptions{})
			if err != nil {
				t.Fatal(err)
			}

			fetcher := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
			engine := newTestStreamEngine(t, fetcher)
			bc := newTestBlobCache(t, blobcache.Options{})
			pc, err := NewProbeCacher(engine, bc, ProbeCacheOptions{
				HeadBytes: tc.headBytes,
				TailBytes: tc.tailBytes,
			})
			if err != nil {
				t.Fatal(err)
			}

			res, err := pc.ProbeAndCache(context.Background(), "rel-"+tc.name, post.NZB)
			if err != nil {
				t.Fatalf("ProbeAndCache: %v", err)
			}
			if res.HeadBlobKey == "" || res.TailBlobKey == "" {
				t.Fatalf("missing blob keys: %+v", res)
			}
			decoded, err := DecodeProbeJSON(res.ProbeJSON)
			if err != nil {
				t.Fatalf("DecodeProbeJSON: %v", err)
			}
			if decoded.Info.Container != "mp4" {
				t.Fatalf("Container = %q, want mp4", decoded.Info.Container)
			}
			if v := decoded.Info.Video(); v == nil || v.Codec != tc.wantCodec {
				t.Fatalf("video stream = %+v, want codec %q", v, tc.wantCodec)
			}
			if decoded.Info.OptimizedForStreaming == nil || *decoded.Info.OptimizedForStreaming != tc.wantOpt {
				t.Fatalf("OptimizedForStreaming = %v, want %v", decoded.Info.OptimizedForStreaming, tc.wantOpt)
			}
			if len(decoded.SeekIndex) == 0 {
				t.Fatalf("expected MP4 sync-sample seek index points, got none")
			}

			// Verify cached head and tail bytes are exact slices of the file.
			gotHead := readAllBlob(t, pc, res.HeadBlobKey)
			gotTail := readAllBlob(t, pc, res.TailBlobKey)
			if !bytes.Equal(gotHead, mp4Data[:decoded.HeadLength]) {
				t.Fatal("cached head bytes mismatch")
			}
			if !bytes.Equal(gotTail, mp4Data[decoded.TailOffset:decoded.TailOffset+decoded.TailLength]) {
				t.Fatal("cached tail bytes mismatch")
			}
		})
	}
}

func TestProbeCacheSmallFileReusesHeadBlobWithoutExtraRead(t *testing.T) {
	mkvData := loadNativeProbeFixture(t, "h264base_heaac.mkv")
	src := &memMediaSource{name: "small.mkv", releaseID: "small-1", data: mkvData}
	bc := newTestBlobCache(t, blobcache.Options{})
	pc, err := NewProbeCacher(funcOpener(func(context.Context, string, []byte) (core.MediaSource, error) {
		return src, nil
	}), bc, ProbeCacheOptions{
		HeadBytes: DefaultHeadBytes, // 2 MiB >> 8 KiB fixture
		TailBytes: DefaultTailBytes,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := pc.ProbeSourceAndCache(context.Background(), "small-1", src)
	if err != nil {
		t.Fatalf("ProbeSourceAndCache: %v", err)
	}
	if len(src.reads) != 1 {
		t.Fatalf("expected exactly 1 read for small file, got %d: %v", len(src.reads), src.reads)
	}
	if src.prefetchN.Load() != 1 {
		t.Fatalf("expected ReadAtPrefetchContext to be used, count=%d", src.prefetchN.Load())
	}
	if res.HeadBlobKey == "" || res.TailBlobKey != res.HeadBlobKey {
		t.Fatalf("expected small file to deduplicate tail ref to head ref, head=%q tail=%q", res.HeadBlobKey, res.TailBlobKey)
	}
	if res.Probe.TailOffset != 0 || res.Probe.TailLength != int64(len(mkvData)) {
		t.Fatalf("unexpected tail coordinates for small file: offset=%d len=%d", res.Probe.TailOffset, res.Probe.TailLength)
	}
}

func TestProbeCacheMoovAtTailSkipsMiddleReads(t *testing.T) {
	// Insert a 300 KiB "free" box right before the tail "moov" box of the real
	// moov-at-tail MP4 fixture. Because mdat stays at its original offset, all
	// stco chunk offsets in moov remain valid while creating a real uncached
	// middle gap larger than transcode's 256 KiB initial header read.
	raw := loadNativeProbeFixture(t, "hevc_hdr10_eac3_ac3_moovtail.mp4")
	moovAt := bytes.Index(raw, []byte("moov"))
	if moovAt < 4 {
		t.Fatal("moov box not found in fixture")
	}
	moovStart := moovAt - 4
	freeBox := mp4TestBox("free", make([]byte, 300<<10))
	padded := make([]byte, 0, len(raw)+len(freeBox))
	padded = append(padded, raw[:moovStart]...)
	padded = append(padded, freeBox...)
	padded = append(padded, raw[moovStart:]...)

	src := &memMediaSource{name: "tail.mp4", releaseID: "tail-1", data: padded}
	bc := newTestBlobCache(t, blobcache.Options{})
	pc, err := NewProbeCacher(funcOpener(func(context.Context, string, []byte) (core.MediaSource, error) {
		return src, nil
	}), bc, ProbeCacheOptions{
		HeadBytes: 256 << 10,
		TailBytes: 32 << 10,
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := pc.ProbeSourceAndCache(context.Background(), "tail-1", src)
	if err != nil {
		t.Fatalf("ProbeSourceAndCache: %v", err)
	}
	if len(src.reads) != 2 {
		t.Fatalf("expected exactly 2 reads (head + tail), got %d: %v", len(src.reads), src.reads)
	}
	if res.HeadBlobKey == res.TailBlobKey {
		t.Fatalf("expected distinct head/tail blobs for large file")
	}
	if len(res.Probe.SeekIndex) == 0 {
		t.Fatalf("expected MP4 seek index extracted from tail moov")
	}
	if v := res.Probe.Info.Video(); v == nil || v.Codec != "hevc" {
		t.Fatalf("expected hevc video from tail moov, got %+v", v)
	}
}

func TestProbeCacheValidMKVInsideStoredRAR(t *testing.T) {
	mkvData := loadNativeProbeFixture(t, "h264_aac_srt_chapters.mkv")
	vols, err := at.BuildRAR([]at.RARFile{{Name: "Movie.2026.mkv", Data: mkvData}}, at.RAROptions{Version: 5})
	if err != nil {
		t.Fatal(err)
	}
	rarBytes := vols[0]

	srv := nntptest.Start(t, nntptest.Options{})
	post, err := srv.Post(map[string][]byte{"Movie.2026.rar": rarBytes}, 1024, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}

	fetcher := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
	engine := newTestStreamEngine(t, fetcher)
	bc := newTestBlobCache(t, blobcache.Options{})
	pc, err := NewProbeCacher(engine, bc, ProbeCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}

	res, err := pc.ProbeAndCache(context.Background(), "rar-stored-1", post.NZB)
	if err != nil {
		t.Fatalf("ProbeAndCache on stored RAR: %v", err)
	}
	if res.Probe.Info.Container != "mkv" || res.Probe.Info.Video() == nil {
		t.Fatalf("expected probed MKV inside stored RAR, got %+v", res.Probe.Info)
	}
}

func TestProbeCacheRejectsEncryptedArchivesEvenWhenSTATPasses(t *testing.T) {
	rar4Vols, err := at.BuildRAR(nil, at.RAROptions{Version: 4, HeaderEncrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	encRAR4 := rar4Vols[0]
	rar5Vols, err := at.BuildRAR(nil, at.RAROptions{Version: 5, HeaderEncrypted: true})
	if err != nil {
		t.Fatal(err)
	}
	encRAR5 := rar5Vols[0]
	enc7z, err := os.ReadFile(filepath.Join("..", "archive", "testdata", "7z-crypto", "content.7z"))
	if err != nil {
		t.Fatalf("read 7z-crypto fixture: %v", err)
	}

	cases := []struct {
		name     string
		fileName string
		payload  []byte
	}{
		{name: "encrypted_rar4", fileName: "Movie.2026.rar", payload: encRAR4},
		{name: "encrypted_rar5", fileName: "Movie.2026.rar", payload: encRAR5},
		{name: "encrypted_7z", fileName: "Movie.2026.7z", payload: enc7z},
		{name: "encrypted_rar5_disguised_as_mkv", fileName: "Movie.2026.mkv", payload: encRAR5},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := nntptest.Start(t, nntptest.Options{})
			post, err := srv.Post(map[string][]byte{tc.fileName: tc.payload}, 512, nntptest.PostOptions{})
			if err != nil {
				t.Fatal(err)
			}

			fetcher := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
			validator, err := NewValidator(fetcher, ValidatorOptions{})
			if err != nil {
				t.Fatal(err)
			}
			engine := newTestStreamEngine(t, fetcher)
			bc := newTestBlobCache(t, blobcache.Options{})
			pc, err := NewProbeCacher(engine, bc, ProbeCacheOptions{})
			if err != nil {
				t.Fatal(err)
			}

			// STAT passes (100% articles present), then probe rejects as encrypted.
			verdict, _, err := pc.ValidateAndCache(context.Background(), validator, "enc-"+tc.name, post.NZB)
			if verdict.Status != StatusComplete {
				t.Fatalf("expected STAT Complete before probe rejection, got %+v", verdict)
			}
			rej, ok := AsRejection(err)
			if !ok {
				t.Fatalf("expected RejectionError, got %v", err)
			}
			if rej.Reason != RejectEncrypted {
				t.Fatalf("Reason = %q, want %q (err=%v)", rej.Reason, RejectEncrypted, err)
			}
			if !errors.Is(err, core.ErrReleaseRejected) || !errors.Is(err, archive.ErrEncrypted) {
				t.Fatalf("expected ErrReleaseRejected & archive.ErrEncrypted unwrap, got %v", err)
			}
			if used, blobs := pc.Namespace().Stats(); used != 0 || blobs != 0 {
				t.Fatalf("rejected payload must not be cached, got used=%d blobs=%d", used, blobs)
			}
		})
	}
}

func TestProbeCacheRejectsEncryptedContainerTracks(t *testing.T) {
	t.Run("encrypted_mkv_track", func(t *testing.T) {
		mkv := buildEncryptedMKV()
		src := &memMediaSource{name: "drm.mkv", releaseID: "drm-mkv", data: mkv}
		bc := newTestBlobCache(t, blobcache.Options{})
		pc, err := NewProbeCacher(funcOpener(func(context.Context, string, []byte) (core.MediaSource, error) {
			return src, nil
		}), bc, ProbeCacheOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = pc.ProbeSourceAndCache(context.Background(), "drm-mkv", src)
		rej, ok := AsRejection(err)
		if !ok || rej.Reason != RejectEncrypted {
			t.Fatalf("expected RejectEncrypted for DRM MKV, got %v", err)
		}
	})

	t.Run("encrypted_mp4_track", func(t *testing.T) {
		mp4 := buildEncryptedMP4()
		src := &memMediaSource{name: "drm.mp4", releaseID: "drm-mp4", data: mp4}
		bc := newTestBlobCache(t, blobcache.Options{})
		pc, err := NewProbeCacher(funcOpener(func(context.Context, string, []byte) (core.MediaSource, error) {
			return src, nil
		}), bc, ProbeCacheOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = pc.ProbeSourceAndCache(context.Background(), "drm-mp4", src)
		rej, ok := AsRejection(err)
		if !ok || rej.Reason != RejectEncrypted {
			t.Fatalf("expected RejectEncrypted for DRM MP4, got %v", err)
		}
	})
}

func TestProbeCacheRejectsCorruptContainers(t *testing.T) {
	validMKV := loadNativeProbeFixture(t, "h264_aac_srt_chapters.mkv")
	validMP4 := loadNativeProbeFixture(t, "h264_aac_movtext_faststart.mp4")

	// Truncated MP4 with ftyp + mdat and no moov box.
	ftyp := mp4TestBox("ftyp", []byte("isom\x00\x00\x02\x00isom"))
	mdatOnly := append(ftyp, mp4TestBox("mdat", make([]byte, 512))...)

	cases := []struct {
		name     string
		fileName string
		payload  []byte
	}{
		{name: "random_garbage_mkv", fileName: "Movie.2026.mkv", payload: makePayload(4096, 99)},
		{name: "truncated_mkv_ebml", fileName: "Movie.2026.mkv", payload: validMKV[:32]},
		{name: "truncated_mp4", fileName: "Movie.2026.mp4", payload: validMP4[:48]},
		{name: "mp4_missing_moov", fileName: "Movie.2026.mp4", payload: mdatOnly},
	}

	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st, err := NewStore(db, nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := nntptest.Start(t, nntptest.Options{})
			post, err := srv.Post(map[string][]byte{tc.fileName: tc.payload}, 512, nntptest.PostOptions{})
			if err != nil {
				t.Fatal(err)
			}
			fetcher := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
			validator, err := NewValidator(fetcher, ValidatorOptions{})
			if err != nil {
				t.Fatal(err)
			}
			engine := newTestStreamEngine(t, fetcher)
			bc := newTestBlobCache(t, blobcache.Options{})
			pc, err := NewProbeCacher(engine, bc, ProbeCacheOptions{})
			if err != nil {
				t.Fatal(err)
			}

			verdict, _, err := pc.ValidateAndCache(context.Background(), validator, "corrupt-"+tc.name, post.NZB)
			if verdict.Status != StatusComplete {
				t.Fatalf("expected STAT Complete before corrupt rejection, got %+v", verdict)
			}
			rej, ok := AsRejection(err)
			if !ok || rej.Reason != RejectCorrupt {
				t.Fatalf("expected RejectCorrupt, got %v", err)
			}
			if !errors.Is(err, core.ErrReleaseRejected) {
				t.Fatalf("expected core.ErrReleaseRejected unwrap, got %v", err)
			}
			if used, blobs := pc.Namespace().Stats(); used != 0 || blobs != 0 {
				t.Fatalf("corrupt payload must not be cached, got used=%d blobs=%d", used, blobs)
			}

			// CacheAndPersist must not mark the release ready.
			_, _, perr := pc.CacheAndPersist(context.Background(), st, ValidatedRelease{
				CatalogKey:     99,
				ReleaseID:      "corrupt-" + tc.name,
				ReleaseTitle:   tc.fileName,
				Indexer:        "nzbgeek",
				QualityProfile: "1080p",
				NZBBlobKey:     "blob:nzb-bad",
			}, post.NZB)
			if !IsProbeRejection(perr) {
				t.Fatalf("expected rejection from CacheAndPersist, got %v", perr)
			}
			if _, gerr := st.ReadyRelease(context.Background(), 99, 0, 0, "1080p"); !errors.Is(gerr, ErrNotFound) {
				t.Fatalf("corrupt release must not be marked ready, ReadyRelease err=%v", gerr)
			}
		})
	}
}

func TestProbeCacheRejectsNonVideoPayloads(t *testing.T) {
	flac := append([]byte("fLaC"), makePayload(2048, 5)...)
	pdf := append([]byte("%PDF-1.7\n"), bytes.Repeat([]byte("hello world\n"), 200)...)
	png := append([]byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}, makePayload(1024, 9)...)
	audioOnlyMKV := buildAudioOnlyMKV()
	audioOnlyMP4 := mp4TestBox("ftyp", []byte("M4A \x00\x00\x00\x00M4A "))

	cases := []struct {
		name     string
		fileName string
		payload  []byte
	}{
		{name: "loose_flac_nzb", fileName: "01 - Track.flac", payload: flac},
		{name: "flac_renamed_to_mkv", fileName: "Movie.2026.mkv", payload: flac},
		{name: "pdf_renamed_to_mp4", fileName: "Movie.2026.mp4", payload: pdf},
		{name: "png_renamed_to_mkv", fileName: "Movie.2026.mkv", payload: png},
		{name: "audio_only_mkv", fileName: "AudioOnly.mkv", payload: audioOnlyMKV},
		{name: "m4a_renamed_to_mp4", fileName: "AudioOnly.mp4", payload: audioOnlyMP4},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := nntptest.Start(t, nntptest.Options{})
			post, err := srv.Post(map[string][]byte{tc.fileName: tc.payload}, 512, nntptest.PostOptions{})
			if err != nil {
				t.Fatal(err)
			}
			fetcher := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
			validator, err := NewValidator(fetcher, ValidatorOptions{})
			if err != nil {
				t.Fatal(err)
			}
			engine := newTestStreamEngine(t, fetcher)
			bc := newTestBlobCache(t, blobcache.Options{})
			pc, err := NewProbeCacher(engine, bc, ProbeCacheOptions{})
			if err != nil {
				t.Fatal(err)
			}

			verdict, _, err := pc.ValidateAndCache(context.Background(), validator, "nonvid-"+tc.name, post.NZB)
			if verdict.Status != StatusComplete {
				t.Fatalf("expected STAT Complete before non-video rejection, got %+v", verdict)
			}
			rej, ok := AsRejection(err)
			if !ok || rej.Reason != RejectNonVideo {
				t.Fatalf("expected RejectNonVideo, got %v", err)
			}
			if used, blobs := pc.Namespace().Stats(); used != 0 || blobs != 0 {
				t.Fatalf("non-video payload must not be cached, got used=%d blobs=%d", used, blobs)
			}
		})
	}
}

func TestProbeCacheLRUEvictionAndQuotaBound(t *testing.T) {
	f1 := loadNativeProbeFixture(t, "h264_aac_srt_chapters.mkv")      // 7543 B
	f2 := loadNativeProbeFixture(t, "h264base_heaac.mkv")             // 8163 B
	f3 := loadNativeProbeFixture(t, "h264_aac_movtext_faststart.mp4") // 30665 B

	now := time.Unix(1_700_000_000, 0)
	clock := func() time.Time {
		now = now.Add(time.Minute)
		return now
	}

	// Cap namespace to 42 KiB: f1 (~7.5 KiB) + f2 (~8.2 KiB) fit together (~15.7 KiB),
	// adding f3 (~30.7 KiB) forces LRU eviction of the least-recently-opened blob.
	const maxBytes int64 = 42 << 10
	bc := newTestBlobCache(t, blobcache.Options{Now: clock})
	pc, err := NewProbeCacher(funcOpener(func(context.Context, string, []byte) (core.MediaSource, error) {
		return nil, errors.New("unused")
	}), bc, ProbeCacheOptions{
		Quota:     blobcache.Quota{MaxBytes: maxBytes},
		HeadBytes: DefaultHeadBytes,
		TailBytes: DefaultTailBytes,
		Now:       clock,
	})
	if err != nil {
		t.Fatal(err)
	}

	r1, err := pc.ProbeSourceAndCache(context.Background(), "rel-1", &memMediaSource{name: "1.mkv", releaseID: "rel-1", data: f1})
	if err != nil {
		t.Fatalf("cache rel-1: %v", err)
	}
	r2, err := pc.ProbeSourceAndCache(context.Background(), "rel-2", &memMediaSource{name: "2.mkv", releaseID: "rel-2", data: f2})
	if err != nil {
		t.Fatalf("cache rel-2: %v", err)
	}

	// Touch r1 via OpenBlob so r2 becomes the least-recently-used entry.
	s1, err := pc.OpenBlob(r1.HeadBlobKey)
	if err != nil {
		t.Fatalf("OpenBlob(r1): %v", err)
	}
	_ = s1.Close()

	r3, err := pc.ProbeSourceAndCache(context.Background(), "rel-3", &memMediaSource{name: "3.mp4", releaseID: "rel-3", data: f3})
	if err != nil {
		t.Fatalf("cache rel-3: %v", err)
	}

	used, _ := pc.Namespace().Stats()
	if used > maxBytes {
		t.Fatalf("cache exceeded quota: used=%d max=%d", used, maxBytes)
	}

	// r2 was least recently used -> must be evicted; r1 (touched) and r3 (newest) must survive.
	if _, err := pc.OpenBlob(r2.HeadBlobKey); !errors.Is(err, blobcache.ErrNotFound) {
		t.Fatalf("expected LRU eviction of r2, got err=%v", err)
	}
	if !bytes.Equal(readAllBlob(t, pc, r1.HeadBlobKey), f1) {
		t.Fatal("touched r1 blob corrupted or missing")
	}
	if !bytes.Equal(readAllBlob(t, pc, r3.HeadBlobKey), f3) {
		t.Fatal("newest r3 blob corrupted or missing")
	}
}

func TestProbeCacheTransientErrorAndContextCancellationNotRejected(t *testing.T) {
	bc := newTestBlobCache(t, blobcache.Options{})
	transientErr := errors.New("nntp connection reset")

	pc, err := NewProbeCacher(funcOpener(func(context.Context, string, []byte) (core.MediaSource, error) {
		return nil, transientErr
	}), bc, ProbeCacheOptions{})
	if err != nil {
		t.Fatal(err)
	}

	_, err = pc.ProbeAndCache(context.Background(), "rel-transient", []byte("<nzb/>"))
	if !errors.Is(err, transientErr) {
		t.Fatalf("expected transient error, got %v", err)
	}
	if IsProbeRejection(err) || errors.Is(err, core.ErrReleaseRejected) {
		t.Fatalf("transient error must not be classified as rejection: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = pc.ProbeAndCache(ctx, "rel-cancelled", []byte("<nzb/>"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if IsProbeRejection(err) {
		t.Fatalf("context cancellation must not be classified as rejection: %v", err)
	}
}

func TestProbeCacheFallbackProberAndUpdateReleaseProbe(t *testing.T) {
	// Synthesize an MPEG-TS stream (nativeprobe defers MPEG-TS with ErrProbeIncomplete).
	ts := make([]byte, 4*188)
	for i := 0; i < 4; i++ {
		ts[i*188] = 0x47
	}
	src := &memMediaSource{name: "broadcast.ts", releaseID: "ts-1", data: ts}
	bc := newTestBlobCache(t, blobcache.Options{})

	var fallbackCalled atomic.Int64
	pc, err := NewProbeCacher(funcOpener(func(context.Context, string, []byte) (core.MediaSource, error) {
		return src, nil
	}), bc, ProbeCacheOptions{
		FallbackProber: func(_ context.Context, s core.MediaSource) (*core.MediaInfo, error) {
			fallbackCalled.Add(1)
			buf := make([]byte, 4)
			if _, err := s.ReadAt(buf, 0); err != nil {
				return nil, err
			}
			if buf[0] != 0x47 {
				return nil, errors.New("unexpected sync byte")
			}
			return &core.MediaInfo{
				Container:   "mpegts",
				Duration:    10 * time.Minute,
				Size:        s.Size(),
				BitrateKbps: 5000,
				Streams: []core.StreamInfo{
					{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
					{Index: 1, Type: "audio", Codec: "aac", Channels: 2, Language: "eng"},
					{Index: 2, Type: "subtitle", Codec: "srt", External: true, ExternalURL: "https://secret.example/sub.srt"},
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := pc.ProbeSourceAndCache(context.Background(), "ts-1", src)
	if err != nil {
		t.Fatalf("ProbeSourceAndCache with FallbackProber: %v", err)
	}
	if fallbackCalled.Load() != 1 {
		t.Fatalf("FallbackProber calls = %d, want 1", fallbackCalled.Load())
	}
	if len(src.reads) != 1 {
		t.Fatalf("fallback probe should read from head RAM, got %d source reads", len(src.reads))
	}
	// External subtitle stream with credential URL must be stripped before persistence.
	if len(res.Probe.Info.Streams) != 2 {
		t.Fatalf("expected external stream stripped, got %+v", res.Probe.Info.Streams)
	}

	// Verify Store.UpdateReleaseProbe updates an existing validated_releases row.
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st, err := NewStore(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	row, err := st.UpsertValidatedRelease(context.Background(), ValidatedRelease{
		CatalogKey:     7,
		ReleaseID:      "ts-1",
		ReleaseTitle:   "broadcast.ts",
		Indexer:        "idx",
		QualityProfile: "1080p",
		NZBBlobKey:     "blob:nzb-ts",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := st.UpdateReleaseProbe(context.Background(), row.ID, res.ProbeJSON, res.HeadBlobKey, res.TailBlobKey); err != nil {
		t.Fatalf("UpdateReleaseProbe: %v", err)
	}
	got, err := st.ReadyRelease(context.Background(), 7, 0, 0, "1080p")
	if err != nil {
		t.Fatal(err)
	}
	if got.ProbeJSON != res.ProbeJSON || got.HeadBlobKey != res.HeadBlobKey || got.TailBlobKey != res.TailBlobKey {
		t.Fatalf("UpdateReleaseProbe did not persist fields: %+v", got)
	}
	if err := st.UpdateReleaseProbe(context.Background(), 999999, "{}", "h", "t"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateReleaseProbe missing id = %v, want ErrNotFound", err)
	}
}

func TestDecodeProbeJSONRejectsStaleOrCorrupt(t *testing.T) {
	if _, err := DecodeProbeJSON(""); err == nil {
		t.Fatal("expected error on empty probe json")
	}
	if _, err := DecodeProbeJSON("{not-json"); err == nil {
		t.Fatal("expected error on corrupt json")
	}
	stale := `{"factsVersion":1,"info":{"container":"mkv","duration":1000000000,"size":100,"streams":[{"type":"video","codec":"h264"}]}}`
	if _, err := DecodeProbeJSON(stale); err == nil {
		t.Fatal("expected error on stale factsVersion")
	}
}

// ---- Synthetic container helpers for negative tests ----

func ebmlTestElem(id uint32, body ...[]byte) []byte {
	b := bytes.Join(body, nil)
	var idBytes []byte
	tmp := make([]byte, 4)
	binary.BigEndian.PutUint32(tmp, id)
	for i := 0; i < 4; i++ {
		if tmp[i] != 0 || i == 3 {
			idBytes = tmp[i:]
			break
		}
	}
	var sz []byte
	switch {
	case len(b) < 0x7f:
		sz = []byte{byte(len(b)) | 0x80}
	case len(b) < 0x3fff:
		sz = []byte{byte(len(b)>>8) | 0x40, byte(len(b))}
	default:
		sz = []byte{byte(len(b)>>16) | 0x20, byte(len(b) >> 8), byte(len(b))}
	}
	return bytes.Join([][]byte{idBytes, sz, b}, nil)
}

func buildAudioOnlyMKV() []byte {
	ebmlHdr := ebmlTestElem(0x1a45dfa3, ebmlTestElem(0x4282, []byte("matroska")))
	dur := make([]byte, 8)
	binary.BigEndian.PutUint64(dur, 0x408f400000000000) // 1000.0 ms float64
	info := ebmlTestElem(0x1549a966,
		ebmlTestElem(0x2ad7b1, []byte{0x0f, 0x42, 0x40}), // TimecodeScale = 1,000,000
		ebmlTestElem(0x4489, dur),
	)
	audio := ebmlTestElem(0xe1,
		ebmlTestElem(0x9f, []byte{2}),
		ebmlTestElem(0xb5, []byte{0x47, 0x3b, 0x80, 0x00}), // 48000 float32
	)
	track := ebmlTestElem(0xae,
		ebmlTestElem(0xd7, []byte{1}),
		ebmlTestElem(0x83, []byte{2}), // audio
		ebmlTestElem(0x86, []byte("A_AC3")),
		audio,
	)
	tracks := ebmlTestElem(0x1654ae6b, track)
	seg := ebmlTestElem(0x18538067, info, tracks)
	return append(ebmlHdr, seg...)
}

func buildEncryptedMKV() []byte {
	ebmlHdr := ebmlTestElem(0x1a45dfa3, ebmlTestElem(0x4282, []byte("matroska")))
	dur := make([]byte, 8)
	binary.BigEndian.PutUint64(dur, 0x408f400000000000)
	info := ebmlTestElem(0x1549a966,
		ebmlTestElem(0x2ad7b1, []byte{0x0f, 0x42, 0x40}),
		ebmlTestElem(0x4489, dur),
	)
	enc := ebmlTestElem(0x6d80, ebmlTestElem(0x6240, ebmlTestElem(0x5033, []byte{1})))
	track := ebmlTestElem(0xae,
		ebmlTestElem(0xd7, []byte{1}),
		ebmlTestElem(0x83, []byte{1}), // video
		ebmlTestElem(0x86, []byte("V_MPEG4/ISO/AVC")),
		enc,
	)
	tracks := ebmlTestElem(0x1654ae6b, track)
	seg := ebmlTestElem(0x18538067, info, tracks)
	return append(ebmlHdr, seg...)
}

func mp4TestBox(kind string, parts ...[]byte) []byte {
	body := bytes.Join(parts, nil)
	hdr := make([]byte, 8)
	binary.BigEndian.PutUint32(hdr, uint32(len(body)+8))
	copy(hdr[4:], kind)
	return append(hdr, body...)
}

func buildEncryptedMP4() []byte {
	ftyp := mp4TestBox("ftyp", []byte("isom\x00\x00\x02\x00isom"))
	mvhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mvhd[12:], 1000) // timescale
	binary.BigEndian.PutUint32(mvhd[16:], 5000) // duration
	hdlr := append(make([]byte, 8), []byte("vide\x00\x00\x00\x00")...)
	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:], 1000)
	binary.BigEndian.PutUint32(mdhd[16:], 5000)
	encv := mp4TestBox("encv", make([]byte, 78), mp4TestBox("sinf", mp4TestBox("schm", []byte{0, 0, 0, 0, 'c', 'e', 'n', 'c'})))
	stsd := mp4TestBox("stsd", []byte{0, 0, 0, 0, 0, 0, 0, 1}, encv)
	stbl := mp4TestBox("stbl", stsd)
	trak := mp4TestBox("trak", mp4TestBox("mdia", mp4TestBox("hdlr", hdlr), mp4TestBox("mdhd", mdhd), mp4TestBox("minf", stbl)))
	moov := mp4TestBox("moov", mp4TestBox("mvhd", mvhd), trak)
	return append(ftyp, moov...)
}
