package usenet

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func TestStatLimiterStepDownNeedsRepeatedStalls(t *testing.T) {
	now := time.Unix(1000, 0)
	l := &statLimiter{now: func() time.Time { return now }}

	if got := l.noteStall(64); got != 64 {
		t.Fatalf("first stall stepped 64 -> %d", got)
	}
	// A stall outside the window does not combine with the first.
	now = now.Add(statStallWindow + time.Second)
	if got := l.noteStall(64); got != 64 {
		t.Fatalf("stale stall stepped 64 -> %d", got)
	}
	now = now.Add(time.Second)
	if got := l.noteStall(64); got != 16 {
		t.Fatalf("second stall in window: got %d, want 16", got)
	}
	// 16 -> 1 needs three stalls.
	for i := 0; i < statStallsToSequential-1; i++ {
		if got := l.noteStall(16); got != 16 {
			t.Fatalf("stall %d at 16 stepped to %d", i+1, got)
		}
	}
	if got := l.noteStall(16); got != 1 {
		t.Fatalf("threshold stall at 16: got %d, want 1", got)
	}
}

func TestStatLimiterRecoversAfterCooldown(t *testing.T) {
	now := time.Unix(1000, 0)
	l := &statLimiter{now: func() time.Time { return now }}
	l.noteStall(16)
	l.noteStall(16)
	if got := l.noteStall(16); got != 1 {
		t.Fatalf("setup: got %d, want 1", got)
	}
	if got := l.recover(1); got != 1 {
		t.Fatalf("recovered before cooldown: %d", got)
	}
	now = now.Add(statRecoveryCooldown)
	if got := l.recover(1); got != 16 {
		t.Fatalf("after cooldown: got %d, want 16", got)
	}
	// A stall during the probe drops straight back.
	if got := l.noteStall(16); got != 1 {
		t.Fatalf("stall during probe: got %d, want 1", got)
	}
	now = now.Add(statRecoveryCooldown)
	if got := l.recover(1); got != 16 {
		t.Fatalf("second probe: got %d, want 16", got)
	}
	l.noteClean(16)
	now = now.Add(statRecoveryCooldown)
	if got := l.recover(16); got != defaultStatPipelineLimit {
		t.Fatalf("16 -> %d, want %d", got, defaultStatPipelineLimit)
	}
	if got := l.recover(defaultStatPipelineLimit); got != defaultStatPipelineLimit {
		t.Fatalf("full limit changed to %d", got)
	}
}

func TestStatManyRecoversPipelineLimitAfterCooldown(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, 8)
	for i := range ids {
		ids[i] = fmt.Sprintf("rec-%02d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{MinIdle: -1})
	p := f.pools[0]
	now := time.Unix(1000, 0)
	p.statLimiter.now = func() time.Time { return now }
	p.statPipeLimit.Store(1)
	p.statLimiter.changedAt = now

	if _, err := p.statMany(context.Background(), ids); err != nil {
		t.Fatal(err)
	}
	if got := p.statPipeLimit.Load(); got != 1 {
		t.Fatalf("limit changed before cooldown: %d", got)
	}
	now = now.Add(statRecoveryCooldown)
	if _, err := p.statMany(context.Background(), ids); err != nil {
		t.Fatal(err)
	}
	if got := p.statPipeLimit.Load(); got != 16 {
		t.Fatalf("limit after cooldown = %d, want 16", got)
	}
}

func TestStatSequentialHoldsOneConnectionForChunk(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, 25)
	for i := range ids {
		ids[i] = fmt.Sprintf("seq-%02d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 2)}, Options{MinIdle: -1})
	p := f.pools[0]
	p.statPipeLimit.Store(1)
	got, err := p.statMany(context.Background(), ids)
	if err != nil || len(got) != len(ids) {
		t.Fatalf("statMany = (%d, %v)", len(got), err)
	}
	if batches := p.statBatches.Load(); batches != 1 {
		t.Fatalf("sequential chunk used %d connection holds, want 1", batches)
	}
}

func TestStatSequentialStopsOnCancel(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, 25)
	for i := range ids {
		ids[i] = fmt.Sprintf("can-%02d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{MinIdle: -1})
	p := f.pools[0]
	p.statPipeLimit.Store(1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stats atomic.Int32
	s.SetFault(func(cmd, _ string) nntptest.Fault {
		if cmd == "STAT" && stats.Add(1) == 3 {
			cancel()
		}
		return nntptest.Fault{}
	})
	_, err := p.statMany(ctx, ids)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("statMany err = %v, want context.Canceled", err)
	}
	if n := stats.Load(); n > 5 {
		t.Fatalf("%d STATs sent after cancellation, want it to stop promptly", n)
	}
}

func TestPrefetchStatFanoutCapped(t *testing.T) {
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, 200)
	for i := range ids {
		ids[i] = fmt.Sprintf("fan-%03d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 20)}, Options{MinIdle: -1})
	f.pools[0].statPipeLimit.Store(1) // worst case: every ID is its own useful worker
	bgCtx := core.WithBackgroundBudget(context.Background(), func(context.Context, string, string, int64) error { return nil })
	got, err := f.StatMany(bgCtx, ids)
	if err != nil || len(got) != len(ids) {
		t.Fatalf("StatMany = (%d, %v)", len(got), err)
	}
	if peak := s.Stats().MaxActive; peak > prefetchStatFanout {
		t.Fatalf("peak STAT connections = %d, want <= %d", peak, prefetchStatFanout)
	}
}
