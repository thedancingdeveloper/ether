package aiolib

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

var _ StreamStatter = (*usenet.Fetcher)(nil)

// streamingFetcher is a recordingBatchFetcher that also streams STATs one by
// one and honours an early stop, like *usenet.Fetcher.StatStream.
type streamingFetcher struct {
	recordingBatchFetcher
	streamed int
}

func (s *streamingFetcher) StatStream(ctx context.Context, ids []string, fn func(string, bool) bool) error {
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		s.streamed++
		if !fn(id, s.present[id]) {
			return nil
		}
	}
	return nil
}

func postSampled(t *testing.T, par2Segs int) *nntptest.Posting {
	t.Helper()
	srv := nntptest.Start(t, nntptest.Options{})
	post, err := srv.Post(map[string][]byte{
		"movie.part1.rar": makePayload(1200*256, 1),
		"movie.part2.rar": makePayload(800*256, 2),
		"movie.par2":      makePayload(par2Segs*256, 3),
	}, 256, nntptest.PostOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return post
}

func presentMap(post *nntptest.Posting, payloadPresent bool) map[string]bool {
	m := make(map[string]bool)
	for _, f := range post.Files {
		for _, seg := range f.Segments {
			m[seg.MessageID] = f.Name == "movie.par2" || payloadPresent
		}
	}
	return m
}

func TestValidatorStatStreamEarlyStop(t *testing.T) {
	t.Run("dead sampled release with PAR2 stops at the sample minimum", func(t *testing.T) {
		post := postSampled(t, 400) // PAR2 bytes too large for the confirmed rule
		sf := &streamingFetcher{recordingBatchFetcher: recordingBatchFetcher{present: presentMap(post, false)}}
		v, err := NewValidator(sf, ValidatorOptions{MaxSampleArticles: DefaultMaxSampleArticles})
		if err != nil {
			t.Fatal(err)
		}
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatal(err)
		}
		if verdict.Status != StatusUnrepairable || verdict.Reason != par2FastFailReason {
			t.Fatalf("got %+v", verdict)
		}
		if sf.streamed != minEarlyStopSample || verdict.CheckedArticles != minEarlyStopSample {
			t.Fatalf("streamed=%d checked=%d, want %d", sf.streamed, verdict.CheckedArticles, minEarlyStopSample)
		}
		if len(sf.batches) != 0 {
			t.Fatalf("unexpected StatMany calls: %v", sf.batches)
		}
	})

	t.Run("confirmed missing bytes beyond PAR2 stop immediately", func(t *testing.T) {
		post := postSampled(t, 20)
		sf := &streamingFetcher{recordingBatchFetcher: recordingBatchFetcher{present: presentMap(post, false)}}
		v, _ := NewValidator(sf, ValidatorOptions{MaxSampleArticles: DefaultMaxSampleArticles})
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatal(err)
		}
		if verdict.Status != StatusUnrepairable || verdict.Reason != par2FastFailReason {
			t.Fatalf("got %+v", verdict)
		}
		if sf.streamed >= minEarlyStopSample {
			t.Fatalf("streamed=%d, want well below 256", sf.streamed)
		}
	})

	t.Run("dead release without PAR2 stops at the first miss", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(map[string][]byte{"movie.rar": makePayload(2000*256, 1)}, 256, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		sf := &streamingFetcher{recordingBatchFetcher: recordingBatchFetcher{present: presentMap(post, false)}}
		v, _ := NewValidator(sf, ValidatorOptions{MaxSampleArticles: DefaultMaxSampleArticles})
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatal(err)
		}
		if verdict.Status != StatusUnrepairable || verdict.Reason != "no par2 files" {
			t.Fatalf("got %+v", verdict)
		}
		if sf.streamed != 1 {
			t.Fatalf("streamed=%d, want 1", sf.streamed)
		}
	})

	t.Run("segments with alternates never trigger early stop", func(t *testing.T) {
		post := postSampled(t, 20)
		doc, err := nzb.Parse(post.NZB)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range doc.Files {
			if f.Info.Kind == nzb.KindPar2 {
				continue
			}
			for i := range f.Segments {
				f.Segments[i].Alternates = []string{"alt-" + f.Segments[i].MessageID}
			}
		}
		sf := &streamingFetcher{recordingBatchFetcher: recordingBatchFetcher{present: presentMap(post, false)}}
		v, _ := NewValidator(sf, ValidatorOptions{MaxSampleArticles: DefaultMaxSampleArticles})
		verdict, err := v.ValidateNZB(context.Background(), doc)
		if err != nil {
			t.Fatal(err)
		}
		if sf.streamed != DefaultMaxSampleArticles {
			t.Fatalf("streamed=%d, want all %d primaries", sf.streamed, DefaultMaxSampleArticles)
		}
		if len(sf.batches) == 0 {
			t.Fatal("alternates were not STATed")
		}
		if verdict.Status != StatusUnrepairable {
			t.Fatalf("got %+v", verdict)
		}
	})

	t.Run("mild damage still completes STAT and PAR2 evaluation", func(t *testing.T) {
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
		payload := postedFileByName(t, post, "repair.mkv")
		srv.Remove(payload.Segments[0].MessageID)
		f := newTestFetcher(t, []config.UsenetProvider{srv.Provider("primary", 4)}, usenet.Options{Retries: 0})
		v, _ := NewValidator(f, ValidatorOptions{})
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatal(err)
		}
		if verdict.Status != StatusRepairable {
			t.Fatalf("got %+v", verdict)
		}
		if verdict.CheckedArticles <= len(payload.Segments) {
			t.Fatalf("CheckedArticles=%d, expected PAR2 STATs beyond %d", verdict.CheckedArticles, len(payload.Segments))
		}
	})
}

