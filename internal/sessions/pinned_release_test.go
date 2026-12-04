package sessions

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// pinnedPlayback records what the broker asked playback to open.
type pinnedPlayback struct {
	*fakePlayback
	mu      sync.Mutex
	release string
	exact   bool
	pin     string
	calls   int
}

func (p *pinnedPlayback) PrepareSurface(ctx context.Context, u *core.User, key core.RatingKey, c core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	p.mu.Lock()
	p.calls++
	p.release, p.exact, p.pin = release, exact, c.PinnedReadyRelease
	p.mu.Unlock()
	ps, err := p.Prepare(ctx, u, key, c)
	if err != nil {
		return nil, err
	}
	ps.Resolution = &core.Resolution{Title: key, Release: core.Release{ID: release}}
	return ps, nil
}

func pinnedBroker(t *testing.T, owner bool) (*Broker, *pinnedPlayback) {
	t.Helper()
	playback := &pinnedPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}}
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id, IsOwner: owner}, nil }
	events := NewEventBus(nil, active)
	t.Cleanup(events.Close)
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key}, nil
	}
	variants := func(context.Context, *core.Viewer, *core.Title, core.ClientCaps) ([]core.ReleaseVariant, error) {
		t.Error("pinned plan listed release variants")
		return nil, nil
	}
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Events: events, Playback: playback, Lookup: lookup, MediaLookup: lookup, ActiveViewer: active, Variants: variants, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, Progress: &fakeProgress{}, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close(context.Background()) })
	return b, playback
}

func pinnedRequest(pin string) frontend.PlanRequest {
	return frontend.PlanRequest{Viewer: &core.Viewer{ID: 2}, Device: core.Device{ID: "webdav-x"}, Protocol: "webdav", Item: core.MovieKey(1), PinnedRelease: pin, Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}}
}

// A pinned plan opens exactly that release, carries the pin to the resolver
// through the session caps, and never lists or searches other variants.
func TestBrokerPinnedReleaseOpensExactRelease(t *testing.T) {
	b, playback := pinnedBroker(t, true)
	plan, err := b.Plan(context.Background(), pinnedRequest("rel-ready"))
	if err != nil {
		t.Fatal(err)
	}
	if playback.calls != 1 || playback.release != "rel-ready" || !playback.exact || playback.pin != "rel-ready" {
		t.Fatalf("prepare release=%q exact=%v pin=%q calls=%d", playback.release, playback.exact, playback.pin, playback.calls)
	}
	if plan.Estimated {
		t.Fatalf("plan without session: %+v", plan)
	}
}

// Without a pin the broker's request to playback is unchanged: automatic
// selection and no pinned caps.
func TestBrokerWithoutPinLeavesSelectionAutomatic(t *testing.T) {
	b, playback := pinnedBroker(t, true)
	if _, err := b.Plan(context.Background(), pinnedRequest("")); err != nil {
		t.Fatal(err)
	}
	if playback.release != "" || playback.exact || playback.pin != "" {
		t.Fatalf("prepare release=%q exact=%v pin=%q", playback.release, playback.exact, playback.pin)
	}
}

func TestBrokerPinnedReleaseRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		owner bool
		edit  func(*frontend.PlanRequest)
	}{
		"not owner":     {false, func(*frontend.PlanRequest) {}},
		"with version":  {true, func(r *frontend.PlanRequest) { r.Version = "v" }},
		"with exact":    {true, func(r *frontend.PlanRequest) { r.Intent.ExactVersion = true }},
		"with detail":   {true, func(r *frontend.PlanRequest) { r.DetailSource = "d" }},
		"with expected": {true, func(r *frontend.PlanRequest) { r.ExpectedSourceETag = "e" }},
	} {
		t.Run(name, func(t *testing.T) {
			b, playback := pinnedBroker(t, tc.owner)
			req := pinnedRequest("rel-ready")
			tc.edit(&req)
			if _, err := b.Plan(context.Background(), req); err == nil || (name != "with detail" && !errors.Is(err, core.ErrNotAvailable)) {
				t.Fatalf("err = %v, want a refusal", err)
			}
			if playback.calls != 0 {
				t.Fatal("refused pin prepared a source")
			}
		})
	}
}
