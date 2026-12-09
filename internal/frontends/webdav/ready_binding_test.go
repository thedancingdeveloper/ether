package webdav

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type pinRecorder struct {
	authenticatedRanges
	mu   sync.Mutex
	pins map[frontend.RatingKey]core.PinnedReadyRelease
}

func (f *pinRecorder) ServeAuthenticated(w http.ResponseWriter, _ *http.Request, _ string, request frontend.PlanRequest) {
	f.mu.Lock()
	f.pins[request.Item] = request.Caps.PinnedReady
	f.mu.Unlock()
	// A pinned release failure: the shared playback mapping answers 422.
	http.Error(w, "pinned release failed", http.StatusUnprocessableEntity)
}

func TestReadyStreamBindsExactNZBAndFailsClosed(t *testing.T) {
	ready := shaReady()
	ready.entries = append(ready.entries, ReadyEntry{Key: 303, Item: 303, Title: "Ronin", Year: 1998, ReleaseID: "rel-ronin", Size: 256, CheckedAt: ready.entries[0].CheckedAt})
	ready.data["rel-ronin"] = bytes.Repeat([]byte("q"), 256)
	rec := &pinRecorder{pins: map[frontend.RatingKey]core.PinnedReadyRelease{}}
	identity := frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
		if token != "grant" {
			return nil, errors.New("bad grant")
		}
		return &frontend.Viewer{ID: 7, IsOwner: true}, nil
	}}
	host := frontend.Host{
		Identity: identity, Experience: frontendtest.Experience{}, Sessions: frontendtest.Sessions{}, LazyStreams: rec, Capabilities: frontendtest.Capabilities{},
		ClientIP: func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.0.2.1"), true },
	}
	inst, err := (Frontend{Ready: ready}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(inst.Handler())
	defer srv.Close()
	get := func(path string) int {
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("7", "grant")
		req.Header.Set("Range", "bytes=100-149")
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		return res.StatusCode
	}
	if code := get(heatFile); code != http.StatusServiceUnavailable {
		t.Fatalf("pinned ready failure = %d, want 503", code)
	}
	const roninFile = "/webdav/ready/Movies/Ronin%20%281998%29/Ronin%20%281998%29.mkv"
	if code := get(roninFile); code != http.StatusUnprocessableEntity {
		t.Fatalf("owner-pin failure = %d, want unchanged 422", code)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	want := core.PinnedReadyRelease{ReleaseID: "rel-heat", NZBSHA: "aaaaaaaaaaaa1111", AdvertisedSize: 256}
	if got := rec.pins[101]; got != want {
		t.Fatalf("heat pin = %+v, want %+v", got, want)
	}
	if got := rec.pins[303]; got.Bound() {
		t.Fatalf("owner pin entry bound as nzbvault: %+v", got)
	}
}
