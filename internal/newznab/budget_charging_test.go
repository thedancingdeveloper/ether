package newznab

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// countingBudget is a caller's background budget that records its net
// charge and can refuse.
type countingBudget struct {
	net    atomic.Int64
	calls  atomic.Int64
	refuse atomic.Bool
}

func (b *countingBudget) ctx(parent context.Context) context.Context {
	return core.WithQuotaBudget(parent, func(_ context.Context, _, _ string, n int64) error {
		b.calls.Add(1)
		if n > 0 && b.refuse.Load() {
			return core.ErrBudgetExhausted
		}
		b.net.Add(n)
		return nil
	})
}

func chargeClient(t *testing.T, cfg config.Indexer) *Client {
	t.Helper()
	now := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	return New(cfg, store.OpenTest(t), Options{Now: func() time.Time { return now }})
}

// A request the indexer's own daily counter refuses never reaches the
// caller's budget, so the caller is not charged for it.
func TestLocalLimitRefusalDoesNotChargeCaller(t *testing.T) {
	cfg := testConfig("http://indexer.invalid")
	cfg.DailyLimit = 100
	c := chargeClient(t, cfg)
	ctx := t.Context()
	// Foreground work has used the whole background ceiling (80 of 100 with
	// the default 20% foreground reserve).
	if _, err := c.db.ExecContext(ctx, `INSERT INTO newznab_budget(indexer_id, day, hits) VALUES (?,?,80)`, c.indexerID(), c.today()); err != nil {
		t.Fatal(err)
	}
	var b countingBudget
	if err := c.reserve(b.ctx(ctx), "hit"); !errors.Is(err, core.ErrBudgetExhausted) {
		t.Fatalf("reserve over the background ceiling = %v, want budget exhausted", err)
	}
	if b.calls.Load() != 0 || b.net.Load() != 0 {
		t.Fatalf("caller budget charged for a locally refused request: calls=%d net=%d", b.calls.Load(), b.net.Load())
	}
	if hits, _, _ := c.counts(ctx); hits != 80 {
		t.Fatalf("hits = %d, want 80", hits)
	}
}

// When the caller's budget refuses, the indexer's counter it had just
// taken goes back: the day's count is unchanged.
func TestCallerRefusalLeavesDailyCountUnchanged(t *testing.T) {
	for _, db := range []bool{true, false} {
		t.Run(fmt.Sprintf("db=%v", db), func(t *testing.T) {
			cfg := testConfig("http://indexer.invalid")
			cfg.DailyLimit = 100
			c := chargeClient(t, cfg)
			if !db {
				c.db = nil
			}
			var b countingBudget
			b.refuse.Store(true)
			for _, kind := range []string{"hit", "grab"} {
				if err := c.reserve(b.ctx(t.Context()), kind); !errors.Is(err, core.ErrBudgetExhausted) {
					t.Fatalf("%s: %v, want budget exhausted", kind, err)
				}
			}
			if hits, grabs, _ := c.counts(t.Context()); hits != 0 || grabs != 0 {
				t.Fatalf("refused requests counted: hits=%d grabs=%d", hits, grabs)
			}
		})
	}
}

// A reserved request the pacer or host slot refuses before anything is
// sent gives its unit back to the indexer's day and to the caller.
func TestUnsentRequestIsRefunded(t *testing.T) {
	cfg := testConfig("http://indexer.invalid")
	cfg.DailyLimit = 100
	c := chargeClient(t, cfg)
	var b countingBudget
	ctx := core.WithIndexerPurpose(b.ctx(t.Context()), core.IndexerPurposeFeed)
	if err := c.reserve(ctx, "hit"); err != nil {
		t.Fatal(err)
	}
	if err := c.reserve(ctx, "hit"); err != nil {
		t.Fatal(err)
	}
	refused := fmt.Errorf("%w: %w", errNotSent, core.ErrIndexerHostBusy)
	if err := c.refundUnsent(ctx, "hit", refused); !errors.Is(err, core.ErrIndexerHostBusy) {
		t.Fatalf("refundUnsent changed the error: %v", err)
	}
	// Any other failure happened after the request went out: it stays charged.
	_ = c.refundUnsent(ctx, "hit", errors.New("connection reset"))
	if hits, _, _ := c.counts(ctx); hits != 1 {
		t.Fatalf("hits = %d, want 1 after one unsent request", hits)
	}
	var feedHits int
	if err := c.db.QueryRowContext(ctx, `SELECT feed_hits FROM newznab_budget WHERE indexer_id=? AND day=?`, c.indexerID(), c.today()).Scan(&feedHits); err != nil || feedHits != 1 {
		t.Fatalf("feed_hits = %d (%v), want 1", feedHits, err)
	}
	if got := b.net.Load(); got != 1 {
		t.Fatalf("caller net charge = %d, want 1", got)
	}
	var used int
	if err := c.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(hits),0) FROM newznab_usage WHERE indexer_id=? AND day=?`, c.indexerID(), c.today()).Scan(&used); err != nil || used != 1 {
		t.Fatalf("usage breakdown hits = %d (%v), want 1", used, err)
	}
}

// With one indexer out of quota for the day, a search still goes to the
// other one.
func TestSearchSkipsIndexerOutOfQuota(t *testing.T) {
	a, b := newFakeIndexer(t, ""), newFakeIndexer(t, "")
	ca, cb := testConfig(a.server.URL), testConfig(b.server.URL)
	ca.ID, ca.Name, ca.DailyLimit = "a", "A", 1
	cb.ID, cb.Name = "b", "B"
	db := store.OpenTest(t)
	m := NewManager(db, []config.Indexer{ca, cb}, Options{})
	day := time.Now().UTC().Format("2006-01-02")
	if _, err := db.Exec(`INSERT INTO newznab_budget(indexer_id, day, hits) VALUES ('a', ?, 1)`, day); err != nil {
		t.Fatal(err)
	}
	rs, err := m.Search(t.Context(), core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}, Title: "The Signal", Year: 1999})
	if err != nil || len(rs) == 0 {
		t.Fatalf("search with A out of quota: %d results, %v", len(rs), err)
	}
	if a.hitsFor("movie")+a.hitsFor("search") != 0 {
		t.Fatal("indexer A was searched past its daily limit")
	}
	if b.hitsFor("movie")+b.hitsFor("search") == 0 {
		t.Fatal("indexer B was not searched")
	}
}
