package aiolib

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// Compile-time checks that *usenet.Fetcher satisfies Validator's interfaces.
var (
	_ ArticleFetcher = (*usenet.Fetcher)(nil)
	_ BatchStatter   = (*usenet.Fetcher)(nil)
)

func newTestFetcher(t *testing.T, providers []config.UsenetProvider, opts usenet.Options) *usenet.Fetcher {
	t.Helper()
	if opts.MinIdle == 0 {
		opts.MinIdle = -1
	}
	f := usenet.New(providers, opts)
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func makePayload(size int, seed byte) []byte {
	b := make([]byte, size)
	for i := range b {
		b[i] = byte((i*73)^(i>>3)) ^ seed
	}
	return b
}

// loadStreamPar2Fixture returns the synthetic repair.mkv payload and matching
// independently-generated PAR2 index + 4-block recovery volume from
// internal/par2/testdata (slice size 16384, 4 recovery blocks).
func loadStreamPar2Fixture(t *testing.T) (video, index, volume []byte) {
	t.Helper()
	video = make([]byte, 131123)
	for i := range video {
		video[i] = byte((i * 73) ^ (i >> 3) ^ 41)
	}
	copy(video, []byte{0x1a, 0x45, 0xdf, 0xa3})
	var err error
	index, err = os.ReadFile(filepath.Join("..", "par2", "testdata", "stream.par2"))
	if err != nil {
		t.Fatal(err)
	}
	volume, err = os.ReadFile(filepath.Join("..", "par2", "testdata", "stream.vol0+4.par2"))
	if err != nil {
		t.Fatal(err)
	}
	return video, index, volume
}

func postedFileByName(t *testing.T, post *nntptest.Posting, name string) nntptest.PostedFile {
	t.Helper()
	for _, f := range post.Files {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("posted file %q not found", name)
	return nntptest.PostedFile{}
}

func TestValidatorComplete(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{Username: "u", Password: "p"})
	// 150 segments so validation exercises multiple batches of 64 (64 + 64 + 22).
	data := makePayload(150*256, 7)
	post, err := srv.Post(map[string][]byte{"movie.2026.mkv": data}, 256, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}

	f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
	v, err := NewValidator(f, ValidatorOptions{})
	if err != nil {
		t.Fatal(err)
	}

	verdict, err := v.Validate(context.Background(), post.NZB)
	if err != nil {
		t.Fatalf("Validate error: %v", err)
	}
	if verdict.Status != StatusComplete || !verdict.Playable() {
		t.Fatalf("expected Complete/playable, got %+v", verdict)
	}
	if verdict.TotalArticles != 150 || verdict.CheckedArticles != 150 || verdict.MissingArticles != 0 {
		t.Fatalf("unexpected counts: %+v", verdict)
	}
	if verdict.MissingBlocks != 0 || verdict.RecoveryBlocks != 0 {
		t.Fatalf("expected zero PAR2 counts on complete release: %+v", verdict)
	}
	if verdict.CheckedDuration <= 0 {
		t.Fatalf("expected positive CheckedDuration, got %v", verdict.CheckedDuration)
	}
	if st := srv.Stats(); st.Commands["STAT"] != 150 || st.Commands["BODY"] != 0 {
		t.Fatalf("expected 150 STATs and 0 BODYs, got %+v", st.Commands)
	}
	if fst := f.Stats(); len(fst) == 0 || fst[0].STATBatches == 0 {
		t.Fatalf("expected pipelined STAT batches, got %+v", fst)
	}
}

func TestValidatorCatchesMidFileGap(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{})
	// 200 segments with a single missing article right in the middle (#100):
	// a sampled ~24-article health check can miss this, whereas full STAT catches it.
	data := makePayload(200*256, 11)
	post, err := srv.Post(map[string][]byte{"big.movie.mkv": data}, 256, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pf := postedFileByName(t, post, "big.movie.mkv")
	srv.Remove(pf.Segments[99].MessageID) // 1-based segment #100

	f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
	v, err := NewValidator(f, ValidatorOptions{})
	if err != nil {
		t.Fatal(err)
	}

	verdict, err := v.Validate(context.Background(), post.NZB)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if verdict.Status != StatusUnrepairable || verdict.Playable() {
		t.Fatalf("expected Unrepairable, got %+v", verdict)
	}
	// With no PAR2 the first confirmed miss ends the check, so not every
	// article is STATed; the gap is still caught.
	if verdict.TotalArticles != 200 || verdict.CheckedArticles < 1 || verdict.CheckedArticles > 200 || verdict.MissingArticles != 1 {
		t.Fatalf("unexpected counts: %+v", verdict)
	}
	if verdict.RecoveryBlocks != 0 || verdict.Reason != "no par2 files" {
		t.Fatalf("unexpected PAR2 detail: %+v", verdict)
	}
}

func TestValidatorBackfillProvider(t *testing.T) {
	s1 := nntptest.Start(t, nntptest.Options{})
	s2 := nntptest.Start(t, nntptest.Options{})
	data := makePayload(40*256, 3)
	post, err := s1.Post(map[string][]byte{"show.s01e01.mkv": data}, 256, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	// Mirror the missing article onto the block/backfill provider only.
	pf := postedFileByName(t, post, "show.s01e01.mkv")
	midID := pf.Segments[20].MessageID
	s2.AddArticle(midID, []byte("backfill-present"))
	s1.Remove(midID)

	p2 := s2.Provider("block", 2)
	p2.Backfill = true
	f := newTestFetcher(t, []config.UsenetProvider{s1.Provider("primary", 4), p2}, usenet.Options{Retries: 0})
	v, err := NewValidator(f, ValidatorOptions{})
	if err != nil {
		t.Fatal(err)
	}

	verdict, err := v.Validate(context.Background(), post.NZB)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if verdict.Status != StatusComplete || verdict.MissingArticles != 0 {
		t.Fatalf("expected backfill to make release Complete, got %+v", verdict)
	}

	// Removing from backfill too makes it unrepairable.
	s2.Remove(midID)
	verdict, err = v.Validate(context.Background(), post.NZB)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if verdict.Status != StatusUnrepairable || verdict.MissingArticles != 1 {
		t.Fatalf("expected Unrepairable when missing on all providers, got %+v", verdict)
	}
}

func TestValidatorRepairableViaPAR2(t *testing.T) {
	video, index, volume := loadStreamPar2Fixture(t)

	t.Run("single missing segment inside one slice", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(map[string][]byte{
			"repair.mkv":         video,
			"stream.par2":        index,
			"stream.vol0+4.par2": volume,
		}, 5120, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		pf := postedFileByName(t, post, "repair.mkv")
		srv.Remove(pf.Segments[0].MessageID) // bytes [0, 5120) -> slice 0 only

		f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
		v, err := NewValidator(f, ValidatorOptions{})
		if err != nil {
			t.Fatal(err)
		}

		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if verdict.Status != StatusRepairable || !verdict.Playable() {
			t.Fatalf("expected Repairable, got %+v", verdict)
		}
		if verdict.MissingArticles != 1 || verdict.MissingBlocks != 1 || verdict.RecoveryBlocks != 4 {
			t.Fatalf("expected missingArticles=1 missingBlocks=1 recoveryBlocks=4, got %+v", verdict)
		}
	})

	t.Run("segment straddling slice boundary needs two recovery blocks", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(map[string][]byte{
			"repair.mkv":         video,
			"stream.par2":        index,
			"stream.vol0+4.par2": volume,
		}, 5120, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		pf := postedFileByName(t, post, "repair.mkv")
		// Segment 4 covers [15360, 20480), crossing slice boundary 16384 -> slices 0 and 1.
		srv.Remove(pf.Segments[3].MessageID)

		f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
		v, err := NewValidator(f, ValidatorOptions{})
		if err != nil {
			t.Fatal(err)
		}

		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if verdict.Status != StatusRepairable {
			t.Fatalf("expected Repairable, got %+v", verdict)
		}
		if verdict.MissingArticles != 1 || verdict.MissingBlocks != 2 || verdict.RecoveryBlocks != 4 {
			t.Fatalf("expected missingArticles=1 missingBlocks=2 recoveryBlocks=4, got %+v", verdict)
		}
	})

	t.Run("exact boundary recovery blocks equal missing blocks", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(map[string][]byte{
			"repair.mkv":         video,
			"stream.par2":        index,
			"stream.vol0+4.par2": volume,
		}, 5120, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		pf := postedFileByName(t, post, "repair.mkv")
		// Pick segments cleanly inside distinct 16 KiB slices:
		// seg 1 [0,5120)->s0, seg 5 [20480,25600)->s1, seg 8 [35840,40960)->s2, seg 11 [51200,56320)->s3.
		for _, idx := range []int{0, 4, 7, 10} {
			srv.Remove(pf.Segments[idx].MessageID)
		}

		f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
		v, err := NewValidator(f, ValidatorOptions{})
		if err != nil {
			t.Fatal(err)
		}

		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if verdict.Status != StatusRepairable {
			t.Fatalf("expected Repairable at exact parity boundary, got %+v", verdict)
		}
		if verdict.MissingArticles != 4 || verdict.MissingBlocks != 4 || verdict.RecoveryBlocks != 4 {
			t.Fatalf("expected 4 missing articles, 4 missing blocks, 4 recovery blocks; got %+v", verdict)
		}
	})

	t.Run("falls back to recovery volume when par2 index is missing", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(map[string][]byte{
			"repair.mkv":         video,
			"stream.par2":        index,
			"stream.vol0+4.par2": volume,
		}, 5120, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		srv.Remove(postedFileByName(t, post, "repair.mkv").Segments[0].MessageID)
		// Delete the metadata-only .par2 index completely.
		for _, seg := range postedFileByName(t, post, "stream.par2").Segments {
			srv.Remove(seg.MessageID)
		}

		f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
		v, err := NewValidator(f, ValidatorOptions{})
		if err != nil {
			t.Fatal(err)
		}

		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if verdict.Status != StatusRepairable || verdict.MissingBlocks != 1 || verdict.RecoveryBlocks != 4 {
			t.Fatalf("expected Repairable via volume fallback, got %+v", verdict)
		}
	})

	t.Run("identifies obfuscated payload file via par2 16k md5", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		obfName := "9f86d081884c7d659a2feaa0c55ad015.bin"
		post, err := srv.Post(map[string][]byte{
			obfName:              video,
			"stream.par2":        index,
			"stream.vol0+4.par2": volume,
		}, 16384, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		// Keep segment 1 so MD5_16k identifies the obfuscated file; delete segment 5.
		srv.Remove(postedFileByName(t, post, obfName).Segments[4].MessageID)

		f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
		v, err := NewValidator(f, ValidatorOptions{})
		if err != nil {
			t.Fatal(err)
		}

		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if verdict.Status != StatusRepairable || verdict.RecoveryBlocks != 4 {
			t.Fatalf("expected obfuscated release to be Repairable, got %+v", verdict)
		}
	})
}

func TestValidatorUnrepairableViaPAR2(t *testing.T) {
	video, index, volume := loadStreamPar2Fixture(t)

	t.Run("more missing blocks than recovery blocks", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(map[string][]byte{
			"repair.mkv":         video,
			"stream.par2":        index,
			"stream.vol0+4.par2": volume,
		}, 5120, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		pf := postedFileByName(t, post, "repair.mkv")
		// Damage 5 distinct slices: s0, s1, s2, s3, s4 (only 4 recovery blocks exist).
		for _, idx := range []int{0, 4, 7, 10, 14} {
			srv.Remove(pf.Segments[idx].MessageID)
		}

		f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
		v, err := NewValidator(f, ValidatorOptions{})
		if err != nil {
			t.Fatal(err)
		}

		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if verdict.Status != StatusUnrepairable || verdict.Playable() {
			t.Fatalf("expected Unrepairable, got %+v", verdict)
		}
		if verdict.MissingArticles != 5 || verdict.MissingBlocks < 5 || verdict.RecoveryBlocks != 4 {
			t.Fatalf("expected missingBlocks>=5 recoveryBlocks=4, got %+v", verdict)
		}
	})

	t.Run("damaged par2 recovery volume leaves insufficient recovery blocks", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(map[string][]byte{
			"repair.mkv":         video,
			"stream.par2":        index,
			"stream.vol0+4.par2": volume,
		}, 5120, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		// Damage 2 distinct slices of repair.mkv.
		pf := postedFileByName(t, post, "repair.mkv")
		srv.Remove(pf.Segments[0].MessageID, pf.Segments[4].MessageID)

		// Delete every other segment of the PAR2 recovery volume so no 16 KiB
		// recovery packet survives intact.
		vol := postedFileByName(t, post, "stream.vol0+4.par2")
		for i := 0; i < len(vol.Segments); i += 2 {
			srv.Remove(vol.Segments[i].MessageID)
		}

		f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
		v, err := NewValidator(f, ValidatorOptions{})
		if err != nil {
			t.Fatal(err)
		}

		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if verdict.Status != StatusUnrepairable {
			t.Fatalf("expected Unrepairable when PAR2 volume is damaged, got %+v", verdict)
		}
		if verdict.RecoveryBlocks >= verdict.MissingBlocks {
			t.Fatalf("expected recoveryBlocks < missingBlocks, got %+v", verdict)
		}
	})

	t.Run("missing article in file unprotected by par2", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(map[string][]byte{
			"repair.mkv":         video,
			"unprotected.mkv":    makePayload(20*1024, 9),
			"stream.par2":        index,
			"stream.vol0+4.par2": volume,
		}, 5120, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		srv.Remove(postedFileByName(t, post, "unprotected.mkv").Segments[1].MessageID)

		f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
		v, err := NewValidator(f, ValidatorOptions{})
		if err != nil {
			t.Fatal(err)
		}

		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if verdict.Status != StatusUnrepairable || verdict.Reason != "unprotected file missing articles" {
			t.Fatalf("expected Unrepairable for unprotected file, got %+v", verdict)
		}
	})
}

func TestValidatorContextCancellation(t *testing.T) {
	t.Run("cancelled before validate", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(map[string][]byte{"movie.mkv": makePayload(10*256, 1)}, 256, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 2)}, usenet.Options{Retries: 0})
		v, err := NewValidator(f, ValidatorOptions{})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		verdict, err := v.Validate(ctx, post.NZB)
		if !errors.Is(err, context.Canceled) || !errors.Is(verdict.Err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got verdict=%+v err=%v", verdict, err)
		}
		if verdict.Status != "" {
			t.Fatalf("expected empty status on cancellation, got %q", verdict.Status)
		}
		if got := srv.Stats().Commands["STAT"]; got != 0 {
			t.Fatalf("expected 0 STATs on pre-cancelled context, got %d", got)
		}
	})

	t.Run("cancelled mid STAT batches", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		// 160 segments with BatchSize 32 -> 5 batches.
		post, err := srv.Post(map[string][]byte{"movie.mkv": makePayload(160*256, 2)}, 256, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var statsSeen atomic.Int32
		srv.SetFault(func(cmd, _ string) nntptest.Fault {
			if cmd == "STAT" && statsSeen.Add(1) == 40 {
				cancel()
			}
			return nntptest.Fault{}
		})

		f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 1)}, usenet.Options{Retries: 0})
		v, err := NewValidator(f, ValidatorOptions{BatchSize: 32})
		if err != nil {
			t.Fatal(err)
		}

		verdict, err := v.Validate(ctx, post.NZB)
		if !errors.Is(err, context.Canceled) || !errors.Is(verdict.Err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got verdict=%+v err=%v", verdict, err)
		}
		if verdict.Status != "" {
			t.Fatalf("expected empty status on cancellation, got %q", verdict.Status)
		}
		if verdict.CheckedArticles >= 160 {
			t.Fatalf("expected cancellation before all 160 articles checked, got %d", verdict.CheckedArticles)
		}
	})

	t.Run("cancelled during PAR2 body fetch", func(t *testing.T) {
		video, index, volume := loadStreamPar2Fixture(t)
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(map[string][]byte{
			"repair.mkv":         video,
			"stream.par2":        index,
			"stream.vol0+4.par2": volume,
		}, 5120, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		srv.Remove(postedFileByName(t, post, "repair.mkv").Segments[0].MessageID)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		srv.SetFault(func(cmd, _ string) nntptest.Fault {
			if cmd == "BODY" {
				cancel()
				return nntptest.Fault{Delay: 200 * time.Millisecond}
			}
			return nntptest.Fault{}
		})

		f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 2)}, usenet.Options{Retries: 0})
		v, err := NewValidator(f, ValidatorOptions{})
		if err != nil {
			t.Fatal(err)
		}

		verdict, err := v.Validate(ctx, post.NZB)
		if !errors.Is(err, context.Canceled) || !errors.Is(verdict.Err, context.Canceled) {
			t.Fatalf("expected context.Canceled during PAR2 fetch, got verdict=%+v err=%v", verdict, err)
		}
		if verdict.Status != "" {
			t.Fatalf("expected empty status on cancellation, got %q", verdict.Status)
		}
	})
}

