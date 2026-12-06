package plex

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// aiolibProbeSource adapts *aiolib.Library into frontend.ValidatedProbeSource
// for Plex tests, reading real persisted validated_releases.probe_json rows.
type aiolibProbeSource struct {
	lib     *aiolib.Library
	profile string
}

func (a aiolibProbeSource) ValidatedProbeInfo(ctx context.Context, _ *core.User, title *core.Title, _ core.ClientCaps) (core.MediaInfo, string, bool) {
	if a.lib == nil || title == nil {
		return core.MediaInfo{}, "", false
	}
	return a.lib.ReadyProbeForTitle(ctx, int64(title.Key), title.Season, title.Episode, a.profile)
}

// spyProbePlayback records any Prewarm / ProbeMetadata calls so tests prove
// validated titles serve cached probe_json without touching NNTP or indexers.
type spyProbePlayback struct {
	core.Playback
	prewarmCalls atomic.Int64
	probeCalls   atomic.Int64
}

func (p *spyProbePlayback) Prewarm(context.Context, *core.User, core.RatingKey, core.ClientCaps, core.PrewarmOptions) bool {
	p.prewarmCalls.Add(1)
	return true
}

func (p *spyProbePlayback) ProbeMetadata(context.Context, *core.User, core.RatingKey, core.ClientCaps) error {
	p.probeCalls.Add(1)
	return nil
}

func newValidatedProbeStore(t *testing.T) (*aiolib.Store, *aiolib.Library) {
	t.Helper()
	db, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	st, err := aiolib.NewStore(db, nil)
	if err != nil {
		t.Fatalf("aiolib.NewStore: %v", err)
	}
	return st, &aiolib.Library{Store: st}
}

func sampleValidatedProbeJSON(t *testing.T) string {
	t.Helper()
	p := aiolib.CachedProbe{
		FactsVersion: core.ProbeFactsVersion,
		Info: core.MediaInfo{
			Container:   "mkv",
			Duration:    139 * time.Minute,
			Size:        48 << 30,
			FileSize:    48 << 30,
			BitrateKbps: 18500,
			Streams: []core.StreamInfo{
				{Index: 0, Type: "video", Codec: "hevc", Profile: "main 10", Width: 3840, Height: 2160, BitDepth: 10, FrameRate: 23.976},
				{Index: 1, Type: "audio", Codec: "truehd", Channels: 8, Language: "eng", Title: "TrueHD 7.1", Default: true},
				{Index: 2, Type: "audio", Codec: "eac3", Channels: 6, Language: "jpn", Title: "Japanese 5.1"},
				{Index: 3, Type: "subtitle", Codec: "srt", Language: "eng", Title: "English", Default: true},
				{Index: 4, Type: "subtitle", Codec: "hdmv_pgs_subtitle", Language: "jpn", Title: "Japanese PGS"},
			},
		},
		FileName: "Fight.Club.1999.2160p.REMUX.mkv",
		FileSize: 48 << 30,
	}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal CachedProbe: %v", err)
	}
	return string(b)
}

