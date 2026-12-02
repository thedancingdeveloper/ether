package resolver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releasehealth"
)

func TestReleaseHealthSkipsBeforeGrabAndFallsBack(t *testing.T) {
	var fetches []string
	ranked := movieReleases()
	ranked[0].Poster = "a"
	ranked[1].Poster = "b"
	ix := &fakeIndexer{releases: ranked}
	high := ranked[0]
	preimage := strings.ToLower(high.Name) + "|" + high.PubDate.UTC().Format(time.DateOnly)
	digest := sha256.Sum256([]byte(preimage))
	blocked := "nd1:" + hex.EncodeToString(digest[:16])
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct{ Keys []string }
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		results := map[string]any{}
		for _, key := range payload.Keys {
			if key == blocked {
				results[key] = map[string]any{"status": "dead", "at": nil}
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"complete": true, "results": results})
	}))
	defer server.Close()
	cfg := config.EffectiveReleaseHealth{ReleaseHealthDefaults: config.ReleaseHealthDefaults{Lookup: true}, HubURL: server.URL}
	rh := releasehealth.New(func() (config.EffectiveReleaseHealth, []config.UsenetProvider) {
		return cfg, []config.UsenetProvider{{Host: "news.example.net", Enabled: true}}
	}, server.Client(), nil)
	defer rh.Close()
	s := New(ix, fakeHealth{}, nil, testCfg(), Options{ReleaseHealth: rh})
	defer s.Close()
	probeFetch := func(_ context.Context, r core.Release) ([]byte, error) {
		fetches = append(fetches, r.ID)
		return []byte("nzb:" + r.ID), nil
	}
	if _, err := s.FetchPlaybackNZB(t.Context(), high, probeFetch); !errors.Is(err, releasehealth.ErrBlocked) || len(fetches) != 0 {
		t.Fatalf("blocked candidate reached the indexer: %v, %v", fetches, err)
	}
	ctx := core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback)
	res, err := s.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: appleTVCaps()})
	if err != nil || res.Release.ID != "hd" {
		t.Fatalf("expected alternate after hub rejection, got %+v, %v", res, err)
	}
}
