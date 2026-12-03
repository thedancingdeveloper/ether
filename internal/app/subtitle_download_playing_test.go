package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/subtitles"
)

// itemExperience answers the item read a subtitle download makes.
type itemExperience struct {
	frontend.Experience
	title core.Title
}

func (e itemExperience) Item(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
	return frontend.ItemDetail{Title: e.title}, nil
}

// A subtitle the viewer downloads in Jellyfin or Emby during playback, playing
// or paused to pick it, joins the source that is playing: the track is listed
// on that source and served from it, without a new play.
func TestSubtitleDownloadDuringPlaybackJoinsOpenSource(t *testing.T) {
	for _, protocol := range []core.Protocol{"jellyfin", "emby"} {
		for _, state := range []string{"playing", "paused"} {
			t.Run(string(protocol)+"/"+state, func(t *testing.T) {
				subtitleDownloadDuringPlayback(t, protocol, state)
			})
		}
	}
}

func subtitleDownloadDuringPlayback(t *testing.T, protocol core.Protocol, state string) {
	body, err := os.ReadFile("../transcode/testdata/nativeprobe/h264_aac_movtext_faststart.mp4")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = cfg.Update(func(c *config.Config) error {
		c.SetupComplete = true
		c.Plex.Token = "test-owner"
		c.Frontends = map[string]config.Frontend{
			"plex":     {Enabled: true},
			"jellyfin": {Enabled: true, Settings: map[string]any{"discovery": false}},
			"emby":     {Enabled: true, Settings: map[string]any{"port": float64(0), "discovery": false}},
		}
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.OpenSubtitles = config.OpenSubtitles{Enabled: true, APIKey: "offline-fixture"}
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].MinSizeMBPerMin = 0
			c.Quality.Profiles[i].MaxSizeMBPerMin = 0
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	media := &operabilityMedia{tmdb: 777, relID: "midplay-fixture", body: body}
	encoder := &operabilityTranscoder{max: 1}
	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancelStartup()
	a, err := New(startupCtx, Options{DataDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), FixtureMedia: media, FixtureTranscoder: encoder, plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}, diskUsage: func() (int64, int64, error) { return 1 << 40, 1 << 39, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	const fileID = 501
	var provider *httptest.Server
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subtitles":
			json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"attributes": map[string]any{"language": "en", "release": "Midplay Fixture.2000.720p.WEB-DL.H264.AAC", "files": []any{map[string]any{"file_id": fileID, "file_name": "midplay.srt"}}}}}})
		case "/download":
			json.NewEncoder(w).Encode(map[string]any{"link": provider.URL + "/file", "remaining": 99})
		case "/file":
			io.WriteString(w, "1\n00:00:00,000 --> 00:00:01,000\nPicked during playback\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()
	a.subtitles = subtitles.New(subtitles.Options{Config: cfg.Read().OpenSubtitles, CacheDir: filepath.Join(dir, "subtitles"), BaseURL: provider.URL, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err = a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "fixture-owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	title := core.Title{Key: core.MovieKey(777), Type: core.TypeMovie, IDs: core.IDs{TMDB: 777}, Title: "Midplay Fixture", Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), Popularity: 100, VoteCount: 10000}
	if err = a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}

	b := a.frontends.broker
	device := core.Device{ID: "midplay-device"}
	caps := core.ClientCaps{ClientID: frontend.PlaybackClientID(protocol, device.ID), Product: "offline", Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, SubtitleCodecs: []string{"srt", "mov_text"}}
	plan, err := b.Plan(ctx, frontend.PlanRequest{Viewer: viewer, Device: device, Protocol: protocol, Item: title.Key, Caps: caps, Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true, AudioStream: -1, SubtitleStream: -1}}})
	if err != nil {
		t.Fatal(err)
	}
	session, err := b.Open(ctx, frontend.OpenRequest{Viewer: viewer, Device: device, Protocol: protocol, PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}
	access := frontend.SessionAccess{Viewer: viewer, Device: device, Protocol: protocol}
	path, err := b.StartStream(ctx, access, session.ID, frontend.StreamRequest{Format: frontend.StreamDirect})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("Range", "bytes=0-1023")
	response := httptest.NewRecorder()
	b.ServeMedia(response, request)
	if response.Code != http.StatusPartialContent && response.Code != http.StatusOK {
		t.Fatal("media", response.Code, response.Body.String())
	}
	if err = b.Report(ctx, access, session.ID, frontend.Timeline{State: "playing", Position: time.Second, Duration: time.Minute}); err != nil {
		t.Fatal(err)
	}
	if state == "paused" {
		if err = b.Report(ctx, access, session.ID, frontend.Timeline{State: "paused", Position: 2 * time.Second, Duration: time.Minute}); err != nil {
			t.Fatal(err)
		}
	}
	playing := func() *core.PlaySession {
		t.Helper()
		var open []*core.PlaySession
		for _, ps := range a.playback.Sessions() {
			if ps.UserID == viewer.ID && ps.Key == title.Key && !ps.PreparedOnly {
				open = append(open, ps)
			}
		}
		if len(open) != 1 {
			t.Fatalf("open sources for the title: %d, want 1", len(open))
		}
		return open[0]
	}
	before := playing()
	if before.ViewerState != state {
		t.Fatalf("source state %q, want %q", before.ViewerState, state)
	}

	surface := subtitleSurface{app: a, exp: itemExperience{title: title}, surface: string(protocol)}
	if _, err = surface.Search(ctx, viewer, device, title.Key, "en"); err != nil {
		t.Fatal(err)
	}
	index, err := surface.Download(ctx, viewer, device, title.Key, strconv.Itoa(fileID))
	if err != nil {
		t.Fatal(err)
	}

	after := playing()
	if after.ID != before.ID || core.SourceRevision(after) != core.SourceRevision(before) {
		t.Fatalf("the download moved playback: source %s/%s, was %s/%s", after.ID, core.SourceRevision(after), before.ID, core.SourceRevision(before))
	}
	listed := false
	for _, st := range after.Info.Streams {
		if st.Type == "subtitle" && st.External && st.Index == index {
			listed = true
		}
	}
	if !listed {
		t.Fatalf("downloaded subtitle %d is not listed on the open source: %+v", index, after.Info.Streams)
	}
	subtitleURL, err := b.SubtitleURL(ctx, access, session.ID, index, "vtt")
	if err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	b.ServeMedia(response, httptest.NewRequest(http.MethodGet, subtitleURL, nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Picked during playback") {
		t.Fatal("served cues", response.Code, response.Body.String())
	}
	if encoder.starts() != 0 {
		t.Fatalf("the download started %d encodes", encoder.starts())
	}
	if err = b.Stop(ctx, access, session.ID); err != nil {
		t.Fatal(err)
	}
}
