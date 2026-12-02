package artwork

import (
	"bytes"
	"context"
	"image/color"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestUnlimitedDiskCacheRetainsImages(t *testing.T) {
	imgA := testPNG(t, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	imgB := testPNG(t, color.RGBA{R: 40, G: 50, B: 60, A: 255})
	imgC := testPNG(t, color.RGBA{R: 70, G: 80, B: 90, A: 255})

	var hitsA atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		switch r.URL.Path {
		case "/t/p/w500/a.png":
			hitsA.Add(1)
			_, _ = w.Write(imgA)
		case "/t/p/w500/b.png":
			_, _ = w.Write(imgB)
		case "/t/p/w500/c.png":
			_, _ = w.Write(imgC)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	im := NewImages(ImagesOptions{
		Dir:         dir,
		MemoryBytes: 1, // force disk reads
		DiskBytes:   -1,
		HTTPClient:  srv.Client(),
		ImageURL:    func(path, size string) string { return srv.URL + "/t/p/" + size + path },
	})
	defer im.Close()

	ctx := context.Background()
	for _, p := range []string{"/a.png", "/b.png", "/c.png"} {
		if _, _, err := im.Get(ctx, p, 500); err != nil {
			t.Fatalf("Get(%s): %v", p, err)
		}
	}
	got, _, err := im.Get(ctx, "/a.png", 500)
	if err != nil {
		t.Fatalf("second Get(/a.png): %v", err)
	}
	if !bytes.Equal(got, imgA) {
		t.Fatalf("second Get(/a.png) returned unexpected bytes")
	}
	if hitsA.Load() != 1 {
		t.Fatalf("expected /a.png to be served from disk without eviction, got %d upstream hits", hitsA.Load())
	}
}

func TestImmutableCDNGentleBackoffWithoutRetryAfter(t *testing.T) {
	img := testPNG(t, color.RGBA{R: 120, G: 80, B: 40, A: 255})
	var status atomic.Int32
	status.Store(http.StatusTooManyRequests)
	var hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if code := int(status.Load()); code != http.StatusOK {
			w.WriteHeader(code)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(img)
	}))
	defer srv.Close()

	clock := newFakeClock()
	im := NewImages(ImagesOptions{
		Dir:        t.TempDir(),
		HTTPClient: srv.Client(),
		ImageURL:   func(path, size string) string { return srv.URL + "/t/p/" + size + path },
		Now:        clock.Now,
	})
	defer im.Close()

	ctx := context.Background()
	if _, _, err := im.Get(ctx, "/burst.png", 500); err == nil {
		t.Fatal("expected 429 error on first fetch")
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	// Host recovers after the short immutable backoff window (5s), not 15m.
	status.Store(http.StatusOK)
	clock.Advance(immutableHostBackoffDefault + time.Second)
	got, _, err := im.Get(ctx, "/burst.png", 500)
	if err != nil {
		t.Fatalf("Get after short backoff failed: %v", err)
	}
	if !bytes.Equal(got, img) {
		t.Fatal("unexpected image bytes after recovery")
	}
	if hits.Load() != 2 {
		t.Fatalf("hits after recovery = %d, want 2", hits.Load())
	}
}
