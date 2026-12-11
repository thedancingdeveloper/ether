package playback

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type readyFeedbackLog struct {
	mu  sync.Mutex
	got []core.ReadyFeedback
}

func (l *readyFeedbackLog) all() []core.ReadyFeedback {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]core.ReadyFeedback(nil), l.got...)
}

func pinnedReadyHarness(t *testing.T, a *fakeRelease, advertised int64) (*harness, *session, core.QualityProfile, *readyFeedbackLog) {
	t.Helper()
	b := &fakeRelease{ID: "B", Name: "b.mkv", Size: 4 << 20, Duration: time.Minute}
	h := newHarness(t, []*fakeRelease{a, b}, []string{"A", "B"})
	log := &readyFeedbackLog{}
	h.m.deps.ReadyFailure = func(_ context.Context, fb core.ReadyFeedback) {
		log.mu.Lock()
		log.got = append(log.got, fb)
		log.mu.Unlock()
	}
	s, profile := openSession(t, h, "ready")
	s.caps.PinnedReady = core.PinnedReadyRelease{ReleaseID: "A", NZBSHA: "abc123", AdvertisedSize: advertised}
	return h, s, profile, log
}

func TestPinnedReadySizeMismatchFailsClosed(t *testing.T) {
	a := &fakeRelease{ID: "A", Name: "a.mkv", Size: 4 << 20, Duration: time.Minute}
	h, s, profile, log := pinnedReadyHarness(t, a, 4<<20+1)
	g, err := h.m.openInitial(t.Context(), s, profile)
	var pinErr *core.PinnedReleaseError
	if g != nil || !errors.As(err, &pinErr) {
		t.Fatalf("openInitial = %v, %v; want PinnedReleaseError", g, err)
	}
	if n := h.resolver.callCount(); n != 1 {
		t.Fatalf("resolver calls = %d, want 1 (no substitute)", n)
	}
	h.engine.mu.Lock()
	opens, sources := append([]string(nil), h.engine.opens...), h.engine.sources
	h.engine.mu.Unlock()
	if len(opens) != 1 || opens[0] != "A" {
		t.Fatalf("engine opens = %v, want only A", opens)
	}
	if !sources[0].closed.Load() || sources[0].reads.Load() != 0 {
		t.Fatalf("mismatched source closed=%v reads=%d; want closed with 0 reads", sources[0].closed.Load(), sources[0].reads.Load())
	}
	want := core.ReadyFeedback{ReleaseID: "A", NZBSHA: "abc123", Reason: core.ReadyFeedbackSizeMismatch, AdvertisedSize: 4<<20 + 1, ActualSize: 4 << 20}
	if got := log.all(); len(got) != 1 || got[0] != want {
		t.Fatalf("feedback = %+v, want %+v", got, want)
	}
}

func TestPinnedReadyOpenFailureFailsClosed(t *testing.T) {
	a := &fakeRelease{ID: "A", Name: "a.mkv", Size: 4 << 20, Duration: time.Minute, OpenErr: core.ErrArticleMissing}
	h, s, profile, log := pinnedReadyHarness(t, a, 4<<20)
	g, err := h.m.openInitial(t.Context(), s, profile)
	var pinErr *core.PinnedReleaseError
	if g != nil || !errors.As(err, &pinErr) {
		t.Fatalf("openInitial = %v, %v; want PinnedReleaseError", g, err)
	}
	if n := h.resolver.callCount(); n != 1 {
		t.Fatalf("resolver calls = %d, want 1 (no search for a substitute)", n)
	}
	if n := h.engine.openCount(); n != 1 {
		t.Fatalf("engine opens = %d, want 1", n)
	}
	if got := log.all(); len(got) != 1 || got[0].Reason != core.ReadyFeedbackHealth || got[0].ReleaseID != "A" || got[0].NZBSHA != "abc123" {
		t.Fatalf("feedback = %+v", got)
	}
	// Failover has no alternate either.
	tried := []string{"A"}
	if res, err := h.m.nextResolution(t.Context(), s, tried, []core.Release{{ID: "B"}}); res != nil || !errors.As(err, &pinErr) {
		t.Fatalf("nextResolution = %+v, %v", res, err)
	}
}

func TestPinnedReadyOpensExactSize(t *testing.T) {
	a := &fakeRelease{ID: "A", Name: "a.mkv", Size: 4 << 20, Duration: time.Minute}
	h, s, profile, log := pinnedReadyHarness(t, a, 4<<20)
	g, err := h.m.openInitial(t.Context(), s, profile)
	if err != nil || g == nil || g.releaseID() != "A" {
		t.Fatalf("openInitial = %v, %v", g, err)
	}
	h.m.dropGeneration(g)
	if got := log.all(); len(got) != 0 {
		t.Fatalf("feedback on success: %+v", got)
	}
	if n := h.resolver.callCount(); n != 1 {
		t.Fatalf("resolver calls = %d", n)
	}
}

func TestSessionFitsSelectionRejectsOtherReadyPin(t *testing.T) {
	a := &fakeRelease{ID: "A", Name: "a.mkv", Size: 4 << 20, Duration: time.Minute}
	h, s, profile, _ := pinnedReadyHarness(t, a, 4<<20)
	g, err := h.m.openInitial(t.Context(), s, profile)
	if err != nil || g == nil {
		t.Fatalf("openInitial = %v, %v", g, err)
	}
	t.Cleanup(func() { h.m.dropGeneration(g) })
	s.mu.Lock()
	s.cur = g
	s.mu.Unlock()
	if !h.m.sessionFitsSelection(s, s.caps, "", false) {
		t.Fatal("session not reused for its own ready pin")
	}
	other := s.caps
	other.PinnedReady = core.PinnedReadyRelease{ReleaseID: "B", NZBSHA: "def456", AdvertisedSize: 4 << 20}
	if h.m.sessionFitsSelection(s, other, "", false) {
		t.Fatal("session bound to one ready NZB reused for another")
	}
	unpinned := s.caps
	unpinned.PinnedReady = core.PinnedReadyRelease{}
	if h.m.sessionFitsSelection(s, unpinned, "", false) {
		t.Fatal("pinned ready session reused for an unpinned request")
	}
	plain, _ := openSession(t, h, "plain")
	plain.mu.Lock()
	plain.cur = g
	plain.mu.Unlock()
	if h.m.sessionFitsSelection(plain, s.caps, "", false) {
		t.Fatal("unpinned session reused for a pinned ready request")
	}
}
