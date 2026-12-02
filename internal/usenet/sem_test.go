package usenet

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// acquireAsync starts an Acquire and returns a channel that receives its
// result.
func acquireAsync(s *prioSem, ctx context.Context, p core.Priority) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- s.Acquire(ctx, p) }()
	return ch
}

func waitQueued(t *testing.T, s *prioSem, p core.Priority, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for s.stats().Waiting[p] != n {
		if time.Now().After(deadline) {
			t.Fatalf("waiting[%d] = %d, want %d", p, s.stats().Waiting[p], n)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestSemPriorityOrder(t *testing.T) {
	s := newPrioSem(1, 1)
	ctx := context.Background()
	if err := s.Acquire(ctx, core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	pre := acquireAsync(s, ctx, core.PriorityPrefetch)
	waitQueued(t, s, core.PriorityPrefetch, 1)
	ra := acquireAsync(s, ctx, core.PriorityReadahead)
	waitQueued(t, s, core.PriorityReadahead, 1)
	live := acquireAsync(s, ctx, core.PriorityLive)
	waitQueued(t, s, core.PriorityLive, 1)

	s.Release(core.PriorityLive)
	if err := <-live; err != nil {
		t.Fatal(err)
	}
	select {
	case <-ra:
		t.Fatal("readahead granted while slot held")
	case <-pre:
		t.Fatal("prefetch granted while slot held")
	default:
	}
	s.Release(core.PriorityLive)
	if err := <-ra; err != nil {
		t.Fatal(err)
	}
	s.Release(core.PriorityReadahead)
	if err := <-pre; err != nil {
		t.Fatal(err)
	}
	s.Release(core.PriorityPrefetch)
	if st := s.stats(); st.InUse != 0 {
		t.Fatalf("in use %d", st.InUse)
	}
}

func TestSemPrefetchCap(t *testing.T) {
	s := newPrioSem(4, 1)
	ctx := context.Background()
	if !s.TryAcquire(core.PriorityPrefetch) {
		t.Fatal("first prefetch should succeed")
	}
	if s.TryAcquire(core.PriorityPrefetch) {
		t.Fatal("prefetch above its cap")
	}
	// Live and readahead can still use the rest.
	for i := 0; i < 3; i++ {
		if !s.TryAcquire(core.PriorityLive) {
			t.Fatal("live should fit")
		}
	}
	if s.TryAcquire(core.PriorityLive) {
		t.Fatal("over capacity")
	}
	pre := acquireAsync(s, ctx, core.PriorityPrefetch)
	waitQueued(t, s, core.PriorityPrefetch, 1)
	// Freeing a live slot must not admit a second prefetch.
	s.Release(core.PriorityLive)
	select {
	case <-pre:
		t.Fatal("second prefetch admitted")
	case <-time.After(20 * time.Millisecond):
	}
	s.Release(core.PriorityPrefetch)
	if err := <-pre; err != nil {
		t.Fatal(err)
	}
}

func TestSemPrefetchYieldsToWaitingLive(t *testing.T) {
	s := newPrioSem(2, 2)
	ctx := context.Background()
	first := s.TryAcquire(core.PriorityPrefetch)
	if !first || !s.TryAcquire(core.PriorityPrefetch) {
		t.Fatal("prefetch should take both slots")
	}
	live := acquireAsync(s, ctx, core.PriorityLive)
	waitQueued(t, s, core.PriorityLive, 1)
	pre := acquireAsync(s, ctx, core.PriorityPrefetch)
	waitQueued(t, s, core.PriorityPrefetch, 1)
	if s.TryAcquire(core.PriorityPrefetch) {
		t.Fatal("TryAcquire jumped the queue")
	}
	s.Release(core.PriorityPrefetch)
	if err := <-live; err != nil {
		t.Fatal(err)
	}
	select {
	case <-pre:
		t.Fatal("prefetch should still wait")
	default:
	}
	s.Release(core.PriorityPrefetch)
	if err := <-pre; err != nil {
		t.Fatal(err)
	}
}

func TestSemCancelReleases(t *testing.T) {
	s := newPrioSem(1, 1)
	if err := s.Acquire(context.Background(), core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ch := acquireAsync(s, ctx, core.PriorityLive)
	waitQueued(t, s, core.PriorityLive, 1)
	cancel()
	if err := <-ch; !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if st := s.stats(); st.Waiting[core.PriorityLive] != 0 || st.InUse != 1 {
		t.Fatalf("stats %+v", st)
	}
	s.Release(core.PriorityLive)
	if !s.TryAcquire(core.PriorityLive) {
		t.Fatal("slot leaked")
	}
	// Already-cancelled context with a free slot still gets the slot
	// (the fast path), but with no free slot fails immediately.
	if err := s.Acquire(ctx, core.PriorityLive); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
}

func TestSemCancelUnblocksPrefetchBehind(t *testing.T) {
	// A cancelled live waiter must not leave a prefetch waiter stranded.
	s := newPrioSem(2, 1)
	first := s.TryAcquire(core.PriorityLive)
	if !first || !s.TryAcquire(core.PriorityLive) {
		t.Fatal("setup")
	}
	ctx, cancel := context.WithCancel(context.Background())
	live := acquireAsync(s, ctx, core.PriorityLive)
	waitQueued(t, s, core.PriorityLive, 1)
	pre := acquireAsync(s, context.Background(), core.PriorityPrefetch)
	waitQueued(t, s, core.PriorityPrefetch, 1)
	cancel()
	<-live
	s.Release(core.PriorityLive)
	select {
	case err := <-pre:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("prefetch stranded")
	}
}

func TestSemClose(t *testing.T) {
	s := newPrioSem(1, 1)
	_ = s.Acquire(context.Background(), core.PriorityLive)
	ch := acquireAsync(s, context.Background(), core.PriorityReadahead)
	waitQueued(t, s, core.PriorityReadahead, 1)
	s.Close()
	if err := <-ch; !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("err = %v", err)
	}
	if err := s.Acquire(context.Background(), core.PriorityLive); !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("err = %v", err)
	}
	s.Release(core.PriorityLive) // holders may still release
}

func TestSemStress(t *testing.T) {
	s := newPrioSem(3, 1)
	var mu sync.Mutex
	inUse, prefetching, maxIn, maxPre := 0, 0, 0, 0
	var wg sync.WaitGroup
	for i := 0; i < 60; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p := core.Priority(i % 3)
			ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i%7)*time.Millisecond+time.Millisecond)
			defer cancel()
			if i%5 == 0 {
				ctx = context.Background()
			}
			if err := s.Acquire(ctx, p); err != nil {
				return
			}
			mu.Lock()
			inUse++
			if p == core.PriorityPrefetch {
				prefetching++
			}
			maxIn, maxPre = max(maxIn, inUse), max(maxPre, prefetching)
			mu.Unlock()
			time.Sleep(time.Millisecond)
			mu.Lock()
			inUse--
			if p == core.PriorityPrefetch {
				prefetching--
			}
			mu.Unlock()
			s.Release(p)
		}(i)
	}
	wg.Wait()
	if maxIn > 3 || maxPre > 1 {
		t.Fatalf("max in use %d, max prefetch %d", maxIn, maxPre)
	}
	if st := s.stats(); st.InUse != 0 || st.Waiting != [3]int{} {
		t.Fatalf("leak: %+v", st)
	}
}