type recordingBatchFetcher struct {
	present    map[string]bool
	batches    []int
	bgChecks   int
	statErr    error
	bodyByID   map[string][]byte
	bodyCalled int
}

func (r *recordingBatchFetcher) Stat(ctx context.Context, id string) (bool, error) {
	if core.IsBackgroundCheck(ctx) {
		r.bgChecks++
	}
	if r.statErr != nil {
		return false, r.statErr
	}
	return r.present[id], nil
}

func (r *recordingBatchFetcher) StatMany(ctx context.Context, ids []string) (map[string]bool, error) {
	if core.IsBackgroundCheck(ctx) {
		r.bgChecks++
	}
	r.batches = append(r.batches, len(ids))
	if r.statErr != nil {
		return nil, r.statErr
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = r.present[id]
	}
	return out, nil
}

func (r *recordingBatchFetcher) Body(_ context.Context, id string, _ []string, _ core.Priority) ([]byte, error) {
	r.bodyCalled++
	if b, ok := r.bodyByID[id]; ok {
		return b, nil
	}
	return nil, core.ErrArticleMissing
}

type singleStatFetcher struct {
	present map[string]bool
	calls   int
}

func (s *singleStatFetcher) Stat(_ context.Context, id string) (bool, error) {
	s.calls++
	return s.present[id], nil
}

