package debrid

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

// debridgeRig serves /v1/streams with the given ttl_seconds field and links
// into a media server (or from link), on a settable clock.
type debridgeRig struct {
	requests atomic.Int64
	fail     atomic.Bool // answer /v1/streams with an error
	ttlNext  atomic.Pointer[string]
	clock    *testClock
	media    *mediaServer
	svc      *Service
	eng      *Engine
	f        *remoteFile
}

const debridgeRigSize = 4 * testBlock

func newDebridgeRig(t *testing.T, ttl string, link ...func(n int64) string) *debridgeRig {
	t.Helper()
	media := newMediaServer(t, debridgeRigSize)
	r := &debridgeRig{clock: newClock(), media: media}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if r.fail.Load() {
			http.Error(w, "unavailable", http.StatusForbidden)
			return
		}
		n := r.requests.Add(1)
		u := ""
		if len(link) > 0 {
			u = link[0](n)
		} else {
			u = media.issue(fmt.Sprintf("db-%d", n))
		}
		field := ttl
		if next := r.ttlNext.Load(); next != nil {
			field = *next
		}
		fmt.Fprintf(w, `{"files":[{"path":"Movie.mkv","size":%d,"link":%q}]%s}`, debridgeRigSize, u, field)
	}))
	t.Cleanup(api.Close)
	cfg := config.Debrid{Providers: []config.DebridProvider{{ID: "db", Kind: config.DebridDebridge, Enabled: true, BaseURL: api.URL, APIKey: testKey}}}
	r.svc = NewService(cfg, Options{Now: r.clock.now})
	t.Cleanup(r.svc.Close)
	ctx := context.Background()
	rel := core.Release{ID: "movie", InfoHash: testHash, MagnetURL: testHash}
	raw, err := r.svc.Acquire(ctx, rel)
	if err != nil {
		t.Fatal(err)
	}
	r.eng = NewEngine(r.svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache()})
	t.Cleanup(func() { r.eng.Close() })
	source, err := r.eng.Open(ctx, rel.ID, raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { source.Close() })
	r.f = source.(*httpSource).f
	return r
}

// readAfterWait picks a link at 29 seconds of a 60-second link, waits for a
// connection slot while the clock passes the refresh point, and reads the
// first block. before runs once the link is picked.
func (r *debridgeRig) readAfterWait(t *testing.T, before func()) error {
	t.Helper()
	r.lookups(t, 1)
	r.clock.add(29 * time.Second)
	for len(r.f.conns) < cap(r.f.conns) {
		r.f.conns <- struct{}{}
	}
	picked := make(chan struct{}, 1)
	r.svc.now = func() time.Time {
		select {
		case picked <- struct{}{}:
		default:
		}
		return r.clock.now()
	}
	done := make(chan error, 1)
	go func() {
		body, _, _, err := r.f.rangeGet(context.Background(), 0, testBlock-1, false)
		if err == nil {
			_, err = io.Copy(io.Discard, body)
			body.Close()
		}
		done <- err
	}()
	<-picked
	r.clock.add(2 * time.Second)
	if before != nil {
		before()
	}
	<-r.f.conns
	err := <-done
	if n := len(r.f.conns); n != cap(r.f.conns)-1 {
		t.Errorf("%d of %d connection slots held after the read", n, cap(r.f.conns))
	}
	for len(r.f.conns) > 0 {
		<-r.f.conns
	}
	r.eng.gate.mu.Lock()
	busy := len(r.eng.gate.busy)
	r.eng.gate.mu.Unlock()
	if busy != 0 {
		t.Errorf("host admission held after the read")
	}
	return err
}

func (r *debridgeRig) lookups(t *testing.T, n int) {
	t.Helper()
	for range n {
		if _, _, err := r.f.link(context.Background(), false); err != nil {
			t.Fatal(err)
		}
	}
}

// A short Debridge link is reused until its own refresh point, then
// regenerated once. From four minutes up the usual margin applies.
func TestDebridgeShortLinkReuse(t *testing.T) {
	for _, tc := range []struct {
		ttl     int
		refresh time.Duration // after issue
	}{
		{60, 30 * time.Second},
		{40, 40*time.Second - linkUseBudget},
		{240, 240*time.Second - linkMargin},
		{3600, time.Hour - linkMargin},
	} {
		t.Run(fmt.Sprint(tc.ttl), func(t *testing.T) {
			r := newDebridgeRig(t, fmt.Sprintf(`,"ttl_seconds":%d`, tc.ttl))
			base := r.requests.Load()
			check := func(want int64) {
				t.Helper()
				if got := r.requests.Load() - base; got != want {
					t.Fatalf("%d stream requests, want %d", got, want)
				}
			}
			r.lookups(t, 5)
			check(0)
			r.clock.add(tc.refresh - time.Second)
			r.lookups(t, 5)
			check(0)
			r.clock.add(time.Second)
			r.lookups(t, 5)
			check(1)
		})
	}
}

