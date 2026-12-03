package newznab

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debuggate"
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

func TestSearchDebugLoggingAndNoAPIKeyLeak(t *testing.T) {
	srv := newFakeIndexer(t, "")
	defer srv.server.Close()

	const secretKey = "super-secret-api-key-999"
	handler, records := newCaptureHandler()
	logger := slog.New(handler)
	clk := &fakeClock{t: time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)}

	cl := New(config.Indexer{
		ID:         "idx1",
		Name:       "TestIndexer",
		URL:        srv.server.URL,
		APIKey:     secretKey,
		Enabled:    true,
		DailyLimit: 2,
	}, nil, Options{
		Logger:         logger,
		Now:            clk.now,
		SearchCacheTTL: time.Minute,
	})

	req := core.SearchRequest{
		Type:  core.MediaMovie,
		Title: "The Matrix",
		Year:  1999,
		IDs:   core.IDs{IMDB: "tt0133093"},
	}
	res, err := cl.Search(context.Background(), req)
	if err != nil {
		t.Fatalf("first Search failed: %v", err)
	}
	if len(res) == 0 {
		t.Fatal("expected results from fake indexer")
	}

	// Second call should hit cache.
	if _, err := cl.Search(context.Background(), req); err != nil {
		t.Fatalf("cached Search failed: %v", err)
	}

	// Third call for a different movie should hit DailyLimit=1.
	_, _ = cl.Search(context.Background(), core.SearchRequest{
		Type:  core.MediaMovie,
		Title: "Inception",
		Year:  2010,
		IDs:   core.IDs{IMDB: "tt1375666"},
	})

	var sawRequest, sawCacheHit, sawBudgetSkip bool
	for _, rec := range *records {
		if strings.Contains(rec.msg, secretKey) {
			t.Fatalf("API key leaked in log message: %q", rec.msg)
		}
		for k, v := range rec.attrs {
			if strings.Contains(strings.ToLower(k), "apikey") || strings.Contains(fmt.Sprint(v), secretKey) {
				t.Fatalf("API key or credential attr leaked: %s=%v", k, v)
			}
		}
		switch rec.msg {
		case "newznab search request":
			sawRequest = true
			if rec.attrs["indexer"] != "TestIndexer" {
				t.Errorf("unexpected indexer attr: %v", rec.attrs["indexer"])
			}
			if rec.attrs["t"] != "movie" {
				t.Errorf("unexpected t attr: %v", rec.attrs["t"])
			}
			if rec.attrs["http_status"] != int64(200) {
				t.Errorf("expected http_status 200, got %v", rec.attrs["http_status"])
			}
			if rec.attrs["admitted"] != true || rec.attrs["reserved"] != true {
				t.Errorf("expected admitted=true reserved=true, got %v / %v", rec.attrs["admitted"], rec.attrs["reserved"])
			}
		case "newznab search cache hit":
			sawCacheHit = true
			if rec.attrs["indexer"] != "TestIndexer" {
				t.Errorf("unexpected cache hit indexer: %v", rec.attrs["indexer"])
			}
		case "newznab search skipped":
			if rec.attrs["reason"] == "budget_exhausted" {
				sawBudgetSkip = true
			}
		}
	}
	if !sawRequest {
		t.Error("expected 'newznab search request' debug log")
	}
	if !sawCacheHit {
		t.Error("expected 'newznab search cache hit' debug log")
	}
	if !sawBudgetSkip {
		t.Error("expected 'newznab search skipped' budget_exhausted debug log")
	}
}

// At the configured Info level the app's gate is closed even though the
// logger's own handler (the console buffer) accepts Debug: no debug record may
// be built, then Debug at the configured level must flow again.
func TestSearchDebugLoggingFollowsConfiguredLevelGate(t *testing.T) {
	srv := newFakeIndexer(t, "")
	defer srv.server.Close()
	defer debuggate.Set(nil)

	handler, records := newCaptureHandler()
	clk := &fakeClock{t: time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)}
	cl := New(config.Indexer{ID: "idx1", Name: "TestIndexer", URL: srv.server.URL, APIKey: "k", Enabled: true},
		nil, Options{Logger: slog.New(handler), Now: clk.now, SearchCacheTTL: time.Minute})
	req := core.SearchRequest{Type: core.MediaMovie, Title: "The Matrix", Year: 1999, IDs: core.IDs{IMDB: "tt0133093"}}

	debuggate.Set(func(context.Context) bool { return false })
	if _, err := cl.Search(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if _, err := cl.Search(context.Background(), req); err != nil { // cache hit path
		t.Fatal(err)
	}
	if n := len(*records); n != 0 {
		t.Fatalf("%d debug records built with the configured level at Info: %+v", n, *records)
	}

	debuggate.Set(func(context.Context) bool { return true })
	if _, err := cl.Search(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if len(*records) == 0 {
		t.Fatal("expected debug records once the configured level allows Debug")
	}
}
