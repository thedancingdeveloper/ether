package stream

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

// clockedStatFetcher answers a pipelined StatStream one reply at a time and
// advances a virtual clock by delay per reply, so a test can tell how long a
// sample would take against a server with that reply delay without timing
// anything. BODY probes are answered at once and only counted; they run
// alongside the STAT stream.
type clockedStatFetcher struct {
	*fakeFetcher
	delay time.Duration

	mu        sync.Mutex
	gone      map[string]bool
	elapsed   time.Duration
	stats     int
	bodies    int
	streams   int
	failFirst bool          // the first StatStream answers nothing and fails
	holdBody  bool          // BODY probes answer only when cancelled
	firstMiss time.Duration // virtual time of the first missing reply
}

func newClockedStatFetcher(delay time.Duration) *clockedStatFetcher {
	return &clockedStatFetcher{fakeFetcher: newFakeFetcher(), delay: delay, gone: map[string]bool{}}
}

func (c *clockedStatFetcher) StatStream(ctx context.Context, ids []string, fn func(string, bool) bool) error {
	c.mu.Lock()
	c.streams++
	fail := c.failFirst && c.streams == 1
	c.mu.Unlock()
	if fail {
		return errors.New("fake: provider timed out")
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.mu.Lock()
		c.elapsed += c.delay
		c.stats++
		present := !c.gone[id]
		if !present && c.firstMiss == 0 {
			c.firstMiss = c.elapsed
		}
		c.mu.Unlock()
		if !fn(id, present) {
			return nil
		}
	}
	return nil
}

func (c *clockedStatFetcher) CheckBody(ctx context.Context, id string, _ []string, _ core.Priority) error {
	c.mu.Lock()
	if c.holdBody {
		c.bodies++
		c.mu.Unlock()
		<-ctx.Done()
		return ctx.Err()
	}
	defer c.mu.Unlock()
	c.bodies++
	if c.gone[id] {
		return fmt.Errorf("fake BODY <%s>: %w", id, core.ErrArticleMissing)
	}
	return nil
}

func (c *clockedStatFetcher) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.elapsed, c.stats, c.bodies, c.streams, c.firstMiss = 0, 0, 0, 0, 0
}

func (c *clockedStatFetcher) snapshot() (time.Duration, int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.elapsed, c.stats, c.bodies
}

// stagedRelease builds a single-file release of n articles with unique ids.
func stagedRelease(name string, n int) *postedFile {
	f := &nzb.File{Name: name, ExpectedSegments: n, Segments: make([]nzb.Segment, n)}
	for i := range n {
		f.Segments[i] = nzb.Segment{Number: i + 1, Bytes: 750 * 1024, MessageID: fmt.Sprintf("%s.p%d@test", name, i+1)}
	}
	return newPostedFile(0, f, 0, nil)
}

// TestHealthStagedSampleCost compares the single-stage sample (before) with
// the staged one (after) against a server that takes 5 ms per STAT reply,
// for a healthy release and for a dead one (every article gone). Times are
// virtual: STAT replies times the reply delay on one pipelined connection.
func TestHealthStagedSampleCost(t *testing.T) {
	const delay = 5 * time.Millisecond
	cf := newClockedStatFetcher(delay)
	e := newTestEngine(t, cf, nil, Options{})
	ctx := context.Background()

	t.Logf("%8s | %-24s | %-24s | %s", "articles", "healthy before", "healthy after", "dead before -> after")
	for _, n := range []int{100, 2700, 4096, 60000} {
		pf := stagedRelease(fmt.Sprintf("r%d.mkv", n), n)
		files := []*postedFile{pf}

		run := func(staged bool) (time.Duration, int, int, sampleOutcome) {
			cf.reset()
			var out sampleOutcome
			if staged {
				out = e.statSample(ctx, files)
			} else {
				refs, spreadLen := e.selectHealthSamples(files, 0)
				out = e.probeSamples(ctx, refs, spreadLen)
			}
			d, s, b := cf.snapshot()
			return d, s, b, out
		}

		beforeD, beforeS, beforeB, before := run(false)
		afterD, afterS, afterB, after := run(true)
		if before.missing != 0 || before.err != nil || after.missing != 0 || after.err != nil {
			t.Fatalf("%d articles healthy: before=%+v after=%+v", n, before, after)
		}
		if afterS > beforeS || afterB > beforeB {
			t.Fatalf("%d articles: staged sample costs more (STAT %d > %d or BODY %d > %d)", n, afterS, beforeS, afterB, beforeB)
		}

		cf.mu.Lock()
		for i := range n {
			cf.gone[pf.msgID(i)] = true
		}
		// The STAT stream, not a racing BODY probe, rejects the release.
		cf.holdBody = true
		cf.mu.Unlock()
		_, _, _, db := run(false)
		deadBefore := cf.firstMiss
		_, _, _, da := run(true)
		deadAfter := cf.firstMiss
		cf.mu.Lock()
		cf.holdBody = false
		cf.mu.Unlock()
		if db.missing == 0 || da.missing == 0 {
			t.Fatalf("%d articles dead: not rejected (before=%+v after=%+v)", n, db, da)
		}
		if deadAfter > deadBefore {
			t.Fatalf("%d articles dead: staged rejection slower (%v > %v)", n, deadAfter, deadBefore)
		}

		t.Logf("%8d | %3d STAT %2d BODY %7v | %3d STAT %2d BODY %7v | %v -> %v",
			n, beforeS, beforeB, beforeD, afterS, afterB, afterD, deadBefore, deadAfter)
	}
}