// batchStreamFetcher models a multi-pool StatStream that reports nothing until
// it has checked every id it was given, so only the batch size bounds traffic.
type batchStreamFetcher struct {
	recordingBatchFetcher
	statted int
	calls   []int
	err     error
	// timeoutAfter makes ids at or beyond this position in a call uncertain.
	timeoutAfter int
}

func (b *batchStreamFetcher) StatStream(ctx context.Context, ids []string, fn func(string, bool) bool) error {
	b.calls = append(b.calls, len(ids))
	b.statted += len(ids)
	for i, id := range ids {
		if b.err != nil && i >= b.timeoutAfter {
			break
		}
		if !fn(id, b.present[id]) {
			return nil
		}
	}
	return b.err
}

func TestValidatorStatStreamTwoStageProbe(t *testing.T) {
	t.Run("dead release sends at most the probe batch", func(t *testing.T) {
		post := postSampled(t, 400)
		bf := &batchStreamFetcher{recordingBatchFetcher: recordingBatchFetcher{present: presentMap(post, false)}}
		v, _ := NewValidator(bf, ValidatorOptions{MaxSampleArticles: DefaultMaxSampleArticles})
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatal(err)
		}
		if verdict.Status != StatusUnrepairable {
			t.Fatalf("got %+v", verdict)
		}
		if bf.statted > 48 || len(bf.calls) != 1 {
			t.Fatalf("statted=%d calls=%v, want one call of <=48", bf.statted, bf.calls)
		}
	})

	t.Run("healthy release still STATs every sampled article", func(t *testing.T) {
		post := postSampled(t, 400)
		bf := &batchStreamFetcher{recordingBatchFetcher: recordingBatchFetcher{present: presentMap(post, true)}}
		v, _ := NewValidator(bf, ValidatorOptions{MaxSampleArticles: DefaultMaxSampleArticles})
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatal(err)
		}
		if verdict.Status != StatusComplete {
			t.Fatalf("got %+v", verdict)
		}
		if bf.statted != DefaultMaxSampleArticles || len(bf.calls) != 2 {
			t.Fatalf("statted=%d calls=%v", bf.statted, bf.calls)
		}
	})

	t.Run("probe spans every payload file", func(t *testing.T) {
		ids := make([]string, 256)
		for i := range ids {
			ids[i] = string(rune('a'+i/26)) + string(rune('a'+i%26))
		}
		probe, rest := splitStatProbe(ids, 48)
		if len(probe) != 48 || len(rest) != 208 {
			t.Fatalf("probe=%d rest=%d", len(probe), len(rest))
		}
		if probe[0] != ids[0] || probe[47] < ids[240] {
			t.Fatalf("probe does not span the release: first=%s last=%s", probe[0], probe[47])
		}
	})

	t.Run("timeouts with every answer missing reject instead of erroring", func(t *testing.T) {
		post := postSampled(t, 20)
		bf := &batchStreamFetcher{
			recordingBatchFetcher: recordingBatchFetcher{present: presentMap(post, false)},
			err:                   context.DeadlineExceeded,
			timeoutAfter:          40,
		}
		// Confirmed-bytes rule would fire first with tiny PAR2; use large PAR2
		// so only the all-missing guard can reject.
		post = postSampled(t, 400)
		bf.present = presentMap(post, false)
		bf.timeoutAfter = 31 // fewer than the extrapolation minimum answered
		v, _ := NewValidator(bf, ValidatorOptions{MaxSampleArticles: DefaultMaxSampleArticles})
		if _, err := v.Validate(context.Background(), post.NZB); err == nil {
			t.Fatal("expected transient error when too few providers answered")
		}
		bf.calls, bf.statted = nil, 0
		bf.timeoutAfter = 40
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if verdict.Status != StatusUnrepairable {
			t.Fatalf("got %+v", verdict)
		}
	})
}