func TestSemReservedLiveCombinedBackgroundAndResize(t *testing.T) {
	s := newPrioSem(4, 4)
	s.reserveLive = true
	if !s.TryAcquire(core.PriorityPrefetch) || !s.TryAcquire(core.PriorityReadahead) || !s.TryAcquire(core.PriorityReadahead) {
		t.Fatal("background capacity unavailable")
	}
	if s.TryAcquire(core.PriorityReadahead) || s.TryAcquire(core.PriorityPrefetch) {
		t.Fatal("background consumed live reservation")
	}
	if !s.TryAcquire(core.PriorityLive) {
		t.Fatal("live reservation unavailable")
	}
	s.setSize(2, 1)
	s.Release(core.PriorityReadahead)
	s.Release(core.PriorityReadahead)
	if s.TryAcquire(core.PriorityReadahead) {
		t.Fatal("shrink ignored combined background limit")
	}
	s.Release(core.PriorityLive)
	if !s.TryAcquire(core.PriorityLive) {
		t.Fatal("shrink lost reserved slot")
	}
	s.Release(core.PriorityLive)
	s.Release(core.PriorityPrefetch)
	s.setSize(1, 1)
	if !s.TryAcquire(core.PriorityReadahead) {
		t.Fatal("single connection cannot make progress")
	}
	queued := acquireAsync(s, context.Background(), core.PriorityReadahead)
	waitQueued(t, s, core.PriorityReadahead, 1)
	s.setSize(3, 1)
	if err := <-queued; err != nil {
		t.Fatal(err)
	}
	if !s.TryAcquire(core.PriorityLive) {
		t.Fatal("growth failed to retain reservation")
	}
	s.Release(core.PriorityLive)
	s.Release(core.PriorityReadahead)
	s.Release(core.PriorityReadahead)
}

