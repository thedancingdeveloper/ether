package aiolib

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

const par2FastFailReason = "missing payload exceeds par2 recovery capacity"

func statTotal(rf *recordingBatchFetcher) int {
	n := 0
	for _, b := range rf.batches {
		n += b
	}
	return n
}

func TestValidatorPar2FastFail(t *testing.T) {
	video, index, volume := loadStreamPar2Fixture(t)
	files := map[string][]byte{
		"repair.mkv":         video,
		"stream.par2":        index,
		"stream.vol0+4.par2": volume,
	}

	t.Run("dead release returns unrepairable without STATing PAR2", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(files, 5120, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		payload := postedFileByName(t, post, "repair.mkv")
		present := make(map[string]bool)
		for _, f := range post.Files {
			for _, seg := range f.Segments {
				present[seg.MessageID] = f.Name != "repair.mkv"
			}
		}
		rf := &recordingBatchFetcher{present: present}
		v, err := NewValidator(rf, ValidatorOptions{})
		if err != nil {
			t.Fatal(err)
		}
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if verdict.Status != StatusUnrepairable || verdict.Reason != par2FastFailReason {
			t.Fatalf("expected fast-fail Unrepairable, got %+v", verdict)
		}
		if got := statTotal(rf); got != len(payload.Segments) {
			t.Fatalf("STAT count = %d, want %d (payload only, no PAR2)", got, len(payload.Segments))
		}
	})

	t.Run("mild damage still STATs PAR2 and is repairable", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(files, 5120, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		payload := postedFileByName(t, post, "repair.mkv")
		srv.Remove(payload.Segments[0].MessageID)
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
		if verdict.CheckedArticles <= len(payload.Segments) {
			t.Fatalf("CheckedArticles = %d, expected PAR2 STATs beyond %d payload segments", verdict.CheckedArticles, len(payload.Segments))
		}
	})

	t.Run("sampled majority-missing payload fast-fails", func(t *testing.T) {
		srv := nntptest.Start(t, nntptest.Options{})
		post, err := srv.Post(map[string][]byte{
			"movie.part1.rar": makePayload(1200*256, 1),
			"movie.part2.rar": makePayload(800*256, 2),
			"movie.par2":      makePayload(20*256, 3),
		}, 256, nntptest.PostOptions{})
		if err != nil {
			t.Fatal(err)
		}
		present := make(map[string]bool)
		for _, f := range post.Files {
			for i, seg := range f.Segments {
				present[seg.MessageID] = f.Name == "movie.par2" || i%4 == 0 // 75% of payload missing
			}
		}
		rf := &recordingBatchFetcher{present: present}
		v, err := NewValidator(rf, ValidatorOptions{MaxSampleArticles: DefaultMaxSampleArticles})
		if err != nil {
			t.Fatal(err)
		}
		verdict, err := v.Validate(context.Background(), post.NZB)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if verdict.Status != StatusUnrepairable || verdict.Reason != par2FastFailReason {
			t.Fatalf("expected fast-fail Unrepairable, got %+v", verdict)
		}
		if got := statTotal(rf); got > DefaultMaxSampleArticles {
			t.Fatalf("STAT count = %d, want <= %d (no PAR2 STATs)", got, DefaultMaxSampleArticles)
		}
	})
}
