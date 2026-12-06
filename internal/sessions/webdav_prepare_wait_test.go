package sessions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

// slowSurfacePlayback is a surface source whose shared preparation is held
// until release is closed. A bounded caller gives up with ErrPrepareSlow while
// the flight keeps running; joiners share its single result.
type slowSurfacePlayback struct {
	*fakePlayback
	release chan struct{}

	mu      sync.Mutex
	done    chan struct{}
	ps      *core.PlaySession
	err     error
	flights int
	bounded []time.Duration
}

func (f *slowSurfacePlayback) flight(u *core.User, key core.RatingKey, c core.ClientCaps, release string, exact bool) chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done == nil {
		f.flights++
		f.done = make(chan struct{})
		go func(done chan struct{}) {
			<-f.release
			ps, err := f.fakePlayback.PrepareSurface(context.Background(), u, key, c, release, exact)
			f.mu.Lock()
			f.ps, f.err = ps, err
			f.mu.Unlock()
			close(done)
		}(f.done)
	}
	return f.done
}

func (f *slowSurfacePlayback) result() (*core.PlaySession, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ps, f.err
}

func (f *slowSurfacePlayback) PrepareSurface(ctx context.Context, u *core.User, key core.RatingKey, c core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	<-f.flight(u, key, c, release, exact)
	return f.result()
}

func (f *slowSurfacePlayback) PrepareSurfaceWithin(ctx context.Context, wait time.Duration, u *core.User, key core.RatingKey, c core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	f.mu.Lock()
	f.bounded = append(f.bounded, wait)
	f.mu.Unlock()
	done := f.flight(u, key, c, release, exact)
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-done:
		return f.result()
	case <-timer.C:
		return nil, core.ErrPrepareSlow
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (f *slowSurfacePlayback) boundedWaits() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.bounded...)
}

func (f *slowSurfacePlayback) flightDone() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.done == nil {
		return false
	}
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

func newSlowSurfaceLazy(t *testing.T, protocol frontend.Protocol, pb *slowSurfacePlayback) frontend.LazyStreams {
	t.Helper()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	t.Cleanup(func() { events.Close() })
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key}, nil
	}
	broker, err := NewBroker(BrokerDeps{
		SurfacePolicy: testSessionPolicy,
		Now:           time.Now,
		Events:        events,
		Playback:      pb,
		Transcoder:    fakeBrokerTranscoder{},
		Progress:      &fakeProgress{},
		ActiveViewer:  active,
		CanPlay:       func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:  func(*core.Viewer) int { return 0 },
		OnTimeline:    func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup:        lookup,
		MediaLookup:   lookup,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { broker.Close(context.Background()) })
	var grants LazyGrants = fakeWebDAVGrants{}
	if protocol == "stremio" {
		grants = &fakeLazyGrants{}
	}
	lazy, err := NewLazyStreams(db, broker, protocol, grants, time.Hour, func(*http.Request) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	return lazy
}

// serveWithin runs one authenticated read and fails the test if it has not
// answered within limit (an unbounded prepare would block here).
func serveWithin(t *testing.T, lazy frontend.LazyStreams, req frontend.PlanRequest, path string, limit time.Duration) (*httptest.ResponseRecorder, time.Duration) {
	t.Helper()
	w := httptest.NewRecorder()
	done := make(chan struct{})
	started := time.Now()
	go func() {
		defer close(done)
		lazy.(frontend.AuthenticatedLazyStreams).ServeAuthenticated(w, httptest.NewRequest(http.MethodGet, path, nil), "account-credential-secret", req)
	}()
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("ServeAuthenticated did not answer within %v", limit)
	}
	return w, time.Since(started)
}

// A cold WebDAV read answers 503 at the bound instead of holding the request
// until rclone's header timeout, and the flight keeps warming for the retry.
func TestWebDAVReadAnswersPreparingWhileFlightRuns(t *testing.T) {
	prev := webdavPrepareWait
	webdavPrepareWait = 50 * time.Millisecond
	t.Cleanup(func() { webdavPrepareWait = prev })

	pb := &slowSurfacePlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 10}, release: make(chan struct{})}
	lazy := newSlowSurfaceLazy(t, "webdav", pb)
	req := webDAVRequestFor(1)
	const path = "/webdav/Movies/movie.mkv"

	w, elapsed := serveWithin(t, lazy, req, path, 5*time.Second)
	if elapsed > 2*time.Second {
		t.Fatalf("cold read answered after %v, want about the %v bound", elapsed, webdavPrepareWait)
	}
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%q, want 503", w.Code, w.Body.String())
	}
	if got := w.Header().Get("Retry-After"); got != "2" {
		t.Fatalf("Retry-After=%q, want 2", got)
	}
	if got := w.Header().Get("X-Ether-Media-Error"); got != "preparation_pending" {
		t.Fatalf("X-Ether-Media-Error=%q, want preparation_pending", got)
	}
	if pb.flightDone() {
		t.Fatal("the flight finished before it was released; it must keep running after the bound")
	}

	// Release the flight: it completes without cancellation, and the retry
	// reuses its single prepared source.
	close(pb.release)
	<-pb.flight(nil, 0, core.ClientCaps{}, "", false)
	if _, err := pb.result(); err != nil {
		t.Fatalf("flight result after release: %v", err)
	}
	w, _ = serveWithin(t, lazy, req, path, 5*time.Second)
	if w.Code != http.StatusOK {
		t.Fatalf("retry after the flight finished: status=%d body=%q", w.Code, w.Body.String())
	}
	if pb.flights != 1 || pb.fakePlayback.prepares != 1 {
		t.Fatalf("flights=%d prepares=%d, want one preparation reused by the retry", pb.flights, pb.fakePlayback.prepares)
	}
}

// Other surfaces keep the unbounded wait: no bound is applied and the read
// is answered only when the preparation completes.
func TestNonWebDAVReadKeepsUnboundedPrepare(t *testing.T) {
	prev := webdavPrepareWait
	webdavPrepareWait = 20 * time.Millisecond
	t.Cleanup(func() { webdavPrepareWait = prev })

	pb := &slowSurfacePlayback{fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 10}, release: make(chan struct{})}
	lazy := newSlowSurfaceLazy(t, "stremio", pb)
	req := frontend.PlanRequest{Viewer: &core.Viewer{ID: 1}, Device: core.Device{ID: "stremio-device"}, Protocol: "stremio", Item: core.MovieKey(1), Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true}}}

	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		lazy.(frontend.AuthenticatedLazyStreams).ServeAuthenticated(w, httptest.NewRequest(http.MethodGet, "/movie", nil), "account-credential-secret", req)
	}()
	select {
	case <-done:
		t.Fatalf("stremio read answered while preparation was pending: status=%d", w.Code)
	case <-time.After(4 * webdavPrepareWait):
	}
	close(pb.release)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("stremio read did not complete after preparation")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("stremio status=%d body=%q, want 200", w.Code, w.Body.String())
	}
	if waits := pb.boundedWaits(); len(waits) != 0 {
		t.Fatalf("non-WebDAV surface used a bounded prepare: %v", waits)
	}
}
