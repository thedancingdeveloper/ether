package sessions

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/webdav"
	"github.com/braedonsaunders/ether/internal/store"
)

// firstByteStats snapshots a request's database work when its response
// starts: that is what the client waits on before the first byte.
type firstByteStats struct {
	http.ResponseWriter
	stats                    *store.QueryStats
	once                     sync.Once
	queries, writes, writeTx int64
	statements               []store.StatementStat
}

func (w *firstByteStats) snap() {
	w.once.Do(func() {
		w.queries, w.writes, w.writeTx, w.statements = w.stats.Queries(), w.stats.Writes(), w.stats.WriteTransactions(), w.stats.Statements()
	})
}

func (w *firstByteStats) WriteHeader(code int) { w.snap(); w.ResponseWriter.WriteHeader(code) }

func (w *firstByteStats) Write(b []byte) (int, error) {
	w.snap()
	return w.ResponseWriter.Write(b)
}

func (w *firstByteStats) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *firstByteStats) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *firstByteStats) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d queries, %d writes in %d write transactions before the first byte:", w.queries, w.writes, w.writeTx)
	for _, s := range w.statements {
		fmt.Fprintf(&b, "\n  %d× %.90s", s.Count, strings.Join(strings.Fields(s.SQL), " "))
	}
	return b.String()
}

// A WebDAV client such as rclone reopens a ready file for every range it
// reads. Once the file's binding is warm, a reopen must not repeat the
// binding's renewal transactions: they were most of a reopen's database work
// and every one of its write transactions but the in-flight transfer claim.
func TestWebDAVReadyWarmRangeReopenSkipsRenewal(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	active := func(_ context.Context, id int64) (*core.Viewer, error) { return &core.Viewer{ID: id}, nil }
	events := NewEventBus(nil, active)
	defer events.Close()
	pb := &anyRangePlayback{&fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 2}}
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key}, nil
	}
	broker, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Events: events, Playback: pb, Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: lookup, MediaLookup: lookup})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	grants := &webdavGrant{}
	lazy, err := NewLazyStreams(db, broker, "webdav", grants, time.Hour, func(*http.Request) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	entry := webdav.ReadyEntry{Key: 42, Item: 42, Title: "Wanted", Year: 2008, ReleaseID: "rel-wanted", NZBSHA: "aaaaaaaaaaaa1111", Size: readyRerangeSize, CheckedAt: time.Now()}
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
			if _, _, err := grants.GrantReference(ctx, "webdav", token); err != nil {
				return nil, err
			}
			return &frontend.Viewer{ID: 1, IsOwner: true}, nil
		}},
		Experience: frontendtest.Experience{},
		Capabilities: frontendtest.Capabilities{BuildFunc: func(ctx context.Context, _ frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			ip, _ := frontend.ClientIP(ctx)
			return frontend.CapabilityResult{Client: core.ClientCaps{ClientIP: ip.String()}}, nil
		}},
		Sessions: broker, LazyStreams: lazy, ClientIP: func(r *http.Request) (netip.Addr, bool) {
			addr, err := netip.ParseAddr(r.Header.Get("X-Test-Client"))
			return addr, err == nil
		},
	}
	inst, err := (webdav.Frontend{Ready: readyRerangeSource{entry}}).Mount(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	handler := inst.Handler()
	get := func(client string, start int64) *firstByteStats {
		t.Helper()
		end := start + 1048575
		r := httptest.NewRequest(http.MethodGet, "/webdav/ready/Movies/Wanted%20%282008%29/Wanted%20%282008%29.mkv", nil)
		r.SetBasicAuth("1", "grant")
		r.Header.Set("X-Test-Client", client)
		r.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		sctx, stats := store.WithQueryStats(r.Context())
		rec := httptest.NewRecorder()
		w := &firstByteStats{ResponseWriter: rec, stats: stats}
		handler.ServeHTTP(w, r.WithContext(sctx))
		w.snap()
		want := fmt.Sprintf("bytes %d-%d/%d", start, end, readyRerangeSize)
		if rec.Code != http.StatusPartialContent || rec.Header().Get("Content-Range") != want || rec.Body.String() != "x" {
			t.Fatalf("range from %d: status %d Content-Range %q body %q, want 206 %q", start, rec.Code, rec.Header().Get("Content-Range"), rec.Body.String(), want)
		}
		_, _ = io.Copy(io.Discard, rec.Body)
		return w
	}
	storedExpiry := func() int64 {
		t.Helper()
		var expires int64
		if err := db.QueryRowContext(ctx, `SELECT expires FROM sessions_lazy_streams WHERE protocol='webdav'`).Scan(&expires); err != nil {
			t.Fatal(err)
		}
		return expires
	}

	cold := get("192.168.1.9", 0)
	t.Logf("cold open: %s", cold)
	before := storedExpiry()
	// Warm reopens, including from another proxy hop's address.
	for n, start := range []int64{14000000000, 7000000000} {
		warm := get([]string{"192.168.1.10", "192.168.1.9"}[n], start)
		if warm.queries > 10 || warm.writeTx > 1 {
			t.Fatalf("warm reopen %d: %s\nwant at most 10 queries and 1 write transaction", n, warm)
		}
	}
	if pb.prepares != 1 {
		t.Fatalf("prepares = %d, want 1 warm session reused", pb.prepares)
	}
	if got := storedExpiry(); got != before {
		t.Fatalf("stored expiry moved from %d to %d on a warm reopen", before, got)
	}

	// Once the stored expiry falls behind by more than the slack, the next
	// reopen renews it again.
	broker.mu.Lock()
	for k, e := range broker.lazySessions {
		e.expires -= (2 * lazy.(*lazyStreams).renewSlack()).Milliseconds()
		broker.lazySessions[k] = e
	}
	broker.mu.Unlock()
	time.Sleep(2 * time.Millisecond) // the renewed expiry is in milliseconds
	renewed := get("192.168.1.9", 1000)
	if got := storedExpiry(); got <= before || renewed.writeTx < 2 {
		t.Fatalf("stale binding was not renewed: stored expiry %d, was %d; %s", got, before, renewed)
	}
	if pb.prepares != 1 {
		t.Fatalf("prepares = %d after renewal, want 1", pb.prepares)
	}
}
