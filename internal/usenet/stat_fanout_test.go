package usenet

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// A serial provider answers each pipelined STAT only after the previous one,
// so a depth-16 live batch on one connection takes 16 x 50ms before its last
// reply. Shallow pipelines spread over more connections finish much sooner.
func TestStatManyLiveFanOutShallowPipelines(t *testing.T) {
	const (
		perStat = 50 * time.Millisecond
		count   = 63
		conns   = 16
	)
	s := nntptest.Start(t, nntptest.Options{Latency: perStat})
	ids := make([]string, count)
	for i := range ids {
		ids[i] = fmt.Sprintf("fan-%02d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", conns)}, Options{MinIdle: -1})
	if err := f.Warm(context.Background(), conns); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	got, err := f.StatMany(context.Background(), ids)
	elapsed := time.Since(start)
	if err != nil || len(got) != count {
		t.Fatalf("StatMany = (%d, %v), want %d", len(got), err, count)
	}
	for _, id := range ids {
		if !got[id] {
			t.Fatalf("missing %s", id)
		}
	}
	// Serial depth-16 pipelines would need >= 16 x 50ms = 800ms.
	if elapsed > 600*time.Millisecond {
		t.Fatalf("live %d-ID StatMany took %s; want shallow fan-out well under 800ms", count, elapsed)
	}
	if active := s.Stats().MaxActive; active < 8 {
		t.Fatalf("peak STAT connections = %d, want live fan-out across >= 8", active)
	}
}

// Prefetch STAT batches must release their connection about every 16 STATs,
// so a background holder never keeps one for a 64-deep serial pipeline.
func TestPrefetchStatDepthCappedAt16(t *testing.T) {
	for _, learned := range []int{1, 16, 64} {
		for _, prio := range []core.Priority{core.PriorityPrefetch} {
			if d := statDepth(prio, learned); d > prefetchStatPipelineLimit || d < 1 {
				t.Fatalf("statDepth(prefetch, %d) = %d, want 1..%d", learned, d, prefetchStatPipelineLimit)
			}
		}
	}
	if d := statDepth(core.PriorityLive, 64); d > liveStatPipelineLimit {
		t.Fatalf("statDepth(live, 64) = %d, want <= %d", d, liveStatPipelineLimit)
	}

	// Integration: 100 prefetch STATs on one connection must go out in at
	// least ceil(100/16) = 7 pipelined batches, not two 64-deep ones.
	s := nntptest.Start(t, nntptest.Options{})
	ids := make([]string, 100)
	for i := range ids {
		ids[i] = fmt.Sprintf("pf-%03d@x", i)
		addSeg(t, s, ids[i], []byte("x"))
	}
	f := newFetcher(t, []config.UsenetProvider{s.Provider("p", 1)}, Options{MinIdle: -1})
	bgCtx := core.WithBackgroundBudget(context.Background(), func(context.Context, string, string, int64) error { return nil })
	got, err := f.StatMany(bgCtx, ids)
	if err != nil || len(got) != len(ids) {
		t.Fatalf("prefetch StatMany = (%d, %v), want %d", len(got), err, len(ids))
	}
	if batches := f.pools[0].statBatches.Load(); batches < 7 {
		t.Fatalf("prefetch statBatches = %d, want >= 7 (depth <= 16)", batches)
	}
}