// A missing article early in a large release (slot 7 of 4,096) must still
// be caught by the first stage.
func TestCheckStagedCatchesEarlyMissingArticle(t *testing.T) {
	f := newFakeFetcher()
	const parts = 4096
	doc := post(t, f, 1000, postFile{name: "big.mkv", data: mkvBytes(1, parts*1000)})
	f.setMissing(postID("big.mkv", 8)) // slot 7, part 8
	e := newTestEngine(t, f, nil, Options{})
	ok, err := e.Check(context.Background(), doc)
	if ok || !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("Check(slot 7 of %d missing) = %v %v, want ErrArticleMissing", parts, ok, err)
	}

	// The same on the staged sample directly, with the miss in stage one.
	cf := newClockedStatFetcher(0)
	e = newTestEngine(t, cf, nil, Options{})
	pf := stagedRelease("big.mkv", parts)
	cf.gone[pf.msgID(7)] = true
	out := e.statSample(context.Background(), []*postedFile{pf})
	if out.missing == 0 || out.absentID != pf.msgID(7) {
		t.Fatalf("staged sample = %+v, want slot 7 missing", out)
	}
}

// A clean first stage passes the release without the second stage.
func TestHealthStagedCleanFirstStageDoesNotWiden(t *testing.T) {
	cf := newClockedStatFetcher(0)
	e := newTestEngine(t, cf, nil, Options{})
	pf := stagedRelease("big.mkv", 4096)
	refs, spreadLen := e.selectHealthSamples([]*postedFile{pf}, 0)
	first, firstSpread, rest := stageHealthSamples([]*postedFile{pf}, refs, spreadLen, e.opts.HealthSamples)
	if len(rest) == 0 {
		t.Fatalf("4096-article release has no second stage (full sample %d)", len(refs))
	}
	out := e.statSample(context.Background(), []*postedFile{pf})
	if out.missing != 0 || out.err != nil || out.total != len(first) {
		t.Fatalf("sample = %+v, want a clean pass on the %d first-stage samples", out, len(first))
	}
	_, stats, bodies := cf.snapshot()
	if stats+bodies != len(first) || bodies != len(bodyProbeSlots(firstSpread)) {
		t.Fatalf("STAT %d + BODY %d, want %d first-stage probes", stats, bodies, len(first))
	}
}

// A provider error in the first stage widens to the second stage. A miss
// found there rejects the release; otherwise the error stands and the
// verdict is unknown, never missing.
func TestHealthStagedProviderErrorIsUnknown(t *testing.T) {
	cf := newClockedStatFetcher(0)
	cf.failFirst = true
	e := newTestEngine(t, cf, nil, Options{})
	pf := stagedRelease("big.mkv", 4096)
	files := []*postedFile{pf}
	refs, spreadLen := e.selectHealthSamples(files, 0)
	_, _, rest := stageHealthSamples(files, refs, spreadLen, e.opts.HealthSamples)

	out := e.statSample(context.Background(), files)
	if out.err == nil || out.missing != 0 || errors.Is(out.err, core.ErrArticleMissing) {
		t.Fatalf("sample = %+v, want a provider error and no miss", out)
	}
	if _, stats, _ := cf.snapshot(); stats != len(rest) {
		t.Fatalf("second stage STATs = %d, want %d", stats, len(rest))
	}

	// The same provider error, but the second stage confirms a miss.
	cf.reset()
	cf.gone[rest[len(rest)/2].pf.msgID(rest[len(rest)/2].slot)] = true
	out = e.statSample(context.Background(), files)
	if out.missing == 0 || out.err != nil {
		t.Fatalf("sample = %+v, want the second-stage miss to win", out)
	}
}

func TestStageHealthSamplesIsSubsetAndKeepsHead(t *testing.T) {
	for _, n := range []int{100, 2700, 4096, 60000} {
		pf := stagedRelease("r.mkv", n)
		files := []*postedFile{pf}
		e := newTestEngine(t, newFakeFetcher(), nil, Options{})
		refs, spreadLen := e.selectHealthSamples(files, 0)
		first, firstSpread, rest := stageHealthSamples(files, refs, spreadLen, 12)
		if len(first)+len(rest) != len(refs) {
			t.Fatalf("%d: first %d + rest %d != full %d", n, len(first), len(rest), len(refs))
		}
		if firstSpread > 12 || first[0].slot != 0 || first[firstSpread-1].slot != n-1 {
			t.Fatalf("%d: first-stage spread %d from slot %d to %d", n, firstSpread, first[0].slot, first[firstSpread-1].slot)
		}
		inFirst := map[int]bool{}
		for _, r := range first {
			inFirst[r.slot] = true
		}
		for slot := range scaledHeadSlots(n) {
			if !inFirst[slot] {
				t.Fatalf("%d: head slot %d not in the first stage", n, slot)
			}
		}
	}
}
