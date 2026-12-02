package app

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/langfeat"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/trackprefs"
)

// This is the composed App/broker/playback/provider flow over checked-in local
// media and HTTP fakes. It proves live track serving, not a physical client's
// discovery or automatic selection of a newly introduced track.
func TestAutomaticSubtitleBrokerFlow(t *testing.T) { automaticSubtitleBrokerFlow(t, "jellyfin", false) }
func TestAutomaticSubtitlePlexPlaybackStart(t *testing.T) {
	automaticSubtitleBrokerFlow(t, "plex", false)
}
func TestAutomaticTranslationAfterLookupMiss(t *testing.T) {
	automaticSubtitleBrokerFlow(t, "plex", true)
}

func automaticSubtitleBrokerFlow(t *testing.T, protocol core.Protocol, translate bool) {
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
		c.Frontends = map[string]config.Frontend{"plex": {Enabled: true}, "jellyfin": {Enabled: true, Settings: map[string]any{"discovery": false}}}
		c.Transcode.FFmpegPath = "/not-installed/ffmpeg"
		c.Subtitles.TranslateMissing = translate
		c.OpenSubtitles = config.OpenSubtitles{Enabled: true, APIKey: "offline-fixture", AutomaticPreferred: true}
		for i := range c.Quality.Profiles {
			c.Quality.Profiles[i].MinSizeMBPerMin = 0
			c.Quality.Profiles[i].MaxSizeMBPerMin = 0
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	media := &operabilityMedia{tmdb: 999, relID: "automatic-fixture", body: body}
	encoder := &operabilityTranscoder{max: 1}
	// The first New in a test process migrates the shared SQLite image.
	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancelStartup()
	a, err := New(startupCtx, Options{DataDir: dir, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), FixtureMedia: media, FixtureTranscoder: encoder, plextvHTTP: &http.Client{Transport: fakePlexTVTransport{}}, diskUsage: func() (int64, int64, error) { return 1 << 40, 1 << 39, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	var searches, downloads, modelCalls atomic.Int32
	modelStarted := make(chan string, 1)
	modelRelease := make(chan struct{})
	var provider *httptest.Server
	provider = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/subtitles":
			searches.Add(1)
			language := r.URL.Query().Get("languages")
			if translate {
				_, _ = io.WriteString(w, `{"data":[]}`)
				return
			}
			fileID := 286
			if language == "de" {
				fileID++
			}
			json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"attributes": map[string]any{"language": language, "release": "Automatic Fixture.2000.720p.WEB-DL.H264.AAC", "files": []any{map[string]any{"file_id": fileID, "file_name": "fixture.srt"}}}}}})
		case "/download":
			downloads.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"link": provider.URL + "/file", "remaining": 99})
		case "/file":
			io.WriteString(w, "1\n00:00:00,000 --> 00:00:01,000\nAutomatische ondertiteling\n")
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
	title := core.Title{Key: core.MovieKey(999), Type: core.TypeMovie, IDs: core.IDs{TMDB: 999}, Title: "Automatic Fixture", Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), Popularity: 100, VoteCount: 10000}
	if translate {
		_, err := a.subtitles.StoreText(&title, "en", "English", "1\n00:00:00,250 --> 00:00:01,000\nHello.\n", 68)
		if err != nil {
			t.Fatal(err)
		}
		a.lang = langfeat.New(langfeat.Options{
			Dir: filepath.Join(dir, "translation"), Subtitles: a.subtitles,
			Gates: func() langfeat.Gates { return langfeat.Gates{TextReady: true} },
			Translate: func(ctx context.Context, _, prompt string) (string, error) {
				modelCalls.Add(1)
				modelStarted <- prompt
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-modelRelease:
				}
				return `["Automatische ondertiteling"]`, nil
			},
		})
		defer a.lang.Close()
	}
	if err = a.catalog.UpsertTitle(ctx, title, true); err != nil {
		t.Fatal(err)
	}
	rules := trackprefs.Default()
	rules.SubtitleMode = "always"
	rules.SubtitleLanguages = []string{"nl", "de"}
	rules.AudioLanguages = []string{"en"}
	wantSecondary := protocol != "plex"
	if !wantSecondary {
		rules.SubtitleLanguages = []string{"de", "nl"}
		remembered := core.StreamInfo{Type: "subtitle", Language: "nl", Codec: "srt"}
		if err = a.trackprefs.Remember(ctx, viewer.ID, title.Key, "subtitle", &remembered); err != nil {
			t.Fatal(err)
		}
	}
	if err = a.trackprefs.PutRules(ctx, viewer.ID, rules); err != nil {
		t.Fatal(err)
	}
	b := a.frontends.broker
	device := core.Device{ID: "automatic-device"}
	caps := core.ClientCaps{ClientID: device.ID, Product: "offline", Containers: []string{"mp4"}, VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, SubtitleCodecs: []string{"srt", "mov_text"}}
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
	if searches.Load() != 0 || downloads.Load() != 0 || modelCalls.Load() != 0 {
		t.Fatal("prepare/start/input consumed provider")
	}
	if err = b.Report(ctx, access, session.ID, frontend.Timeline{State: "playing", Position: time.Second, Duration: time.Minute}); err != nil {
		t.Fatal(err)
	}
	ledger := subtitles.NewAutomaticBudget(a.db)
	if translate {
		select {
		case prompt := <-modelStarted:
			if !strings.Contains(prompt, "Translate into nl.") || searches.Load() != 1 || downloads.Load() != 0 {
				t.Fatalf("model called before the preferred language lookup missed: %q", prompt)
			}
		case <-ctx.Done():
			t.Fatal("model did not start", ctx.Err())
		}
		close(modelRelease)
	}
	for {
		primary, _ := ledger.Status(ctx, viewer.ID, title.Key, "nl")
		status, _ := ledger.Status(ctx, viewer.ID, title.Key, "de")
		if translate {
			live, liveErr := b.CurrentSubtitleSession(ctx, access, session.ID)
			if liveErr != nil {
				t.Fatal(liveErr)
			}
			source, _ := a.playback.Session(live.SourceID)
			if slices.ContainsFunc(source.Info.Streams, func(st core.StreamInfo) bool {
				return st.Title == langfeat.TranslatedSubtitleLabel && st.Language == "nl"
			}) {
				break
			}
		} else if primary.Status == "attached" && (!wantSecondary || status.Status == "attached") {
			break
		}
		for _, result := range []subtitles.AutomaticStatus{primary, status} {
			switch result.Status {
			case "error", "cancelled":
				t.Fatalf("worker status %+v", result)
			case "no_match":
				if !translate {
					t.Fatalf("worker status %+v", result)
				}
			}
		}
		select {
		case <-ctx.Done():
			t.Fatal("worker did not attach", status, ctx.Err())
		case <-time.After(5 * time.Millisecond):
		}
	}
	live, err := b.CurrentSubtitleSession(ctx, access, session.ID)
	if err != nil {
		t.Fatal(err)
	}
	source, ok := a.playback.Session(live.SourceID)
	if !ok {
		t.Fatal("source absent")
	}
	index := -1
	secondary := false
	for _, st := range source.Info.Streams {
		if st.External && st.Language == "nl" {
			index = st.Index
		}
		if st.External && st.Language == "de" {
			secondary = true
		}
	}
	if index < 0 || secondary != wantSecondary {
		t.Fatalf("preferred subtitles: Dutch index %d, German attached %t (want %t)", index, secondary, wantSecondary)
	}
	if protocol == "plex" {
		// A normal Plex metadata read must expose the downloaded sidecar as selected,
		// using the same server selection state as PUT /library/parts.
		inst, mounted := a.frontends.registry.Instance("plex")
		if !mounted {
			t.Fatal("Plex frontend not mounted")
		}
		metadata := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/library/metadata/"+title.Key.String()+"?X-Plex-Token=test-owner", nil)
		req.Header.Set("X-Plex-Client-Identifier", device.ID)
		inst.Handler().ServeHTTP(metadata, req)
		var document struct {
			Streams []struct {
				Type     int    `xml:"streamType,attr"`
				Language string `xml:"languageCode,attr"`
				Selected string `xml:"selected,attr"`
				Key      string `xml:"key,attr"`
				Title    string `xml:"title,attr"`
			} `xml:"Video>Media>Part>Stream"`
		}
		if err := xml.Unmarshal(metadata.Body.Bytes(), &document); err != nil {
			t.Fatal(err)
		}
		selected := false
		for _, stream := range document.Streams {
			if stream.Type == 3 && stream.Language == "nld" && stream.Selected == "1" && stream.Key != "" && (!translate || stream.Title == langfeat.TranslatedSubtitleLabel) {
				selected = true
			}
		}
		if metadata.Code != http.StatusOK || !selected {
			t.Fatal("Plex selected sidecar", metadata.Code, metadata.Body.String())
		}
		intent, err := sessions.NewSubtitleIntents(a.db).Snapshot(ctx, viewer.ID, title.Key)
		if err != nil || intent.Manual {
			t.Fatal("automatic selection became manual", intent, err)
		}

	}
	subtitleURL, err := b.SubtitleURL(ctx, access, session.ID, index, "vtt")
	if err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	b.ServeMedia(response, httptest.NewRequest(http.MethodGet, subtitleURL, nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Automatische ondertiteling") {
		t.Fatal("live cues", response.Code, response.Body.String())
	}
	if err = b.Report(ctx, access, session.ID, frontend.Timeline{State: "playing", Position: 2 * time.Second, Duration: time.Minute}); err != nil {
		t.Fatal(err)
	}
	wantDownloads := int32(1)
	if wantSecondary {
		wantDownloads++
	}
	wantSearches := wantDownloads
	wantModelCalls := int32(0)
	if translate {
		wantDownloads, wantModelCalls = 0, 1
	}
	if searches.Load() != wantSearches || downloads.Load() != wantDownloads || modelCalls.Load() != wantModelCalls || encoder.starts() != 0 {
		t.Fatal("counts", searches.Load(), downloads.Load(), encoder.starts())
	}
	if protocol == "plex" {
		if err = b.Stop(ctx, access, session.ID); err != nil {
			t.Fatal(err)
		}
		return
	}
	// Extend the composed lifecycle matrix with authenticated observed selection.
	intents := sessions.NewSubtitleIntents(a.db)
	before, err := intents.Snapshot(ctx, viewer.ID, title.Key)
	if err != nil {
		t.Fatal(err)
	}
	off, invalid := -1, 9999
	report := func(a frontend.SessionAccess, index *int) error {
		return b.Report(ctx, a, session.ID, frontend.Timeline{State: "playing", Position: 3 * time.Second, Duration: time.Minute, SubtitleStreamIndex: index})
	}
	if err = report(access, nil); err != nil {
		t.Fatal(err)
	}
	initial := live.Options.SubtitleStream
	if err = report(access, &initial); err != nil {
		t.Fatal(err)
	}
	unchanged, _ := intents.Snapshot(ctx, viewer.ID, title.Key)
	if unchanged != before {
		t.Fatal("routine echo marked manual", unchanged, before)
	}
	foreign := access
	foreign.Device.ID = "foreign-device"
	if err = report(foreign, &index); err == nil {
		t.Fatal("foreign selection accepted")
	}
	if err = report(access, &invalid); err == nil {
		t.Fatal("invalid selection accepted")
	}
	unchanged, _ = intents.Snapshot(ctx, viewer.ID, title.Key)
	if unchanged != before {
		t.Fatal("invalid selection wrote intent")
	}
	// A failed durable veto must leave the observation available to retry.
	if _, err = a.db.ExecContext(ctx, `CREATE TRIGGER fixture_reject_intent BEFORE INSERT ON sessions_subtitle_intent BEGIN SELECT RAISE(ABORT, 'fixture failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err = report(access, &index); err == nil {
		t.Fatal("DB failure hidden")
	}
	if _, err = a.db.ExecContext(ctx, `DROP TRIGGER fixture_reject_intent`); err != nil {
		t.Fatal(err)
	}
	retry, _ := b.CurrentSubtitleSession(ctx, access, session.ID)
	if retry.Options.SubtitleStream != live.Options.SubtitleStream || retry.ManualSubtitle {
		t.Fatal("failed observation advanced", retry)
	}
	if err = report(access, &index); err != nil {
		t.Fatal(err)
	}
	selected, _ := intents.Snapshot(ctx, viewer.ID, title.Key)
	if !selected.Manual || selected.Revision <= before.Revision {
		t.Fatal("changed selection missing durable veto", selected)
	}
	if err = report(access, &off); err != nil {
		t.Fatal(err)
	}
	observed, _ := b.CurrentSubtitleSession(ctx, access, session.ID)
	if observed.Options.SubtitleStream != -1 || !observed.ManualSubtitle {
		t.Fatal("explicit off lost", observed)
	}
	// The existing command path is already explicit manual intent. Its echo
	// must not become a second intent write. No automatic command exists yet.
	if err = b.Command(ctx, viewer, session.ID, frontend.Command{Kind: frontend.CommandSetSubtitle, StreamIndex: index}); err != nil {
		t.Fatal(err)
	}
	commanded, _ := intents.Snapshot(ctx, viewer.ID, title.Key)
	if err = report(access, &index); err != nil {
		t.Fatal(err)
	}
	echoed, _ := intents.Snapshot(ctx, viewer.ID, title.Key)
	if echoed != commanded {
		t.Fatal("manual command echo duplicated intent", commanded, echoed)
	}
	t.Logf("manual_revision=%d source_revision=%s off=observed absent=preserved invalid=denied foreign_device=denied db_retry=preserved command_echo=no_write auto_command=NOT_IMPLEMENTED", echoed.Revision, live.SourceRevision)

	t.Logf("source=%s revision=%s stream=%d provider_searches=%d downloads=%d encoder_starts=%d cues=served selection=NOT_PROVEN", live.SourceID, live.SourceRevision, index, searches.Load(), downloads.Load(), encoder.starts())
	if err = b.Stop(ctx, access, session.ID); err != nil {
		t.Fatal(err)
	}
	if translate {
		inst, _ := a.frontends.registry.Instance("plex")
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/library/metadata/"+title.Key.String()+"?X-Plex-Token=test-owner", nil)
		req.Header.Set("X-Plex-Client-Identifier", device.ID)
		inst.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), langfeat.TranslatedSubtitleLabel) {
			t.Fatalf("translated subtitle escaped its playback session: %d %s", rec.Code, rec.Body.String())
		}
	}

}
