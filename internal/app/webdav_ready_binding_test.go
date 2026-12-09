package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func readySHA(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func TestReadyFetchNZBVerifiesAndCaches(t *testing.T) {
	good := []byte("<nzb>exact</nzb>")
	sha := readySHA(good)
	var hits atomic.Int64
	var body atomic.Value
	body.Store(good)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/api/v1/releases/rel-1/nzb" || r.URL.Query().Get("sha") != sha || r.Header.Get("Authorization") != "Bearer tok-secret" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		_, _ = w.Write(body.Load().([]byte))
	}))
	defer srv.Close()

	// A body that does not hash to sha is refused and not cached.
	body.Store([]byte("<nzb>substitute</nzb>"))
	n := newTestVault(t, srv.URL, t.TempDir(), nil)
	if _, err := n.FetchNZB(context.Background(), "rel-1", strings.ToUpper(sha)); err == nil {
		t.Fatal("mismatched body accepted")
	}
	body.Store(good)
	got, err := n.FetchNZB(context.Background(), "rel-1", strings.ToUpper(sha))
	if err != nil || string(got) != string(good) {
		t.Fatalf("FetchNZB = %q, %v", got, err)
	}
	before := hits.Load()
	if got, err := n.FetchNZB(context.Background(), "rel-1", sha); err != nil || string(got) != string(good) {
		t.Fatalf("cached FetchNZB = %q, %v", got, err)
	}
	if hits.Load() != before {
		t.Fatal("second fetch went to HTTP, want cache")
	}
}

type feedbackCapture struct {
	mu     sync.Mutex
	bodies []map[string]any
	auth   []string
}

func (c *feedbackCapture) server(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v1/ready/feedback" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Errorf("feedback body: %v", err)
		}
		c.mu.Lock()
		c.bodies = append(c.bodies, m)
		c.auth = append(c.auth, r.Header.Get("Authorization"))
		c.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
	}))
}

func TestReadyPlaybackFailedEvictsAndPostsFeedback(t *testing.T) {
	sha := readySHA([]byte("x"))
	cases := []struct {
		name string
		fb   core.ReadyFeedback
		want map[string]any
	}{
		{"size mismatch", core.ReadyFeedback{ReleaseID: "rel-1", NZBSHA: strings.ToUpper(sha), Reason: core.ReadyFeedbackSizeMismatch, AdvertisedSize: 1000, ActualSize: 990},
			map[string]any{"release_id": "rel-1", "nzb_sha256": sha, "reason": "size_mismatch", "advertised_size": float64(1000), "actual_size": float64(990), "planner": "ether-0.3.33"}},
		{"health", core.ReadyFeedback{ReleaseID: "rel-1", NZBSHA: sha, Reason: core.ReadyFeedbackHealth, AdvertisedSize: 1000},
			map[string]any{"release_id": "rel-1", "nzb_sha256": sha, "reason": "health", "advertised_size": float64(1000), "planner": "ether-0.3.33"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cap feedbackCapture
			srv := cap.server(t)
			defer srv.Close()
			n := newNzbvaultReady(readySourceConfig{Source: readySourceNzbvault, URL: srv.URL, Token: "tok-ready", FeedbackToken: "tok-verify"}, t.TempDir(), nil, quietLog())
			n.state.Store(newReadyMirrorState(1, map[string]readyBinding{
				"m:603":  {Slot: "m:603", Type: "movie", TMDBID: 603, ReleaseID: "rel-1", NZBSHA: sha, Size: 1000},
				"m:604":  {Slot: "m:604", Type: "movie", TMDBID: 604, ReleaseID: "rel-2", NZBSHA: sha, Size: 1000},
				"m:605b": {Slot: "m:605b", Type: "movie", TMDBID: 605, ReleaseID: "rel-1", NZBSHA: readySHA([]byte("y")), Size: 1000},
			}))
			n.PlaybackFailed(tc.fb)
			n.feedbackWG.Wait()
			if _, ok := n.Lookup("m:603"); ok {
				t.Fatal("failed binding still mirrored")
			}
			if _, ok := n.Lookup("m:604"); !ok {
				t.Fatal("other release evicted")
			}
			if _, ok := n.Lookup("m:605b"); !ok {
				t.Fatal("same release with another NZB evicted")
			}
			cap.mu.Lock()
			defer cap.mu.Unlock()
			if len(cap.bodies) != 1 {
				t.Fatalf("feedback posts = %d", len(cap.bodies))
			}
			if cap.auth[0] != "Bearer tok-verify" {
				t.Fatal("feedback not sent with the feedback token")
			}
			got, _ := json.Marshal(cap.bodies[0])
			want, _ := json.Marshal(tc.want)
			if string(got) != string(want) {
				t.Fatalf("feedback = %s, want %s", got, want)
			}
		})
	}
}

func TestReadySourceFeedbackTokenFallback(t *testing.T) {
	t.Setenv("ETHER_READY_SOURCE", "nzbvault")
	t.Setenv("ETHER_NZBVAULT_URL", "http://nzbvault.invalid")
	t.Setenv("ETHER_NZBVAULT_READY_TOKEN", "ready")
	t.Setenv("ETHER_NZBVAULT_FEEDBACK_TOKEN", "")
	t.Setenv("ETHER_NZBVAULT_FEEDBACK_TOKEN_FILE", "")
	t.Setenv("ETHER_NZBVAULT_HEALTH_TOKEN_FILE", "")
	t.Setenv("ETHER_NZBVAULT_HEALTH_TOKEN", "")
	if c, err := readySourceFromEnv(); err != nil || c.FeedbackToken != "ready" {
		t.Fatalf("fallback to ready token: err=%v ok=%v", err, c.FeedbackToken == "ready")
	}
	t.Setenv("ETHER_NZBVAULT_HEALTH_TOKEN", "health")
	if c, _ := readySourceFromEnv(); c.FeedbackToken != "health" {
		t.Fatal("health token not preferred over ready token")
	}
	t.Setenv("ETHER_NZBVAULT_FEEDBACK_TOKEN", "feedback")
	if c, _ := readySourceFromEnv(); c.FeedbackToken != "feedback" {
		t.Fatal("feedback token not preferred")
	}
}
