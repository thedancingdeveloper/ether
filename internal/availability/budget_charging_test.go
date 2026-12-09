package availability

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A background request whose pacing wait is abandoned was never sent, so
// every allowance it was admitted against goes back.
func TestAbandonedPacingRefundsAllowances(t *testing.T) {
	x := setup(t)
	x.s.d.Pace = time.Hour
	ctx := x.s.budgetContext(t.Context(), titleSearch)
	if err := core.SpendBackground(ctx, "hit", "f", 1); err != nil {
		t.Fatal(err)
	}
	waiting, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := core.SpendBackground(waiting, "hit", "f", 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second request in the same pacing slot = %v, want its wait abandoned", err)
	}
	for _, bucket := range []string{indexerBucket("f"), "feedRequests"} {
		if got := x.s.used(t.Context(), bucket); got != 1 {
			t.Errorf("%s used %d, want 1 (only the request that went out)", bucket, got)
		}
	}
}

// A unit a client admitted but never sent (core.SettleBackground) goes back
// to the same allowances.
func TestSettledHitIsRefunded(t *testing.T) {
	x := setup(t)
	ctx := x.s.budgetContext(t.Context(), titleSearch)
	for range 2 {
		if err := core.SpendBackground(ctx, "hit", "f", 1); err != nil {
			t.Fatal(err)
		}
	}
	core.SettleBackground(ctx, "hit", "f", 1, 0)
	for _, bucket := range []string{indexerBucket("f"), "feedRequests"} {
		if got := x.s.used(t.Context(), bucket); got != 1 {
			t.Errorf("%s used %d, want 1", bucket, got)
		}
	}
}

// When one indexer refuses for quota, a title search still asks the next.
func TestProbeMovesPastIndexerOutOfQuota(t *testing.T) {
	// Either source may come first in the probe's rotation; whichever is
	// out of quota, the other one answers in the same attempt.
	for _, out := range []string{"a", "b"} {
		t.Run(out+" out of quota", func(t *testing.T) {
			x, _, _ := probeFixture(t, 0)
			x.f.sources = []core.ReleaseFeed{
				{ID: "a", Name: "A", Generation: "g", Supported: true},
				{ID: "b", Name: "B", Generation: "g", Supported: true},
			}
			asked := map[string]int{}
			x.s.d.Search = func(ctx context.Context, _ core.SearchRequest) ([]core.Release, error) {
				for _, id := range []string{"a", "b"} {
					if core.IndexerSkipped(ctx, id) {
						continue
					}
					asked[id]++
					if id == out {
						return nil, core.ErrBudgetExhausted
					}
				}
				return nil, nil
			}
			x.cycleFor(t, time.Minute)
			other := "b"
			if out == "b" {
				other = "a"
			}
			if asked[other] != 1 {
				t.Fatalf("asked %v: the indexer with quota was not searched exactly once", asked)
			}
			row, err := x.s.titleCheck(t.Context(), core.MovieKey(1))
			if err != nil || !row.next.IsZero() {
				t.Fatalf("first look not settled by the indexer with quota: %+v %v", row, err)
			}
		})
	}
}

// A title check deferred because every source was out of quota waits for
// the next day, and wakes early when an indexer's limit changes.
func TestQuotaDeferredCheckWakesOnLimitChangeOrNextDay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change bool
	}{{"limit change", true}, {"next day", false}} {
		t.Run(tc.name, func(t *testing.T) {
			x, searches, answer := probeFixture(t, 0)
			*answer = core.ErrBudgetExhausted
			x.cycleFor(t, time.Minute)
			first := *searches
			row, err := x.s.titleCheck(t.Context(), core.MovieKey(1))
			if err != nil || first == 0 {
				t.Fatalf("first look: searches=%d %v", first, err)
			}
			tomorrow := x.now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
			if row.next.Before(tomorrow) {
				t.Fatalf("quota-deferred check due %v, want tomorrow", row.next)
			}
			*answer = nil
			x.cycleFor(t, 10*time.Minute)
			if *searches != first {
				t.Fatal("quota-deferred check retried before anything changed")
			}
			if tc.change {
				x.f.sources[0].DailyLimit = 500
				x.cycleFor(t, time.Minute)
			} else {
				x.now = row.next
				x.cycleFor(t, time.Minute)
			}
			if *searches <= first {
				t.Fatal("quota-deferred check did not wake")
			}
		})
	}
}
