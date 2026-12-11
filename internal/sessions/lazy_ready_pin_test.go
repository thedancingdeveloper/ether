package sessions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// A WebDAV ready file's exact release binding must reach playback through
// the lazy stream store, and a different binding must not share its slot.
func TestAuthenticatedLazyKeepsPinnedReadyRelease(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	pb := &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key}, nil
	}
	broker, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Events: events, Playback: pb, Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: lookup, MediaLookup: lookup})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	lazy, err := NewLazyStreams(db, broker, "stremio", &fakeLazyGrants{}, time.Hour, func(*http.Request) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	pin := core.PinnedReadyRelease{ReleaseID: "release-a", NZBSHA: "sha-a", AdvertisedSize: 11065987161}
	request := frontend.PlanRequest{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "webdav-device"}, Protocol: "stremio", Item: core.MovieKey(1), Caps: core.ClientCaps{PinnedReady: pin}, Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}}
	w := httptest.NewRecorder()
	lazy.(frontend.AuthenticatedLazyStreams).ServeAuthenticated(w, httptest.NewRequest(http.MethodGet, "/movie", nil), "account-credential-secret", request)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	if len(pb.prepareCaps) == 0 || !pb.prepareCaps[0].PinnedReady.Bound() || pb.prepareCaps[0].PinnedReady != pin {
		t.Fatalf("playback did not see the ready pin: %+v", pb.prepareCaps)
	}
	rebound := request
	rebound.Caps.PinnedReady = core.PinnedReadyRelease{ReleaseID: "release-b", NZBSHA: "sha-b", AdvertisedSize: 7297278511}
	if authenticatedFileToken("account-credential-secret", 1, request) == authenticatedFileToken("account-credential-secret", 1, rebound) {
		t.Fatal("a rebound ready slot shares the old lazy binding")
	}
}

// sizeCheckingPlayback stands in for playback's exact-size guard: a pinned
// source whose length differs from the advertised one is refused with
// size_mismatch feedback and never replaced.
type sizeCheckingPlayback struct {
	*fakePlayback
	actual   int64
	feedback []core.ReadyFeedback
}

func (p *sizeCheckingPlayback) Prepare(ctx context.Context, u *core.User, key core.RatingKey, c core.ClientCaps) (*core.PlaySession, error) {
	if pin := c.PinnedReady; pin.Bound() && pin.AdvertisedSize != p.actual {
		p.mu.Lock()
		p.prepareCaps = append(p.prepareCaps, c)
		p.feedback = append(p.feedback, core.ReadyFeedback{ReleaseID: pin.ReleaseID, NZBSHA: pin.NZBSHA, Reason: core.ReadyFeedbackSizeMismatch, AdvertisedSize: pin.AdvertisedSize, ActualSize: p.actual})
		p.mu.Unlock()
		return nil, &core.PinnedReleaseError{Release: pin.ReleaseID, Reason: "size mismatch", Cause: core.ErrNotAvailable}
	}
	return p.fakePlayback.Prepare(ctx, u, key, c)
}

func (p *sizeCheckingPlayback) PrepareSurface(ctx context.Context, u *core.User, key core.RatingKey, c core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	if release != "" || exact {
		return nil, core.ErrNotAvailable
	}
	return p.Prepare(ctx, u, key, c)
}

func TestAuthenticatedLazyPinnedSizeMismatchFailsClosed(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	pb := &sizeCheckingPlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4}, actual: 16009860398}
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key}, nil
	}
	broker, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Events: events, Playback: pb, Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: lookup, MediaLookup: lookup})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	lazy, err := NewLazyStreams(db, broker, "stremio", &fakeLazyGrants{}, time.Hour, func(*http.Request) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	pin := core.PinnedReadyRelease{ReleaseID: "release-a", NZBSHA: "sha-a", AdvertisedSize: 11065987161}
	request := frontend.PlanRequest{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "webdav-device"}, Protocol: "stremio", Item: core.MovieKey(1), Caps: core.ClientCaps{PinnedReady: pin}, Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}}
	w := httptest.NewRecorder()
	lazy.(frontend.AuthenticatedLazyStreams).ServeAuthenticated(w, httptest.NewRequest(http.MethodGet, "/movie", nil), "account-credential-secret", request)
	// The WebDAV ready writer maps every playback failure status to 503.
	if w.Code < 400 || w.Code == http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("mismatched pinned ready served: status %d", w.Code)
	}
	if len(pb.Sessions()) != 0 {
		t.Fatalf("a substitute session was opened: %d", len(pb.Sessions()))
	}
	want := core.ReadyFeedback{ReleaseID: "release-a", NZBSHA: "sha-a", Reason: core.ReadyFeedbackSizeMismatch, AdvertisedSize: 11065987161, ActualSize: 16009860398}
	if len(pb.feedback) == 0 || pb.feedback[0] != want {
		t.Fatalf("feedback = %+v, want %+v", pb.feedback, want)
	}
}