func TestPrioSemAvailableDoesNotMutateState(t *testing.T) {
	type semSnapshot struct {
		inUse, nonLive, prefetching int
		waiting                     [numPriorities]int
		closed                      bool
	}
	snapshot := func(s *prioSem) semSnapshot {
		s.mu.Lock()
		defer s.mu.Unlock()
		snap := semSnapshot{inUse: s.inUse, nonLive: s.nonLive, prefetching: s.prefetching, closed: s.closed}
		for p := range s.waiters {
			snap.waiting[p] = s.waiters[p].Len()
		}
		return snap
	}
	checkUntil := func(t *testing.T, s *prioSem, prio core.Priority, until time.Time, want int) {
		t.Helper()
		before := snapshot(s)
		if got := s.available(prio, until); got != want {
			t.Fatalf("available(%d) = %d, want %d", prio, got, want)
		}
		if after := snapshot(s); after != before {
			t.Fatalf("available(%d) mutated state: before %+v, after %+v", prio, before, after)
		}
	}
	check := func(t *testing.T, s *prioSem, prio core.Priority, want int) {
		t.Helper()
		checkUntil(t, s, prio, time.Time{}, want)
	}

	s := newPrioSem(4, 1)
	s.reserveLive = true
	if !s.TryAcquire(core.PriorityLive) || !s.TryAcquire(core.PriorityPrefetch) {
		t.Fatal("setup acquires should succeed")
	}
	// inUse=2, nonLive=1, prefetching=1 (at its cap).
	check(t, s, core.PriorityLive, 2)
	check(t, s, core.PriorityReadahead, 2)
	check(t, s, core.PriorityPrefetch, 0)
	s.Release(core.PriorityPrefetch)
	s.Release(core.PriorityLive)

	// Prefetch with grantable slots: probes take and untake prefetch slots.
	s = newPrioSem(4, 2)
	check(t, s, core.PriorityPrefetch, 2)

	// Burst: readahead may borrow the reserved live slot only until a
	// future deadline; with a zero deadline it may not.
	s = newPrioSem(2, 1)
	s.reserveLive = true
	if !s.TryAcquire(core.PriorityReadahead) {
		t.Fatal("setup readahead acquire should succeed")
	}
	checkUntil(t, s, core.PriorityReadahead, time.Time{}, 0)
	checkUntil(t, s, core.PriorityReadahead, time.Now().Add(time.Minute), 1)
	s.Release(core.PriorityReadahead)

	// mustQueue isolated: a free slot exists, but a queued readahead waiter
	// blocks readahead/prefetch probes; live (more urgent) is unaffected.
	s = newPrioSem(2, 1)
	s.reserveLive = true
	if !s.TryAcquire(core.PriorityReadahead) {
		t.Fatal("setup readahead acquire should succeed")
	}
	queuedRA := acquireAsync(s, context.Background(), core.PriorityReadahead)
	waitQueued(t, s, core.PriorityReadahead, 1)
	s.mu.Lock()
	s.reserveLive = false // direct, no dispatch: the waiter stays queued
	s.mu.Unlock()
	check(t, s, core.PriorityReadahead, 0)
	check(t, s, core.PriorityPrefetch, 0)
	check(t, s, core.PriorityLive, 1)
	s.Close()
	if err := <-queuedRA; !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("queued readahead err = %v, want ErrPoolClosed", err)
	}
	s.Release(core.PriorityReadahead)

	// mustQueue: a queued waiter makes every priority report 0, and the
	// probe must not disturb the waiter or the counters.
	s = newPrioSem(1, 1)
	if err := s.Acquire(context.Background(), core.PriorityLive); err != nil {
		t.Fatal(err)
	}
	queued := acquireAsync(s, context.Background(), core.PriorityReadahead)
	waitQueued(t, s, core.PriorityReadahead, 1)
	for _, prio := range []core.Priority{core.PriorityLive, core.PriorityReadahead, core.PriorityPrefetch} {
		check(t, s, prio, 0)
	}

	// Closed: still 0 and still no mutation.
	s.Close()
	if err := <-queued; !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("queued waiter err = %v, want ErrPoolClosed", err)
	}
	for _, prio := range []core.Priority{core.PriorityLive, core.PriorityReadahead, core.PriorityPrefetch} {
		check(t, s, prio, 0)
	}
	s.Release(core.PriorityLive) // holders may still release
}