// Debridge links without a positive ttl_seconds are kept once fetched for an
// open, as before.
func TestDebridgeLinkWithoutTTL(t *testing.T) {
	for _, ttl := range []string{`,"ttl_seconds":0`, ""} {
		r := newDebridgeRig(t, ttl)
		r.lookups(t, 1)
		base := r.requests.Load()
		for range 5 {
			r.lookups(t, 1)
			r.clock.add(time.Hour)
		}
		if got := r.requests.Load() - base; got != 0 {
			t.Errorf("ttl %q: %d stream requests, want 0", ttl, got)
		}
	}
}

// Other providers keep linkMargin, including short links.
func TestOtherProviderLinkMarginUnchanged(t *testing.T) {
	for _, ttl := range []time.Duration{time.Minute, torBoxLinkTTL} {
		h := newHarness(t, testBlock, config.DebridTorBox)
		clock := newClock()
		h.svc.now = clock.now
		fp := h.provs[config.DebridTorBox+"-0"]
		fp.ttl, fp.now = ttl, clock.now
		h.cacheEverywhere(testHash)
		ctx := context.Background()
		rel := torrentRelease("torrent")
		raw, err := h.svc.Acquire(ctx, rel)
		if err != nil {
			t.Fatal(err)
		}
		eng := NewEngine(h.svc, EngineOptions{Inner: &fakeInner{}, Cache: newMemCache()})
		source, err := eng.Open(ctx, rel.ID, raw)
		if err != nil {
			t.Fatal(err)
		}
		f := source.(*httpSource).f
		lookups := func(want int) {
			t.Helper()
			base := fp.callCount("link")
			for range 3 {
				if _, _, err := f.link(ctx, false); err != nil {
					t.Fatal(err)
				}
			}
			if got := fp.callCount("link") - base; got != want {
				t.Errorf("%s link: %d links for 3 lookups, want %d", ttl, got, want)
			}
		}
		if ttl <= linkMargin {
			lookups(3) // always due, as before
		} else {
			clock.add(ttl - linkMargin - time.Second)
			lookups(0)
			clock.add(time.Second)
			lookups(1)
		}
		source.Close()
		eng.Close()
	}
}

// A request that picked a fresh short link and then waited for a connection
// past the link's refresh point sends on a new link.
func TestDebridgeRelinksAfterAdmission(t *testing.T) {
	r := newDebridgeRig(t, `,"ttl_seconds":60`)
	base := int64(0)
	if err := r.readAfterWait(t, func() { base = r.requests.Load() }); err != nil {
		t.Fatal(err)
	}
	if got := r.requests.Load() - base; got != 1 {
		t.Fatalf("%d stream requests after admission, want 1", got)
	}
}

// When that refresh fails, the range fails and the expired link is not sent.
func TestDebridgeFailedRelinkAfterAdmission(t *testing.T) {
	r := newDebridgeRig(t, `,"ttl_seconds":60`)
	err := r.readAfterWait(t, func() { r.fail.Store(true) })
	if err == nil {
		t.Fatal("range read succeeded on an expired link")
	}
	if n := r.media.requests.Load(); n != 0 {
		t.Fatalf("%d media requests on the expired link", n)
	}
}

