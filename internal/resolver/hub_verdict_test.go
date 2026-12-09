package resolver

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasehealth"
)

const hubTestHost = "news.example.net"

// hubTestNZB is old enough (a week) that a missing outcome may be reported.
var hubTestNZB = fmt.Sprintf(`<nzb>
  <file subject="Movie.mkv" date="%d"><segments>
    <segment bytes="750000" number="1">first@test</segment>
    <segment bytes="750000" number="2">middle@test</segment>
    <segment bytes="750000" number="3">last@test</segment>
  </segments></file>
</nzb>`, time.Now().Add(-7*24*time.Hour).Unix())

func hubTestContentKey() string {
	digest := sha1.Sum([]byte("first@test\nlast@test\nmiddle@test\n"))
	return "nh1:" + hex.EncodeToString(digest[:])
}

type hubNZBIndexer struct{ *fakeIndexer }

func (hubNZBIndexer) FetchNZB(context.Context, core.Release) ([]byte, error) {
	return []byte(hubTestNZB), nil
}

// sampleHealth counts full checks and cheap samples separately. A failing
// check records a confirmed miss on the only provider, as the stream engine
// does, so the outcome can be reported to the hub.
type sampleHealth struct {
	full, cheap         atomic.Int64
	fullOK, cheapOK     bool
	cheapErr, fullError error
}

func (h *sampleHealth) Check(ctx context.Context, nzb []byte) (bool, error) {
	return h.CheckRelease(ctx, "", nzb)
}

func (h *sampleHealth) CheckRelease(ctx context.Context, _ string, _ []byte) (bool, error) {
	h.full.Add(1)
	if h.fullOK {
		return true, nil
	}
	ev := core.ReleaseEvidenceFrom(ctx)
	ev.NoteAbsent("middle@test", []string{hubTestHost})
	ev.ConfirmMissing("middle@test")
	return false, fmt.Errorf("sampled article missing: %w", core.ErrArticleMissing)
}

func (h *sampleHealth) CheckReleaseSample(context.Context, string, []byte) (bool, error) {
	h.cheap.Add(1)
	return h.cheapOK, h.cheapErr
}

type hubServer struct {
	*httptest.Server
	mu      sync.Mutex
	reports []string
	posted  chan struct{}
}

// newHubServer answers lookups with a fresh complete ok for the test NZB's
// content key and records reported outcomes.
func newHubServer(t *testing.T) *hubServer {
	t.Helper()
	h := &hubServer{posted: make(chan struct{}, 8)}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/observations") {
			var body struct {
				Observations []struct{ Outcome string } `json:"observations"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			h.mu.Lock()
			for _, o := range body.Observations {
				h.reports = append(h.reports, o.Outcome)
			}
			h.mu.Unlock()
			h.posted <- struct{}{}
			return
		}
		var payload struct{ Keys []string }
		_ = json.NewDecoder(r.Body).Decode(&payload)
		results := map[string]any{}
		for _, key := range payload.Keys {
			if key == hubTestContentKey() {
				results[key] = map[string]any{"status": "ok", "at": time.Now().Unix()}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"complete": true, "results": results})
	}))
	t.Cleanup(h.Close)
	return h
}

func newHubService(t *testing.T, hub *hubServer, health core.HealthChecker) *Service {
	t.Helper()
	cfg := config.EffectiveReleaseHealth{ReleaseHealthDefaults: config.ReleaseHealthDefaults{Lookup: true, Report: true}, HubURL: hub.URL}
	rh := releasehealth.New(func() (config.EffectiveReleaseHealth, []config.UsenetProvider) {
		return cfg, []config.UsenetProvider{{Host: hubTestHost, Enabled: true}}
	}, hub.Client(), nil)
	t.Cleanup(rh.Close)
	s := New(hubNZBIndexer{&fakeIndexer{}}, health, nil, testCfg(), Options{ReleaseHealth: rh})
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func hubTestRelease() core.Release {
	r := rel("hubrel", "Movie.2020.1080p.WEB-DL.H.264-GRP", 8000)
	r.Protocol = core.ProtocolUsenet
	return r
}

// Design test 2: a fresh complete hub ok on the content key replaces the
// full sample with the cheap one and marks the release verified from the hub.
func TestHubOKRunsCheapSampleInsteadOfFullCheck(t *testing.T) {
	hub := newHubServer(t)
	health := &sampleHealth{cheapOK: true, fullOK: true}
	s := newHubService(t, hub, health)
	r := hubTestRelease()
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	v := s.validateOne(ctx, r)
	if !v.healthy || v.err != nil || !v.hubVerified {
		t.Fatalf("validation = healthy %v err %v hub %v", v.healthy, v.err, v.hubVerified)
	}
	if got := health.cheap.Load(); got != 1 {
		t.Fatalf("cheap samples = %d, want 1", got)
	}
	if got := health.full.Load(); got != 0 {
		t.Fatalf("full checks = %d, want 0", got)
	}
	if !s.recentlyVerified(ctx, r.ID) || !s.hubSourced(r.ID) {
		t.Fatal("release not recorded as hub-verified")
	}
}

// Design test 7: a cheap-sample miss after a hub ok runs the full check; when
// that fails too the release is marked bad, its verified row is gone and the
// failure is reported back to the hub.
func TestHubOKCheapMissFallsBackAndReportsFailure(t *testing.T) {
	hub := newHubServer(t)
	health := &sampleHealth{cheapOK: false, cheapErr: core.ErrArticleMissing}
	s := newHubService(t, hub, health)
	r := hubTestRelease()
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	v := s.validateOne(ctx, r)
	if v.healthy || v.hubVerified {
		t.Fatalf("validation = healthy %v hub %v, want a failure", v.healthy, v.hubVerified)
	}
	if health.cheap.Load() != 1 || health.full.Load() != 1 {
		t.Fatalf("cheap %d full %d, want 1 and 1", health.cheap.Load(), health.full.Load())
	}
	if !s.isBad(r.ID) {
		t.Fatal("release not marked bad after the hub ok was contradicted")
	}
	if s.recentlyVerified(ctx, r.ID) || s.hubSourced(r.ID) {
		t.Fatal("verified row kept after failure")
	}
	select {
	case <-hub.posted:
	case <-time.After(5 * time.Second):
		t.Fatal("failure was not reported to the hub")
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	if len(hub.reports) != 1 || hub.reports[0] != "missing" {
		t.Fatalf("hub reports = %v, want [missing]", hub.reports)
	}
}

// Design test 10: the ready fast path admits only verified, cached or vaulted
// releases; a hub-verified release counts as verified there.
func TestHubVerifiedReleaseIsVerifiedForReadyAuto(t *testing.T) {
	hub := newHubServer(t)
	health := &sampleHealth{cheapOK: true}
	s := newHubService(t, hub, health)
	r := hubTestRelease()
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	if s.verifiedReleases(ctx, []core.Release{r})[r.ID] {
		t.Fatal("release verified before any check")
	}
	if v := s.validateOne(ctx, r); !v.hubVerified {
		t.Fatalf("hub sample did not pass: %v", v.err)
	}
	if !s.verifiedReleases(ctx, []core.Release{r})[r.ID] {
		t.Fatal("hub-verified release not verified for the ready path")
	}
}
