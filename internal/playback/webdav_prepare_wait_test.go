package playback

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A WebDAV read waits a bounded time on a cold preparation (ErrPrepareSlow)
// while the shared flight keeps running. The retry joins or reuses it; a caller
// without a bound still waits for completion.
func TestWebDAVPrepareWaitLeavesFlightRunning(t *testing.T) {
	const bound = 50 * time.Millisecond
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"})
	e := &ownedTestEngine{Engine: h.engine, openEntered: make(chan struct{}), openRelease: make(chan struct{})}
	var once bool
	unblock := func() {
		if !once {
			once = true
			close(e.openRelease)
		}
	}
	defer unblock()
	h.m.deps.Engine = e
	caps := defaultCaps("webdav-client")
	caps.Protocol = "webdav"

	type result struct {
		ps  *core.PlaySession
		err error
	}
	first := make(chan result, 1)
	started := time.Now()
	go func() {
		ps, err := h.m.PrepareSurfaceWithin(context.Background(), bound, owner, movieKey, caps, "", false)
		first <- result{ps, err}
	}()
	waitRetirementTest(t, e.openEntered, "source open")
	var got result
	select {
	case got = <-first:
	case <-time.After(5 * time.Second):
		t.Fatal("bounded WebDAV prepare did not return within 5s while the open was blocked")
	}
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("bounded prepare returned after %v, want about %v", elapsed, bound)
	}
	if !errors.Is(got.err, core.ErrPrepareSlow) || got.ps != nil {
		t.Fatalf("bounded prepare = (%v, %v), want ErrPrepareSlow", got.ps, got.err)
	}
	h.m.mu.Lock()
	flights := len(h.m.flights)
	var detached bool
	for _, f := range h.m.flights {
		detached = f.detached
	}
	h.m.mu.Unlock()
	if flights != 1 || !detached {
		t.Fatalf("after bound: flights=%d detached=%v, want the flight kept running and detached", flights, detached)
	}

	// Let the open finish. A retry reuses the flight's result: the flight was
	// not cancelled, and the source is opened exactly once.
	unblock()
	retry, err := h.m.PrepareSurfaceWithin(context.Background(), bound, owner, movieKey, caps, "", false)
	if err != nil || retry == nil {
		t.Fatalf("retry after the flight finished: ps=%v err=%v", retry, err)
	}
	if n := h.engine.openCount(); n != 1 {
		t.Fatalf("opens=%d after retry, want 1 (flight reused, not re-prepared)", n)
	}
}

func TestUnboundedSurfacePrepareStillWaits(t *testing.T) {
	const bound = 20 * time.Millisecond
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"})
	e := &ownedTestEngine{Engine: h.engine, openEntered: make(chan struct{}), openRelease: make(chan struct{})}
	var once bool
	unblock := func() {
		if !once {
			once = true
			close(e.openRelease)
		}
	}
	defer unblock()
	h.m.deps.Engine = e
	caps := defaultCaps("stremio-client")
	caps.Protocol = "stremio"

	type result struct {
		ps  *core.PlaySession
		err error
	}
	done := make(chan result, 1)
	go func() {
		ps, err := h.m.PrepareSurface(context.Background(), owner, movieKey, caps, "", false)
		done <- result{ps, err}
	}()
	waitRetirementTest(t, e.openEntered, "source open")
	select {
	case got := <-done:
		t.Fatalf("unbounded prepare returned early: ps=%v err=%v", got.ps, got.err)
	case <-time.After(4 * bound):
	}
	unblock()
	got := <-done
	if got.err != nil || got.ps == nil {
		t.Fatalf("unbounded prepare after completion: ps=%v err=%v", got.ps, got.err)
	}
}
