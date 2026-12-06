package newznab

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func chargeTestServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("t") == "caps" {
			fmt.Fprint(w, `<caps/>`)
			return
		}
		calls.Add(1)
		fmt.Fprint(w, `<rss version="2.0"><channel><item><title>Film.2020.1080p.WEB-DL.x264</title><guid>one</guid></item></channel></rss>`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// The call charge fires once per admitted network call: a repeat served from
// the search cache is free, and a refused charge stops the call before the
// network.
func TestCallChargeOnlyForUncachedCalls(t *testing.T) {
	var calls, charged atomic.Int32
	srv := chargeTestServer(t, &calls)
	cfg := testConfig(srv.URL)
	cfg.DailyLimit = 100
	cfg.MovieCategories = []int{2040}
	c := New(cfg, store.OpenTest(t), Options{})
	ctx := core.WithCallCharge(core.WithBackgroundAnalysis(t.Context()), func(_ context.Context, kind, source string) error {
		if kind != "hit" || source != cfg.ID {
			t.Errorf("charge kind=%q source=%q", kind, source)
		}
		charged.Add(1)
		return nil
	})
	req := core.SearchRequest{Type: core.TypeMovie, Title: "Film", Year: 2020}
	if _, err := c.Search(ctx, req); err != nil {
		t.Fatal(err)
	}
	first := charged.Load()
	if first < 1 || calls.Load() < 1 {
		t.Fatalf("uncached search charged %d, network calls %d", first, calls.Load())
	}
	if _, err := c.Search(ctx, req); err != nil {
		t.Fatal(err)
	}
	if charged.Load() != first {
		t.Fatalf("cache hit charged: %d -> %d", first, charged.Load())
	}

	// A refusing charge keeps a different, uncached query off the network.
	netBefore := calls.Load()
	refuse := core.WithCallCharge(t.Context(), func(context.Context, string, string) error { return core.ErrBudgetExhausted })
	_, err := c.Search(refuse, core.SearchRequest{Type: core.TypeMovie, Title: "Another Film", Year: 2021})
	if !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("refused charge: err=%v", err)
	}
	if calls.Load() != netBefore {
		t.Fatal("refused charge still reached the network")
	}
}

// A paused indexer refuses locally before any charge.
func TestCallChargeSkippedWhilePaused(t *testing.T) {
	var calls, charged atomic.Int32
	srv := chargeTestServer(t, &calls)
	cfg := testConfig(srv.URL)
	cfg.DailyLimit = 100
	cfg.MovieCategories = []int{2040}
	c := New(cfg, store.OpenTest(t), Options{})
	if err := c.recordRateLimit(t.Context(), "3600", errors.New("429")); err == nil {
		t.Fatal("rate limit should surface an error")
	}
	ctx := core.WithCallCharge(t.Context(), func(context.Context, string, string) error {
		charged.Add(1)
		return nil
	})
	_, err := c.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "Film", Year: 2020})
	if !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("paused search err=%v", err)
	}
	if charged.Load() != 0 || calls.Load() != 0 {
		t.Fatalf("paused search charged %d, network calls %d", charged.Load(), calls.Load())
	}
}

// The call charge is not a background check: it must not switch on the
// background/speculative search policy or the warm-up share.
func TestCallChargeIsNotABackgroundCheck(t *testing.T) {
	ctx := core.WithCallCharge(t.Context(), func(context.Context, string, string) error { return nil })
	if core.IsBackgroundCheck(ctx) || core.SpeculativeIndexerWork(ctx) {
		t.Fatal("a call charge must not mark work as background or speculative")
	}
	if got := usagePurpose(core.WithBackgroundAnalysis(ctx)); got == core.IndexerPurposeWarmup {
		t.Fatal("queue context must not be budgeted as warm-up")
	}
	cfg := config.Indexer{ID: "idx1", Name: "Fake", URL: "http://127.0.0.1", Enabled: true, DailyLimit: 10}
	c := New(cfg, nil, Options{})
	if err := c.speculativeRoom(core.WithBackgroundAnalysis(ctx), "hit"); err != nil {
		t.Fatalf("speculativeRoom: %v", err)
	}
}

// reserveChargeCase exercises reserve directly against a mem (nil store) or
// database-backed client.
func reserveChargeCase(t *testing.T, db bool) {
	t.Helper()
	cfg := config.Indexer{ID: "idx1", Name: "Fake", URL: "http://127.0.0.1", Enabled: true, DailyLimit: 2}
	var c *Client
	if db {
		c = New(cfg, store.OpenTest(t), Options{})
	} else {
		c = New(cfg, nil, Options{})
	}
	var charged atomic.Int32
	count := func(context.Context, string, string) error { charged.Add(1); return nil }
	ctx := core.WithCallCharge(t.Context(), count)

	for i := 0; i < 2; i++ {
		if err := c.reserve(ctx, "hit"); err != nil {
			t.Fatalf("reserve %d: %v", i, err)
		}
	}
	if charged.Load() != 2 {
		t.Fatalf("admitted calls charged %d, want 2", charged.Load())
	}
	// The daily limit refuses locally: no charge.
	if err := c.reserve(ctx, "hit"); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("over-limit reserve err=%v", err)
	}
	if charged.Load() != 2 {
		t.Fatalf("refused call charged: %d", charged.Load())
	}

	// A refusing charge leaves newznab's own counter untouched.
	cfg.DailyLimit = 10
	c.UpdateConfig(cfg)
	hitsBefore, _, err := c.counts(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	refuse := core.WithCallCharge(t.Context(), func(context.Context, string, string) error { return core.ErrBudgetExhausted })
	if err := c.reserve(refuse, "hit"); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("refused charge err=%v", err)
	}
	if hits, _, err := c.counts(t.Context()); err != nil || hits != hitsBefore {
		t.Fatalf("hits after refused charge = %d (err %v), want %d", hits, err, hitsBefore)
	}
}

func TestReserveChargesOnlyAdmittedCallsMem(t *testing.T) { reserveChargeCase(t, false) }
func TestReserveChargesOnlyAdmittedCallsDB(t *testing.T)  { reserveChargeCase(t, true) }