// A refreshed link on another host is sent under that host's admission.
func TestDebridgeRelinkToAnotherHost(t *testing.T) {
	var r *debridgeRig
	var hosts [2]atomic.Int64
	var gated [2]atomic.Bool
	servers := make([]*httptest.Server, 2)
	for i := range servers {
		servers[i] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			hosts[i].Add(1)
			r.eng.gate.mu.Lock()
			gated[i].Store(r.eng.gate.busy[dialAddr(servers[i].URL)] == 1 && r.eng.gate.busy[dialAddr(servers[1-i].URL)] == 0)
			r.eng.gate.mu.Unlock()
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", testBlock-1, debridgeRigSize))
			w.Header().Set("Content-Length", fmt.Sprint(testBlock))
			w.WriteHeader(http.StatusPartialContent)
			w.Write(make([]byte, testBlock))
		}))
		defer servers[i].Close()
	}
	var moved atomic.Bool
	r = newDebridgeRig(t, `,"ttl_seconds":60`, func(int64) string {
		if moved.Load() {
			return servers[1].URL + "/b"
		}
		return servers[0].URL + "/a"
	})
	if err := r.readAfterWait(t, func() { moved.Store(true) }); err != nil {
		t.Fatal(err)
	}
	if hosts[0].Load() != 0 || hosts[1].Load() != 1 || !gated[1].Load() {
		t.Fatalf("requests %d on the old host, %d on the new one; admitted for it: %v", hosts[0].Load(), hosts[1].Load(), gated[1].Load())
	}
}

// A short link that falls due during host backoff is not sent: the range
// takes a fresh link instead.
func TestDebridgeRelinksAfterHostBackoff(t *testing.T) {
	r := newDebridgeRig(t, `,"ttl_seconds":60`)
	r.lookups(t, 1)
	base := r.requests.Load()
	r.clock.add(29 * time.Second)
	host := strings.TrimPrefix(r.media.URL, "http://")
	b := r.eng.backoff
	b.mu.Lock()
	until := time.Now().Add(time.Hour)
	b.hosts[host] = &hostBackoffState{failures: 1, until: until}
	var waited atomic.Bool
	b.now = func() time.Time {
		if waited.CompareAndSwap(false, true) {
			r.clock.add(35 * time.Second) // the wait outlasts the link
		}
		return until
	}
	b.mu.Unlock()
	body, _, _, err := r.f.rangeGet(context.Background(), 0, testBlock-1, false)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, body)
	body.Close()
	if got := r.requests.Load() - base; got != 1 || r.media.requests.Load() != 1 {
		t.Fatalf("%d stream requests, %d media requests; want one of each", got, r.media.requests.Load())
	}
	if n := len(r.f.conns); n != 0 {
		t.Errorf("%d connection slots held", n)
	}
	r.eng.gate.mu.Lock()
	busy := len(r.eng.gate.busy)
	r.eng.gate.mu.Unlock()
	if busy != 0 {
		t.Errorf("host admission held after the read")
	}
}

// A replacement for a link without a host is admitted on its own host.
func TestDebridgeRelinkFromHostlessLink(t *testing.T) {
	var r *debridgeRig
	var gated atomic.Bool
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		r.eng.gate.mu.Lock()
		gated.Store(r.eng.gate.busy[dialAddr(srv.URL)] == 1)
		r.eng.gate.mu.Unlock()
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", testBlock-1, debridgeRigSize))
		w.Header().Set("Content-Length", fmt.Sprint(testBlock))
		w.WriteHeader(http.StatusPartialContent)
		w.Write(make([]byte, testBlock))
	}))
	defer srv.Close()
	var moved atomic.Bool
	r = newDebridgeRig(t, `,"ttl_seconds":60`, func(int64) string {
		if moved.Load() {
			return srv.URL + "/b"
		}
		return "http:///a"
	})
	if err := r.readAfterWait(t, func() { moved.Store(true) }); err != nil {
		t.Fatal(err)
	}
	if !gated.Load() {
		t.Fatal("replacement link sent without admission on its host")
	}
}

// A replacement taken after admission without a refresh point of its own is
// sent after host backoff as before, even with under two minutes left.
func TestDebridgeLongReplacementSentAfterHostBackoff(t *testing.T) {
	r := newDebridgeRig(t, `,"ttl_seconds":60`)
	base := int64(0)
	err := r.readAfterWait(t, func() {
		base = r.requests.Load()
		long := `,"ttl_seconds":240`
		r.ttlNext.Store(&long)
		b := r.eng.backoff
		b.mu.Lock()
		until := time.Now().Add(time.Hour)
		b.hosts[strings.TrimPrefix(r.media.URL, "http://")] = &hostBackoffState{failures: 1, until: until}
		var waited atomic.Bool
		b.now = func() time.Time {
			if waited.CompareAndSwap(false, true) {
				r.clock.add(125 * time.Second) // 115 seconds left after the wait
			}
			return until
		}
		b.mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := r.requests.Load() - base; got != 1 || r.media.requests.Load() != 1 {
		t.Fatalf("%d stream requests, %d media requests; want one of each", got, r.media.requests.Load())
	}
}
