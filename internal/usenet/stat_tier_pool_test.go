package usenet

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// statLog records which message-ids a server was asked to STAT.
type statLog struct {
	mu   sync.Mutex
	seen map[string]int
}

func watchStats(s *nntptest.Server) *statLog {
	l := &statLog{seen: map[string]int{}}
	s.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd == "STAT" {
			l.mu.Lock()
			l.seen[arg]++
			l.mu.Unlock()
		}
		return nntptest.Fault{}
	})
	return l
}

func (l *statLog) count(id string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.seen[id]
}

func (l *statLog) total() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, c := range l.seen {
		n += c
	}
	return n
}

func tierProvider(s *nntptest.Server, id string, prio int, backbone string, backfill bool) config.UsenetProvider {
	p := s.Provider(id, 4)
	p.Priority = prio
	p.Backbone = backbone
	p.Backfill = backfill
	return p
}

func statIDs(prefix string, n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = fmt.Sprintf("%s-%03d@x", prefix, i)
	}
	return ids
}

func runStatStream(t *testing.T, f *Fetcher, ids []string) map[string]bool {
	t.Helper()
	got := map[string]bool{}
	err := f.StatStream(context.Background(), ids, func(id string, present bool) bool {
		got[id] = present
		return true
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(ids) {
		t.Fatalf("decided %d of %d articles", len(got), len(ids))
	}
	return got
}

// Equal-priority providers split one StatStream call between them, instead of
// pool 0 taking every STAT while its peer sits idle.
func TestStatStreamEqualPriorityPoolsShareChunks(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	ids := statIDs("share", 40)
	for _, id := range ids {
		addSeg(t, a, id, []byte("x"))
		addSeg(t, b, id, []byte("x"))
	}
	la, lb := watchStats(a), watchStats(b)
	f := newFetcher(t, []config.UsenetProvider{
		tierProvider(a, "a", 0, "", false),
		tierProvider(b, "b", 0, "", false),
	}, Options{MinIdle: -1})

	got := runStatStream(t, f, ids)
	for _, id := range ids {
		if !got[id] {
			t.Fatalf("%s reported missing", id)
		}
	}
	if la.total() == 0 || lb.total() == 0 {
		t.Fatalf("STATs not shared: a=%d b=%d", la.total(), lb.total())
	}
	if la.total()+lb.total() != len(ids) {
		t.Fatalf("each article should be asked once: a=%d b=%d want total %d", la.total(), lb.total(), len(ids))
	}
}

// Same-backbone peers share STAT load but never re-check each other's 430s:
// misses fall straight to the backfill provider.
func TestStatStreamSameBackbonePeersShareLoadAndSkipRecheck(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	block := nntptest.Start(t, nntptest.Options{})
	ids := statIDs("sb", 30)
	for _, id := range ids {
		addSeg(t, block, id, []byte("x")) // primaries lack everything
	}
	la, lb, lblock := watchStats(a), watchStats(b), watchStats(block)
	f := newFetcher(t, []config.UsenetProvider{
		tierProvider(a, "a", 0, "omicron", false),
		tierProvider(b, "b", 0, "omicron", false),
		tierProvider(block, "block", 1, "", true),
	}, Options{MinIdle: -1})

	got := runStatStream(t, f, ids)
	for _, id := range ids {
		if !got[id] {
			t.Fatalf("%s not found on backfill", id)
		}
	}
	if la.total() == 0 || lb.total() == 0 {
		t.Fatalf("primaries did not share load: a=%d b=%d", la.total(), lb.total())
	}
	for _, id := range ids {
		if n := la.count(id) + lb.count(id); n != 1 {
			t.Fatalf("%s asked %d times across same-backbone peers, want 1", id, n)
		}
		if lblock.count(id) != 1 {
			t.Fatalf("%s asked %d times on backfill, want 1", id, lblock.count(id))
		}
	}
}

// Different-backbone peers share load and cross-check each other's 430s
// before anything falls to backfill.
func TestStatStreamDifferentBackbonePeersCrossCheck(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	block := nntptest.Start(t, nntptest.Options{})
	ids := statIDs("db", 30)
	onlyA, onlyB := map[string]bool{}, map[string]bool{}
	for i, id := range ids {
		switch i % 3 {
		case 0:
			addSeg(t, a, id, []byte("x"))
			onlyA[id] = true
		case 1:
			addSeg(t, b, id, []byte("x"))
			onlyB[id] = true
		default:
			addSeg(t, block, id, []byte("x"))
		}
	}
	la, lb, lblock := watchStats(a), watchStats(b), watchStats(block)
	f := newFetcher(t, []config.UsenetProvider{
		tierProvider(a, "a", 0, "omicron", false),
		tierProvider(b, "b", 0, "abavia", false),
		tierProvider(block, "block", 1, "", true),
	}, Options{MinIdle: -1})

	got := runStatStream(t, f, ids)
	for _, id := range ids {
		if !got[id] {
			t.Fatalf("%s reported missing", id)
		}
	}
	for _, id := range ids {
		// Every article is checked on both primaries (one of them first,
		// the other as the cross-check) unless the first hit.
		if onlyA[id] || onlyB[id] {
			if la.count(id)+lb.count(id) < 1 || la.count(id)+lb.count(id) > 2 {
				t.Fatalf("%s: primaries asked %d times", id, la.count(id)+lb.count(id))
			}
			if lblock.count(id) != 0 {
				t.Fatalf("%s found on a primary but backfill was asked", id)
			}
			continue
		}
		if la.count(id) != 1 || lb.count(id) != 1 {
			t.Fatalf("%s: a=%d b=%d, want each different-backbone peer to cross-check once", id, la.count(id), lb.count(id))
		}
		if lblock.count(id) != 1 {
			t.Fatalf("%s: backfill asked %d times, want 1", id, lblock.count(id))
		}
	}
	if la.total() == 0 || lb.total() == 0 {
		t.Fatalf("no load sharing: a=%d b=%d", la.total(), lb.total())
	}
}

// A final miss is still reported as missing once no provider is left, and not
// before the cross-check peers have answered.
func TestStatStreamMissReportedAfterAllBackbonesAsked(t *testing.T) {
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	ids := statIDs("gone", 12)
	la, lb := watchStats(a), watchStats(b)
	f := newFetcher(t, []config.UsenetProvider{
		tierProvider(a, "a", 0, "omicron", false),
		tierProvider(b, "b", 0, "abavia", false),
	}, Options{MinIdle: -1})
	got := runStatStream(t, f, ids)
	for _, id := range ids {
		if got[id] {
			t.Fatalf("%s reported present", id)
		}
		if la.count(id) != 1 || lb.count(id) != 1 {
			t.Fatalf("%s: a=%d b=%d, want both backbones asked once", id, la.count(id), lb.count(id))
		}
	}
}

// Stopping early cancels in-flight chunks on every pool of the tier promptly:
// pool a answers at once, pool b stalls each STAT, and the call returns long
// before b's chunks could have finished.
func TestStatStreamEarlyStopCancelsAllTierPools(t *testing.T) {
	const stall = 3 * time.Second
	a := nntptest.Start(t, nntptest.Options{})
	b := nntptest.Start(t, nntptest.Options{})
	ids := statIDs("stop", 64)
	for _, id := range ids {
		addSeg(t, a, id, []byte("x"))
		addSeg(t, b, id, []byte("x"))
	}
	lb := &statLog{seen: map[string]int{}}
	b.SetFault(func(cmd, arg string) nntptest.Fault {
		if cmd != "STAT" {
			return nntptest.Fault{}
		}
		lb.mu.Lock()
		lb.seen[arg]++
		lb.mu.Unlock()
		return nntptest.Fault{Delay: stall}
	})
	f := newFetcher(t, []config.UsenetProvider{
		tierProvider(a, "a", 0, "", false),
		tierProvider(b, "b", 0, "", false),
	}, Options{MinIdle: -1})
	if err := f.Warm(context.Background(), 4); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	calls := 0
	err := f.StatStream(context.Background(), ids, func(string, bool) bool {
		calls++
		return false
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("fn called %d times after returning false, want 1", calls)
	}
	if lb.total() == 0 {
		t.Fatal("pool b never received STATs; the tier did not pool")
	}
	if elapsed >= stall {
		t.Fatalf("early stop took %s, want it to cancel b's stalled chunks (< %s)", elapsed, stall)
	}
}
