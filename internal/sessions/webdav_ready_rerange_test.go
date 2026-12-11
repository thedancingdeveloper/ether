package sessions

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/webdav"
	"github.com/braedonsaunders/ether/internal/store"
)

const readyRerangeSize = 15526565524

type readyRerangeSource struct{ entry webdav.ReadyEntry }

func (s readyRerangeSource) ReadyEntries(context.Context) ([]webdav.ReadyEntry, error) {
	return []webdav.ReadyEntry{s.entry}, nil
}

// anyRangePlayback answers any single byte range of a large file with a
// short body, as the real range server does.
type anyRangePlayback struct{ *fakePlayback }

func (p *anyRangePlayback) WebDAVFileMetadata(id string) (int64, string, bool) {
	_, ok := p.Session(id)
	return readyRerangeSize, `"ready"`, ok
}

func (p *anyRangePlayback) ServeRange(w http.ResponseWriter, r *http.Request, _ string) {
	spec, ok := strings.CutPrefix(r.Header.Get("Range"), "bytes=")
	first, last, found := strings.Cut(spec, "-")
	start, errA := strconv.ParseInt(first, 10, 64)
	end, errB := strconv.ParseInt(last, 10, 64)
	if !ok || !found || errA != nil || errB != nil || end < start {
		http.Error(w, "bad range", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, readyRerangeSize))
	w.WriteHeader(http.StatusPartialContent)
	_, _ = io.WriteString(w, "x")
}

// Every range request reopens the same pinned ready file through the stable
// lazy binding. Only the first used to work: a later range whose resolved
// client address differed from the first was refused as a different lazy
// decision and answered 503 with body "404 page not found".
func TestWebDAVReadyPinnedFileServesRepeatedRanges(t *testing.T) {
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
		// The host stamps the resolved client address into the caps, as the
		// app's capability provider does.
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
	server := httptest.NewServer(inst.Handler())
	defer server.Close()
	get := func(client string, start, end int64) (int, string, string) {
		r, err := http.NewRequest(http.MethodGet, server.URL+"/webdav/ready/Movies/Wanted%20%282008%29/Wanted%20%282008%29.mkv", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.SetBasicAuth("1", "grant")
		r.Header.Set("X-Test-Client", client)
		r.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
		res, err := server.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, res.Header.Get("Content-Range"), string(body)
	}
	// A proxied mount reaches the server through more than one hop, so the
	// resolved client address can change between reopens of one file.
	clients := []string{"192.168.1.9", "192.168.1.10", "192.168.1.9"}
	for n, rng := range [][2]int64{{0, 1048575}, {14000000000, 14001048575}, {7000000000, 7001048575}} {
		code, contentRange, body := get(clients[n], rng[0], rng[1])
		want := fmt.Sprintf("bytes %d-%d/%d", rng[0], rng[1], readyRerangeSize)
		if code != http.StatusPartialContent || contentRange != want {
			t.Fatalf("range %d-%d: status %d Content-Range %q body %q, want 206 %q", rng[0], rng[1], code, contentRange, body, want)
		}
	}
	if pb.prepares != 1 {
		t.Fatalf("prepares = %d, want 1 warm session reused", pb.prepares)
	}
}
