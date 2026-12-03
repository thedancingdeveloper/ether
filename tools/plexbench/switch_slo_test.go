package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestExecuteBenchHLSSwitching(t *testing.T) {
	var putCalls atomic.Int64
	var seenBitrates atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/library/parts/"):
			putCalls.Add(1)
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/video/:/transcode/universal/decision":
			if r.URL.Query().Get("maxVideoBitrate") != "" {
				seenBitrates.Add(1)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"MediaContainer":{"generalDecisionCode":1001,"Metadata":[{"title":"Switch Movie","duration":3600000,"Media":[{"videoResolution":"1080","container":"mkv","bitrate":12000,"Part":[{"id":"999","size":1000000000,"Stream":[{"id":"101","streamType":2,"selected":true},{"id":"102","streamType":2},{"id":"201","streamType":3}]}]}]}]}}`))
		case r.URL.Path == "/video/:/transcode/universal/start.m3u8":
			br := r.URL.Query().Get("maxVideoBitrate")
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=8000000\n/video/:/transcode/universal/session/s1/index.m3u8?br=%s\n", br)
		case strings.HasSuffix(r.URL.Path, "/index.m3u8"):
			br := r.URL.Query().Get("br")
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			fmt.Fprintf(w, "#EXTM3U\n#EXTINF:2.0,\nseg-%s-0.ts\n#EXTINF:2.0,\nseg-%s-1.ts\n#EXT-X-ENDLIST\n", br, br)
		case strings.HasSuffix(r.URL.Path, ".ts"):
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(make([]byte, 32<<10))
		case r.URL.Path == "/video/:/transcode/universal/stop":
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/:/timeline":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	cfg := benchConfig{
		BaseURL:        srv.URL,
		Token:          "tok",
		RatingKeys:     []string{"3001"},
		Mode:           "hls",
		Concurrency:    1,
		RampStep:       1,
		Duration:       260 * time.Millisecond,
		ChunkBytes:     64 << 10,
		HeadBytes:      64 << 10,
		Timeout:        5 * time.Second,
		Pace:           true,
		SwitchBitrates: []int{8000, 4000},
		SwitchAudio:    true,
		SwitchSubtitle: true,
		SwitchEvery:    40 * time.Millisecond,
	}
	rep, err := executeBench(context.Background(), srv.Client(), cfg)
	if err != nil {
		t.Fatalf("executeBench: %v", err)
	}
	if rep.PassedStreams != 1 || rep.TotalSwitches < 1 {
		t.Fatalf("expected 1 passed stream with >=1 switch, got %+v", rep)
	}
	if putCalls.Load() < 2 {
		t.Fatalf("expected PUT /library/parts for audio + subtitle switches, got %d", putCalls.Load())
	}
	if seenBitrates.Load() < 2 {
		t.Fatalf("expected >=2 bitrate decisions, got %d", seenBitrates.Load())
	}
}

func TestSLOsAndBaselineDiff(t *testing.T) {
	base := summaryReport{
		DecisionP50MS: 100,
		DecisionP95MS: 200,
		TTFBP50MS:     3,
		TTFBP95MS:     5,
		SeekP95MS:     1000,
		AggregateMbps: 40,
		TotalStalls:   0,
	}
	cur := summaryReport{
		DecisionP50MS: 120,
		DecisionP95MS: 250,
		TTFBP50MS:     4,
		TTFBP95MS:     8,
		TotalSeeks:    2,
		SeekP95MS:     1500,
		AggregateMbps: 30,
		TotalStalls:   2,
	}
	path := filepath.Join(t.TempDir(), "base.json")
	b, _ := json.Marshal(base)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	diff, err := computeBaselineDiff(path, cur)
	if err != nil {
		t.Fatalf("computeBaselineDiff: %v", err)
	}
	if diff.DecisionP95DeltaMS != 50 || diff.AggregateMbpsDelta != -10 || diff.StallsDelta != 2 {
		t.Fatalf("unexpected baseline diff: %+v", diff)
	}
	viols := evaluateSLOs(cur, sloConfig{
		MaxDecisionP95MS: 220,
		MaxTTFBP95MS:     10,
		MaxSeekP95MS:     1200,
		MaxStalls:        1,
		MinAggregateMbps: 35,
	})
	if len(viols) != 4 {
		t.Fatalf("expected 4 SLO violations, got %d: %+v", len(viols), viols)
	}
}