func TestSemDynamicIdlePrefetch(t *testing.T) {
	// Pool size 20, 25% active cap = 5. When idle, ~85% = 17 (leaving 3-slot
	// instant-start reserve for playback).
	s := newPrioSem(20, prefetchSlots(20, DefaultPrefetchFraction))
	s.reserveLive = true
	s.idlePrefetch = true
	ctx := context.Background()

	if st := s.stats(); st.PrefetchMax != 17 {
		t.Fatalf("idle PrefetchMax = %d, want 17", st.PrefetchMax)
	}

	// Acquire 17 prefetch slots while idle; 18th must be rejected to keep the
	// 3-slot instant-start reserve.
	for i := range 17 {
		if !s.TryAcquire(core.PriorityPrefetch) {
			t.Fatalf("idle prefetch %d should succeed", i+1)
		}
	}
	if s.TryAcquire(core.PriorityPrefetch) {
		t.Fatal("idle prefetch exceeded 17-slot ceiling")
	}

	// Instant-start reserve: PriorityLive acquires immediately with zero wait,
	// and PrefetchMax immediately pares back to 5 (25%).
	if !s.TryAcquire(core.PriorityLive) {
		t.Fatal("live should acquire from instant-start reserve immediately")
	}
	if st := s.stats(); st.PrefetchMax != 5 {
		t.Fatalf("playback-active PrefetchMax = %d, want 5", st.PrefetchMax)
	}
	if s.TryAcquire(core.PriorityPrefetch) {
		t.Fatal("prefetch should be blocked while playback is active and prefetching > 5")
	}

	// Release 13 prefetch slots so prefetching=4 (< 5); prefetch can take 1 more
	// up to 5, then stops again.
	for range 13 {
		s.Release(core.PriorityPrefetch)
	}
	if !s.TryAcquire(core.PriorityPrefetch) {
		t.Fatal("prefetch below 25% cap should succeed")
	}
	if s.TryAcquire(core.PriorityPrefetch) {
		t.Fatal("prefetch above 25% cap while live active")
	}

	// Releasing the live slot restores the idle 17-slot ceiling and wakes
	// queued prefetch waiters.
	var waiters []<-chan error
	for range 2 {
		waiters = append(waiters, acquireAsync(s, ctx, core.PriorityPrefetch))
	}
	waitQueued(t, s, core.PriorityPrefetch, 2)

	s.Release(core.PriorityLive)
	if st := s.stats(); st.PrefetchMax != 17 {
		t.Fatalf("restored idle PrefetchMax = %d, want 17", st.PrefetchMax)
	}
	for i, w := range waiters {
		if err := <-w; err != nil {
			t.Fatalf("waiter %d err: %v", i, err)
		}
	}
	for range 7 {
		s.Release(core.PriorityPrefetch)
	}

	// A waiting PriorityLive request (when all slots are full) also immediately
	// pares PrefetchMax back to 5 and is dispatched ahead of prefetch waiters.
	for range 17 {
		if !s.TryAcquire(core.PriorityPrefetch) {
			t.Fatal("refill idle prefetch")
		}
	}
	for range 2 {
		if !s.TryAcquire(core.PriorityReadahead) {
			t.Fatal("fill remaining slots with readahead")
		}
	}
	// Take the last slot with live so all 20 slots are occupied.
	if !s.TryAcquire(core.PriorityLive) {
		t.Fatal("fill 20th slot")
	}
	liveWaiter := acquireAsync(s, ctx, core.PriorityLive)
	waitQueued(t, s, core.PriorityLive, 1)
	if st := s.stats(); st.PrefetchMax != 5 {
		t.Fatalf("waiting-live PrefetchMax = %d, want 5", st.PrefetchMax)
	}
	s.Release(core.PriorityPrefetch)
	if err := <-liveWaiter; err != nil {
		t.Fatalf("live waiter err: %v", err)
	}
	s.Release(core.PriorityLive)
	s.Release(core.PriorityLive)
	s.Release(core.PriorityReadahead)
	s.Release(core.PriorityReadahead)
	for range 16 {
		s.Release(core.PriorityPrefetch)
	}
	if st := s.stats(); st.InUse != 0 || st.PrefetchMax != 17 {
		t.Fatalf("final stats = %+v, want InUse=0 PrefetchMax=17", st)
	}
}
