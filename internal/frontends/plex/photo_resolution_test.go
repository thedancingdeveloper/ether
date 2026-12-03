package plex

import (
	"bytes"
	"image"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestPhotoPosterResolution(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		width := 300
		switch {
		case strings.Contains(r.URL.Path, "/w500/"):
			width = 500
		case strings.Contains(r.URL.Path, "/w780/"):
			width = 780
		case strings.Contains(r.URL.Path, "/original/"):
			width = 1000
		}
		w.Header().Set("Content-Type", "image/jpeg")
		// This poster is wider than 2:3, so even w500 is too short
		// for a 300 × 525 cover request.
		_ = jpeg.Encode(w, image.NewGray(image.Rect(0, 0, width, width)), nil)
	}))
	defer upstream.Close()
	f := newFixture(func(d *testServerDeps) {
		setDepsHTTPClient(d, upstream.Client())
	})
	defer f.srv.Close()
	f.srv.setImageURL(func(path, size string) string { return upstream.URL + "/t/p/" + size + path })
	thumb := "/library/metadata/" + fightClub.Key.String() + "/thumb/1"
	photo := "/photo/:/transcode?url=" + url.QueryEscape(thumb)
	for _, tt := range []struct {
		name, path    string
		width, height int
	}{
		{"fit", photo + "&width=300&height=525&minSize=0&upscale=0", 300, 300},
		{"cover", photo + "&width=300&height=525&minSize=1&upscale=0", 525, 525},
		{"height only", photo + "&height=525", 525, 525},
		{"upscale", photo + "&width=1500&height=1500&minSize=1&upscale=1", 1500, 1500},
		{"keep small original", photo + "&width=1500&height=1500&minSize=1&upscale=0", 1000, 1000},
		{"unsized TV", thumb, 780, 780},
	} {
		t.Run(tt.name, func(t *testing.T) {
			resp := f.get(t, tt.path, "X-Plex-Product", "Plex for Roku", "X-Plex-Platform", "Roku")
			cfg, _, err := image.DecodeConfig(bytes.NewReader(resp.Body.Bytes()))
			if resp.Code != http.StatusOK || err != nil || cfg.Width != tt.width || cfg.Height != tt.height {
				t.Fatalf("response %d, %d×%d, %d bytes, %v; want %d×%d", resp.Code, cfg.Width, cfg.Height, resp.Body.Len(), err, tt.width, tt.height)
			}
			t.Logf("%d×%d, %d bytes", cfg.Width, cfg.Height, resp.Body.Len())
		})
	}
}