func (s *singleStatFetcher) Body(_ context.Context, _ string, _ []string, _ core.Priority) ([]byte, error) {
	return nil, core.ErrArticleMissing
}

type capRecordingBatchFetcher struct {
	*recordingBatchFetcher
	prefetch int
}

func (c *capRecordingBatchFetcher) PrefetchConnections() int {
	return c.prefetch
}

func TestValidatorBatchingAndFallback(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{})
	post, err := srv.Post(map[string][]byte{"movie.mkv": makePayload(150*256, 5)}, 256, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	present := make(map[string]bool, 150)
	for _, seg := range post.Files[0].Segments {
		present[seg.MessageID] = true
	}

	t.Run("splits into batches of 64 and marks background context", func(t *testing.T) {
		rf := &recordingBatchFetcher{present: present}
		v, err := NewValidator(rf, ValidatorOptions{BatchSize: 64})
		if err != nil {
			t.Fatal(err)
		}
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil || verdict.Status != StatusComplete {
			t.Fatalf("unexpected verdict=%+v err=%v", verdict, err)
		}
		want := []int{64, 64, 22}
		if len(rf.batches) != len(want) {
			t.Fatalf("batches=%v, want %v", rf.batches, want)
		}
		for i := range want {
			if rf.batches[i] != want[i] {
				t.Fatalf("batch %d size=%d, want %d (all=%v)", i, rf.batches[i], want[i], rf.batches)
			}
		}
		if rf.bgChecks != len(want) {
			t.Fatalf("expected background check context on every batch, got %d/%d", rf.bgChecks, len(want))
		}
	})

	t.Run("falls back to single Stat when BatchStatter not implemented", func(t *testing.T) {
		sf := &singleStatFetcher{present: present}
		v, err := NewValidator(sf, ValidatorOptions{})
		if err != nil {
			t.Fatal(err)
		}
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil || verdict.Status != StatusComplete || sf.calls != 150 {
			t.Fatalf("unexpected fallback result: verdict=%+v err=%v calls=%d", verdict, err, sf.calls)
		}
	})

	t.Run("scales default batch size with PrefetchConnections", func(t *testing.T) {
		if DefaultStatBatchSize != 512 {
			t.Fatalf("DefaultStatBatchSize = %d, want 512", DefaultStatBatchSize)
		}
		largeSrv := nntptest.Start(t, nntptest.Options{})
		largePost, err := largeSrv.Post(map[string][]byte{"big.mkv": makePayload(1500*256, 5)}, 256, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		largePresent := make(map[string]bool, 1500)
		for _, seg := range largePost.Files[0].Segments {
			largePresent[seg.MessageID] = true
		}

		cf := &capRecordingBatchFetcher{
			recordingBatchFetcher: &recordingBatchFetcher{present: largePresent},
			prefetch:              20,
		}
		v, err := NewValidator(cf, ValidatorOptions{})
		if err != nil {
			t.Fatal(err)
		}
		verdict, err := v.Validate(context.Background(), largePost.NZB)
		if err != nil || verdict.Status != StatusComplete {
			t.Fatalf("unexpected verdict=%+v err=%v", verdict, err)
		}
		// 64 * 20 = 1280 for the first batch, 220 for the remainder.
		want := []int{1280, 220}
		if len(cf.batches) != len(want) || cf.batches[0] != want[0] || cf.batches[1] != want[1] {
			t.Fatalf("batches=%v, want %v", cf.batches, want)
		}

		// When playback reduces PrefetchConnections to 5, effective batch size
		// falls back to DefaultStatBatchSize (512).
		cf.batches = nil
		cf.prefetch = 5
		verdict, err = v.Validate(context.Background(), largePost.NZB)
		if err != nil || verdict.Status != StatusComplete {
			t.Fatalf("unexpected playback-pared verdict=%+v err=%v", verdict, err)
		}
		wantPared := []int{512, 512, 476}
		if len(cf.batches) != len(wantPared) {
			t.Fatalf("pared batches=%v, want %v", cf.batches, wantPared)
		}
		for i := range wantPared {
			if cf.batches[i] != wantPared[i] {
				t.Fatalf("pared batch %d=%d, want %d (all=%v)", i, cf.batches[i], wantPared[i], cf.batches)
			}
		}
	})
}

func TestValidatorEdgeCases(t *testing.T) {
	t.Run("nil fetcher rejected", func(t *testing.T) {
		if _, err := NewValidator(nil, ValidatorOptions{}); err == nil {
			t.Fatal("expected error for nil fetcher")
		}
	})

	t.Run("invalid NZB returns ErrInvalid", func(t *testing.T) {
		rf := &recordingBatchFetcher{}
		v, _ := NewValidator(rf, ValidatorOptions{})
		verdict, err := v.Validate(context.Background(), []byte("not xml"))
		if !errors.Is(err, nzb.ErrInvalid) || !errors.Is(verdict.Err, nzb.ErrInvalid) {
			t.Fatalf("expected nzb.ErrInvalid, got verdict=%+v err=%v", verdict, err)
		}
	})

	t.Run("missing PAR2 volume segment does not fail complete payload", func(t *testing.T) {
		video, index, volume := loadStreamPar2Fixture(t)
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(map[string][]byte{
			"repair.mkv":         video,
			"stream.par2":        index,
			"stream.vol0+4.par2": volume,
		}, 5120, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		// Remove a PAR2 recovery segment while keeping all payload segments intact.
		srv.Remove(postedFileByName(t, post, "stream.vol0+4.par2").Segments[0].MessageID)

		f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 2)}, usenet.Options{Retries: 0})
		v, _ := NewValidator(f, ValidatorOptions{})
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil || verdict.Status != StatusComplete || verdict.MissingArticles != 0 {
			t.Fatalf("expected Complete when only PAR2 has missing segment, got verdict=%+v err=%v", verdict, err)
		}
		if srv.Stats().Commands["BODY"] != 0 {
			t.Fatalf("expected 0 BODY calls for complete release, got %d", srv.Stats().Commands["BODY"])
		}
	})

	t.Run("XML segment gap is detected as missing", func(t *testing.T) {
		xmlDoc := `<?xml version="1.0" encoding="UTF-8"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
  <file poster="test" date="1700000000" subject="&quot;movie.mkv&quot; yEnc (1/3)">
    <groups><group>alt.binaries.test</group></groups>
    <segments>
      <segment bytes="1000" number="1">p1@test</segment>
      <segment bytes="1000" number="3">p3@test</segment>
    </segments>
  </file>
</nzb>`
		rf := &recordingBatchFetcher{present: map[string]bool{"p1@test": true, "p3@test": true}}
		v, _ := NewValidator(rf, ValidatorOptions{})
		verdict, err := v.Validate(context.Background(), []byte(xmlDoc))
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if verdict.Status != StatusUnrepairable || verdict.TotalArticles != 3 || verdict.MissingArticles != 1 {
			t.Fatalf("expected XML gap to be detected: %+v", verdict)
		}
	})

	t.Run("repost alternate covers missing primary segment", func(t *testing.T) {
		xmlDoc := `<?xml version="1.0" encoding="UTF-8"?>
<nzb xmlns="http://www.newzbin.com/DTD/2003/nzb">
  <file poster="test" date="1700000000" subject="&quot;movie.mkv&quot; yEnc (1/2)">
    <groups><group>alt.binaries.test</group></groups>
    <segments>
      <segment bytes="1000" number="1">p1@test</segment>
      <segment bytes="1000" number="2">p2-gone@test</segment>
      <segment bytes="1000" number="2">p2-fill@test</segment>
    </segments>
  </file>
</nzb>`
		rf := &recordingBatchFetcher{present: map[string]bool{
			"p1@test":      true,
			"p2-gone@test": false,
			"p2-fill@test": true,
		}}
		v, _ := NewValidator(rf, ValidatorOptions{})
		verdict, err := v.Validate(context.Background(), []byte(xmlDoc))
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if verdict.Status != StatusComplete || verdict.MissingArticles != 0 {
			t.Fatalf("expected Complete via alternate fill, got %+v", verdict)
		}
	})

	t.Run("transient provider error returns error instead of unrepairable", func(t *testing.T) {
		boom := errors.New("connection reset")
		rf := &recordingBatchFetcher{statErr: boom}
		v, _ := NewValidator(rf, ValidatorOptions{})
		xmlDoc := `<?xml version="1.0"?><nzb><file subject="&quot;a.mkv&quot; yEnc (1/1)"><groups><group>g</group></groups><segments><segment bytes="100" number="1">a1@test</segment></segments></file></nzb>`
		verdict, err := v.Validate(context.Background(), []byte(xmlDoc))
		if !errors.Is(err, boom) || !errors.Is(verdict.Err, boom) || verdict.Status != "" {
			t.Fatalf("expected transient error with empty status, got verdict=%+v err=%v", verdict, err)
		}
	})
}

