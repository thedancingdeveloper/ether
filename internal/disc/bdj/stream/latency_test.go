package stream

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
)

func TestGlassToGlassKeyLatencyHD(t *testing.T) {
	ffmpeg, _ := requireFFmpeg(t)

	for _, res := range []struct {
		name string
		w, h int
	}{
		{name: "720p", w: 1280, h: 720},
		{name: "1080p", w: 1920, h: 1080},
	} {
		t.Run(res.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			var mu sync.Mutex
			var mounted http.Handler
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				h := mounted
				mu.Unlock()
				http.StripPrefix("/stream", h).ServeHTTP(w, r)
			}))
			defer srv.Close()

			factory := EngineFactory(func() Sidecar {
				return NewFakeSidecar(FakeSidecarConfig{
					Width:        res.w,
					Height:       res.h,
					MenuPlaylist: -1,
					MainPlaylist: 800,
				})
			},
				WithFFmpegPath(ffmpeg),
				WithFPS(24),
				WithPartDuration(250*time.Millisecond),
				WithPartsPerSegment(2),
			)
			eng := factory().(*Engine)
			defer eng.Close()

			_, err := eng.Start(ctx, disc.Disc{
				Format: disc.BDJ,
				Request: disc.DiscSessionRequest{
					TitleID:  "bdj-lat-" + res.name,
					Start:    "topMenu",
					Viewport: disc.Viewport{Width: res.w, Height: res.h},
					Pointer:  true,
				},
				Context: ctx,
				Stream: func(h http.Handler) (string, error) {
					mu.Lock()
					mounted = h
					mu.Unlock()
					return srv.URL + "/stream/", nil
				},
			})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}

			sess := eng.Session()
			if err := sess.WaitStreamReady(ctx); err != nil {
				t.Fatalf("WaitStreamReady: %v", err)
			}

			keys := []disc.DiscKey{"down", "down", "up", "up", "down"}
			for _, k := range keys {
				before := sess.Metrics().Samples
				if _, err := eng.Input(ctx, disc.DiscInput{Action: "key", Key: k}); err != nil {
					t.Fatalf("Input %s: %v", k, err)
				}
				dl := time.Now().Add(4 * time.Second)
				for sess.Metrics().Samples <= before {
					if time.Now().After(dl) {
						t.Fatalf("timeout waiting for encoded segment for key %s", k)
					}
					time.Sleep(15 * time.Millisecond)
				}
			}

			m := sess.Metrics()
			t.Logf("%s (%dx%d @ 24fps, 250ms LL-HLS parts): samples=%d last=%v (input->overlay=%v, overlay->seg=%v) p50=%v p95=%v",
				res.name, res.w, res.h, m.Samples, m.LastGlassToGlass, m.LastInputToOverlay, m.LastOverlayToSegment, m.P50GlassToGlass, m.P95GlassToGlass)
			if m.Samples < len(keys) {
				t.Fatalf("samples = %d, want >= %d", m.Samples, len(keys))
			}
			if m.P95GlassToGlass > 2*time.Second {
				t.Fatalf("%s P95 glass-to-glass latency too high: %v", res.name, m.P95GlassToGlass)
			}
		})
	}
}