func TestPlexMetadataAndDecisionServeCachedValidatedProbeWithoutNNTP(t *testing.T) {
	ctx := context.Background()
	st, lib := newValidatedProbeStore(t)

	saved, err := st.UpsertValidatedRelease(ctx, aiolib.ValidatedRelease{
		CatalogKey:     int64(fightClub.Key),
		ReleaseID:      "rel-fc-4k",
		ReleaseTitle:   "Fight.Club.1999.2160p.REMUX",
		Indexer:        "nzbgeek",
		QualityProfile: "4K",
		SizeBytes:      48 << 30,
		NZBBlobKey:     "blob:nzb-fc-4k",
		Status:         aiolib.ReleaseReady,
		ProbeJSON:      sampleValidatedProbeJSON(t),
	})
	if err != nil {
		t.Fatalf("UpsertValidatedRelease: %v", err)
	}

	probeSrc := aiolibProbeSource{lib: lib, profile: "4K"}
	f := newFixture(func(d *testServerDeps) {
		d.Host.ValidatedProbes = probeSrc
	})
	defer f.srv.Close()

	f.playback.info = core.MediaInfo{Estimated: true, Duration: fightClub.Runtime}
	f.playback.resolution = &core.Resolution{
		Title:   fightClub.Key,
		Release: core.Release{ID: "rel-fc-4k", Name: "Fight.Club.1999.2160p.REMUX", Size: 48 << 30},
	}
	spy := &spyProbePlayback{Playback: f.playback}
	f.srv.setPlayback(spy)

	// 1. Metadata detail call reports real codecs, audio/subtitle tracks,
	// duration, and bitrate without calling Prewarm or ProbeMetadata.
	req := httptest.NewRequest(http.MethodGet, "/library/metadata/"+fightClub.Key.String(), nil)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Plex-Token", ownerToken)
	req.Header.Set("X-Plex-Client-Identifier", "plex-client-1")
	req.Header.Set("X-Plex-Product", "Plex for Android (TV)")
	req.Header.Set("X-Plex-Platform", "Android")
	rec := httptest.NewRecorder()
	f.srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET metadata status = %d: %s", rec.Code, rec.Body.String())
	}

	type plexStreamDTO struct {
		StreamType int    `json:"streamType"`
		Codec      string `json:"codec"`
		Selected   bool   `json:"selected"`
	}
	type plexMediaDTO struct {
		VideoCodec      string `json:"videoCodec"`
		VideoResolution string `json:"videoResolution"`
		AudioCodec      string `json:"audioCodec"`
		AudioChannels   int    `json:"audioChannels"`
		Bitrate         int    `json:"bitrate"`
		Duration        int64  `json:"duration"`
		Part            []struct {
			Stream []plexStreamDTO `json:"Stream"`
		} `json:"Part"`
	}
	type plexMediaResp struct {
		MediaContainer struct {
			Metadata []struct {
				Media []plexMediaDTO `json:"Media"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	countDTOTracks := func(streams []plexStreamDTO) (audio, subs, selAudio int) {
		for _, st := range streams {
			switch st.StreamType {
			case 2:
				audio++
				if st.Selected {
					selAudio++
				}
			case 3:
				subs++
			}
		}
		return audio, subs, selAudio
	}
	var metaResp plexMediaResp
	if err := json.Unmarshal(rec.Body.Bytes(), &metaResp); err != nil {
		t.Fatalf("decode metadata JSON: %v", err)
	}
	if len(metaResp.MediaContainer.Metadata) != 1 || len(metaResp.MediaContainer.Metadata[0].Media) == 0 {
		t.Fatalf("expected 1 metadata item with Media, got %+v", metaResp.MediaContainer.Metadata)
	}
	media := metaResp.MediaContainer.Metadata[0].Media[0]
	if media.VideoCodec != "hevc" || media.VideoResolution != "4k" || media.AudioCodec != "truehd" || media.AudioChannels != 8 || media.Bitrate != 18500 {
		t.Fatalf("metadata Media = %+v, want hevc/4k/truehd/8ch/18500kbps", media)
	}
	if media.Duration != (139 * time.Minute).Milliseconds() {
		t.Fatalf("metadata duration = %d, want %d", media.Duration, (139 * time.Minute).Milliseconds())
	}
	if len(media.Part) != 1 {
		t.Fatalf("expected 1 Part, got %d", len(media.Part))
	}
	audio, subs, selAudio := countDTOTracks(media.Part[0].Stream)
	if audio != 2 || subs != 2 || selAudio != 1 {
		t.Fatalf("metadata streams: audio=%d subs=%d selAudio=%d, want 2/2/1", audio, subs, selAudio)
	}
	if spy.prewarmCalls.Load() != 0 || spy.probeCalls.Load() != 0 {
		t.Fatalf("validated metadata triggered cold probe: prewarm=%d probe=%d", spy.prewarmCalls.Load(), spy.probeCalls.Load())
	}

	// 2. Decision call hydrates from cached probe_json and reports exact codecs,
	// tracks, duration, and bitrate without cold NNTP probing.
	decReq := httptest.NewRequest(http.MethodGet,
		"/video/:/transcode/universal/decision?path=/library/metadata/"+fightClub.Key.String()+"&session=dec-1&directPlay=1&directStream=1&protocol=http",
		nil)
	decReq.Header.Set("Accept", "application/json")
	decReq.Header.Set("X-Plex-Token", ownerToken)
	decReq.Header.Set("X-Plex-Client-Identifier", "plex-client-1")
	decReq.Header.Set("X-Plex-Product", "Plex Web")
	decReq.Header.Set("X-Plex-Platform", "Chrome")
	decRec := httptest.NewRecorder()
	f.srv.ServeHTTP(decRec, decReq)
	if decRec.Code != http.StatusOK {
		t.Fatalf("GET decision status = %d: %s", decRec.Code, decRec.Body.String())
	}
	var decResp plexMediaResp
	if err := json.Unmarshal(decRec.Body.Bytes(), &decResp); err != nil {
		t.Fatalf("decode decision JSON: %v", err)
	}
	if len(decResp.MediaContainer.Metadata) != 1 || len(decResp.MediaContainer.Metadata[0].Media) == 0 {
		t.Fatalf("expected decision Media, got %+v", decResp.MediaContainer.Metadata)
	}
	dMedia := decResp.MediaContainer.Metadata[0].Media[0]
	if dMedia.VideoCodec != "hevc" || dMedia.VideoResolution != "4k" || dMedia.AudioCodec != "truehd" || dMedia.AudioChannels != 8 || dMedia.Bitrate != 18500 {
		t.Fatalf("decision Media = %+v, want hevc/4k/truehd/8ch/18500kbps", dMedia)
	}
	dAudio, dSubs, _ := countDTOTracks(dMedia.Part[0].Stream)
	if dAudio != 2 || dSubs != 2 {
		t.Fatalf("decision streams: audio=%d subs=%d, want 2/2", dAudio, dSubs)
	}

	// 3. When the validated release is decayed, Plex stops serving stale cached
	// probe_json and falls back to the normal estimated/probed path.
	if err := st.SetReleaseStatus(ctx, saved.ID, aiolib.ReleaseDecayed); err != nil {
		t.Fatalf("SetReleaseStatus: %v", err)
	}
	pr := &Request{User: &ownerUser, ClientID: "plex-client-2"}
	info, ps := f.srv.mediaInfoFor(ctx, pr, &fightClub)
	if ps != nil || !info.Estimated {
		t.Fatalf("after decay: ps=%v estimated=%v, want nil/true", ps != nil, info.Estimated)
	}
}

type validatedPlaybackShim struct {
	core.Playback
	src aiolibProbeSource
}

func (v *validatedPlaybackShim) ValidatedProbeInfo(ctx context.Context, user *core.User, title *core.Title, caps core.ClientCaps) (core.MediaInfo, string, bool) {
	return v.src.ValidatedProbeInfo(ctx, user, title, caps)
}

func TestPlexVariantsServeCachedValidatedProbeViaPlaybackSeam(t *testing.T) {
	ctx := context.Background()
	st, lib := newValidatedProbeStore(t)

	if _, err := st.UpsertValidatedRelease(ctx, aiolib.ValidatedRelease{
		CatalogKey:     int64(fightClub.Key),
		ReleaseID:      "rel-fc-auto",
		ReleaseTitle:   "Fight.Club.1999.2160p.REMUX",
		Indexer:        "nzbgeek",
		QualityProfile: "4K",
		SizeBytes:      48 << 30,
		NZBBlobKey:     "blob:nzb-fc-auto",
		Status:         aiolib.ReleaseReady,
		ProbeJSON:      sampleValidatedProbeJSON(t),
	}); err != nil {
		t.Fatalf("UpsertValidatedRelease: %v", err)
	}

	pb := &validatedPlaybackShim{
		Playback: &fakeVariantPlayback{fakePlayback: newFakePlayback(sampleInfo)},
		src:      aiolibProbeSource{lib: lib, profile: "4K"},
	}
	f := newVariantFixture(t, pb)
	pr := &Request{
		User:     &ownerUser,
		ClientID: "plex-shield-1",
		Product:  "Plex for Android (TV)",
		Platform: "Android",
		Device:   "SHIELD Android TV",
	}

	md := f.srv.metadata(ctx, pr, &fightClub, renderOpts{detail: true, media: true})
	if len(md.Media) != 3 {
		t.Fatalf("media count = %d, want 3 variants", len(md.Media))
	}
	autoMedia := md.Media[0]
	if autoMedia.VideoCodec != "hevc" || autoMedia.AudioCodec != "truehd" || autoMedia.AudioChannels != 8 {
		t.Fatalf("Auto variant Media = %+v, want hevc/truehd/8ch", autoMedia)
	}
	audio, subs, selAudio := countTracks(autoMedia.Part[0].Stream)
	if audio != 2 || subs != 2 || selAudio != 1 {
		t.Fatalf("Auto variant streams: audio=%d subs=%d selAudio=%d, want 2/2/1", audio, subs, selAudio)
	}
}