func TestValidatorMaxSampleArticles(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{})
	// 2,000 segments across two payload files (1,200 + 800).
	post, err := srv.Post(map[string][]byte{
		"movie.part1.rar": makePayload(1200*256, 1),
		"movie.part2.rar": makePayload(800*256, 2),
	}, 256, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	present := make(map[string]bool, 2000)
	for _, f := range post.Files {
		for _, seg := range f.Segments {
			present[seg.MessageID] = true
		}
	}

	t.Run("caps STATs to MaxSampleArticles and covers file head and tail", func(t *testing.T) {
		rf := &recordingBatchFetcher{present: present}
		v, err := NewValidator(rf, ValidatorOptions{MaxSampleArticles: DefaultMaxSampleArticles})
		if err != nil {
			t.Fatal(err)
		}
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if verdict.Status != StatusComplete || !verdict.Playable() {
			t.Fatalf("expected Complete, got %+v", verdict)
		}
		if verdict.TotalArticles != 2000 {
			t.Fatalf("TotalArticles = %d, want 2000", verdict.TotalArticles)
		}
		if verdict.CheckedArticles != DefaultMaxSampleArticles {
			t.Fatalf("CheckedArticles = %d, want %d", verdict.CheckedArticles, DefaultMaxSampleArticles)
		}
	})

	t.Run("detects missing file boundary segment under sampling", func(t *testing.T) {
		missingTail := make(map[string]bool, len(present))
		for k, v := range present {
			missingTail[k] = v
		}
		part2 := postedFileByName(t, post, "movie.part2.rar")
		missingTail[part2.Segments[len(part2.Segments)-1].MessageID] = false

		rf := &recordingBatchFetcher{present: missingTail}
		v, err := NewValidator(rf, ValidatorOptions{MaxSampleArticles: DefaultMaxSampleArticles})
		if err != nil {
			t.Fatal(err)
		}
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if verdict.Status != StatusUnrepairable || verdict.MissingArticles != 1 {
			t.Fatalf("expected Unrepairable with 1 missing boundary article, got %+v", verdict)
		}
	})

	t.Run("skips PAR2 STATs when payload is complete", func(t *testing.T) {
		video, index, volume := loadStreamPar2Fixture(t)
		par2Srv := nntptest.Start(t, nntptest.Options{})
		par2Post, err := par2Srv.Post(map[string][]byte{
			"repair.mkv":         video,
			"stream.par2":        index,
			"stream.vol0+4.par2": volume,
		}, 5120, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		payloadSegs := len(postedFileByName(t, par2Post, "repair.mkv").Segments)
		f := newTestFetcher(t, []config.UsenetProvider{par2Srv.Provider("primary", 2)}, usenet.Options{Retries: 0})
		v, err := NewValidator(f, ValidatorOptions{MaxSampleArticles: DefaultMaxSampleArticles})
		if err != nil {
			t.Fatal(err)
		}
		verdict, err := v.Validate(context.Background(), par2Post.NZB)
		if err != nil || verdict.Status != StatusComplete {
			t.Fatalf("unexpected verdict=%+v err=%v", verdict, err)
		}
		if verdict.CheckedArticles != payloadSegs {
			t.Fatalf("CheckedArticles = %d, want %d (payload only, skipping PAR2)", verdict.CheckedArticles, payloadSegs)
		}
	})
}
