package resolver

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
)

type capturedLog struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type captureHandler struct {
	mu      *sync.Mutex
	records *[]capturedLog
}

func newCaptureHandler() (*captureHandler, *[]capturedLog) {
	recs := &[]capturedLog{}
	return &captureHandler{mu: &sync.Mutex{}, records: recs}, recs
}

func (h *captureHandler) Enabled(_ context.Context, lvl slog.Level) bool {
	return lvl >= slog.LevelDebug
}

func (h *captureHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	*h.records = append(*h.records, capturedLog{
		level: r.Level,
		msg:   r.Message,
		attrs: attrs,
	})
	h.mu.Unlock()
	return nil
}

func (h *captureHandler) WithAttrs(_ []slog.Attr) slog.Handler { return h }
func (h *captureHandler) WithGroup(_ string) slog.Handler      { return h }

type fakeValidatedLib struct {
	ready aiolib.ValidatedRelease
	nzb   []byte
	err   error
}

func (f *fakeValidatedLib) ReadyRelease(context.Context, int64, int, int, string) (aiolib.ValidatedRelease, error) {
	if f.err != nil {
		return aiolib.ValidatedRelease{}, f.err
	}
	return f.ready, nil
}

func (f *fakeValidatedLib) LoadNZB(context.Context, string) ([]byte, error) {
	return f.nzb, nil
}

func (f *fakeValidatedLib) DecayRelease(context.Context, string) (bool, error) {
	return false, nil
}

func TestResolverDebugLoggingLifecycleAndFastPath(t *testing.T) {
	handler, records := newCaptureHandler()
	logger := slog.New(handler)

	idx := &fakeIndexer{
		releases: []core.Release{
			{
				ID:      "rel-bad-quality",
				Name:    "The.Matrix.1999.2160p.BluRay.x265-TOO_HIGH",
				Indexer: "idx",
				Size:    20 * 1024 * 1024 * 1024,
				Info:    core.ReleaseInfo{Title: "The Matrix", Year: 1999, Height: 2160, VideoCodec: "hevc"},
			},
			{
				ID:      "rel-winner",
				Name:    "The.Matrix.1999.1080p.BluRay.x264-GOOD",
				Indexer: "idx",
				Size:    10 * 1024 * 1024 * 1024,
				Info:    core.ReleaseInfo{Title: "The Matrix", Year: 1999, Height: 1080, VideoCodec: "x264"},
			},
		},
	}
	health := fakeHealth{}
	cfg := testCfg()
	svc := New(idx, health, nil, cfg, Options{
		Logger: logger,
		Now:    func() time.Time { return time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC) },
	})

	title := &core.Title{
		Key:   42,
		Type:  core.MediaMovie,
		Title: "The Matrix",
		Year:  1999,
		IDs:   core.IDs{IMDB: "tt0133093"},
	}

	// 1. Live search resolution with one rejected candidate and one winner.
	res, err := svc.Resolve(context.Background(), core.ResolveRequest{
		Title: title,
		Client: core.ClientCaps{
			MaxHeight: 1080,
		},
	})
	if err != nil {
		t.Fatalf("Resolve failed: %v", err)
	}
	if res.Release.ID != "rel-winner" {
		t.Fatalf("expected rel-winner, got %s", res.Release.ID)
	}

	// 2. Fast-path pre-validated release hit.
	svc.SetValidatedLibrary(&fakeValidatedLib{
		ready: aiolib.ValidatedRelease{
			ReleaseID:    "rel-fast",
			ReleaseTitle: "The.Matrix.1999.1080p.BluRay.x264-FAST",
			Indexer:      "idx",
			NZBBlobKey:   "blob-1",
			SizeBytes:    10 << 30,
		},
		nzb: []byte("<nzb/>"),
	})
	fastRes, err := svc.Resolve(context.Background(), core.ResolveRequest{
		Title: title,
		Client: core.ClientCaps{
			MaxHeight: 1080,
		},
	})
	if err != nil {
		t.Fatalf("fast-path Resolve failed: %v", err)
	}
	if fastRes.Release.ID != "rel-fast" {
		t.Fatalf("expected rel-fast, got %s", fastRes.Release.ID)
	}

	var sawStart, sawEnd, sawFastPath bool
	for _, rec := range *records {
		switch rec.msg {
		case "resolver: resolve start":
			sawStart = true
			if rec.attrs["title_key"] != core.RatingKey(42) {
				t.Errorf("unexpected title_key in resolve start: %v", rec.attrs["title_key"])
			}
		case "resolver: resolve end":
			sawEnd = true
			if rec.attrs["title_key"] != core.RatingKey(42) {
				t.Errorf("unexpected title_key in resolve end: %v", rec.attrs["title_key"])
			}
			if rec.attrs["chosen"] != "rel-winner" {
				t.Errorf("expected chosen=rel-winner, got %v", rec.attrs["chosen"])
			}
			if _, ok := rec.attrs["chosen_score"]; !ok {
				t.Error("expected chosen_score in resolve end")
			}
			if rec.attrs["candidates_total"] != int64(2) {
				t.Errorf("expected candidates_total=2, got %v", rec.attrs["candidates_total"])
			}
			if rec.attrs["candidates_rejected"] != int64(1) {
				t.Errorf("expected candidates_rejected=1, got %v", rec.attrs["candidates_rejected"])
			}
			if _, ok := rec.attrs["rejection_summary"]; !ok {
				t.Error("expected rejection_summary in resolve end")
			}
		case "resolver: fast-path pre-validated hit":
			sawFastPath = true
			if rec.attrs["release"] != "rel-fast" {
				t.Errorf("expected release=rel-fast, got %v", rec.attrs["release"])
			}
		}
	}
	if !sawStart {
		t.Error("expected 'resolver: resolve start' debug log")
	}
	if !sawEnd {
		t.Error("expected 'resolver: resolve end' debug log")
	}
	if !sawFastPath {
		t.Error("expected 'resolver: fast-path pre-validated hit' debug log")
	}
}
