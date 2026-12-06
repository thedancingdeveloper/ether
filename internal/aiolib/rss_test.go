package aiolib

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// Compile-time checks for RSS sync interfaces and adapters.
var (
	_ NZBDeleter       = (*BlobCacheNZBStore)(nil)
	_ NZBDeleter       = (*DurableNZBStore)(nil)
	_ BlobDeleter      = (*BlobCacheDeleter)(nil)
	_ QualityEvaluator = (*ProfileQualityEvaluator)(nil)
)

type fakeRSSFeed struct {
	name     string
	dailyCap int

	mu         sync.Mutex
	rssCalls   int
	fetchCalls int
	lastLimit  int
	items      []core.Release
	rssErr     error
	nzbs       map[string][]byte
	fetchErrs  map[string]error
}

func (f *fakeRSSFeed) Name() string  { return f.name }
func (f *fakeRSSFeed) DailyCap() int { return f.dailyCap }

func (f *fakeRSSFeed) FetchRSS(_ context.Context, limit int) ([]core.Release, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rssCalls++
	f.lastLimit = limit
	if f.rssErr != nil {
		return nil, f.rssErr
	}
	return append([]core.Release(nil), f.items...), nil
}

func (f *fakeRSSFeed) FetchNZB(_ context.Context, rel core.Release) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fetchCalls++
	if err, ok := f.fetchErrs[rel.ID]; ok {
		return nil, err
	}
	data, ok := f.nzbs[rel.ID]
	if !ok {
		return nil, core.ErrNotFound
	}
	return append([]byte(nil), data...), nil
}

func (f *fakeRSSFeed) counts() (rssCalls, fetchCalls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rssCalls, f.fetchCalls
}

type memNZBFullStore struct {
	mu      sync.Mutex
	blobs   map[string][]byte
	deleted []string
}

func newMemNZBFullStore() *memNZBFullStore {
	return &memNZBFullStore{blobs: make(map[string][]byte)}
}

func (m *memNZBFullStore) PutNZB(_ context.Context, releaseID string, data []byte) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := "nzb:" + releaseID
	m.blobs[key] = append([]byte(nil), data...)
	return key, nil
}

func (m *memNZBFullStore) GetNZB(_ context.Context, blobKey string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.blobs[blobKey]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), b...), nil
}

func (m *memNZBFullStore) DeleteNZB(_ context.Context, blobKey string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.blobs, blobKey)
	m.deleted = append(m.deleted, blobKey)
	return nil
}

func (m *memNZBFullStore) has(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.blobs[key]
	return ok
}

type memCacheBlobs struct {
	mu      sync.Mutex
	blobs   map[string][]byte
	deleted []string
}

func newMemCacheBlobs() *memCacheBlobs {
	return &memCacheBlobs{blobs: make(map[string][]byte)}
}

func (m *memCacheBlobs) put(key string, data []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.blobs[key] = append([]byte(nil), data...)
}

func (m *memCacheBlobs) DeleteBlob(_ context.Context, blobKey string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.blobs, blobKey)
	m.deleted = append(m.deleted, blobKey)
	return nil
}

func (m *memCacheBlobs) has(key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.blobs[key]
	return ok
}

func TestRSSMatchingMissingMoviesAndEpisodesMinimalCalls(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)

	// 1. Monitored missing movie (matched by title + year).
	if _, err := st.UpsertMonitor(ctx, Monitor{
		CatalogKey:     1001,
		MediaType:      MediaMovie,
		TMDBID:         693134,
		MonitorMode:    ModeAll,
		QualityProfile: "hd-1080",
	}); err != nil {
		t.Fatal(err)
	}
	// 2. Monitored missing movie matched by TMDB ID even with obfuscated name.
	if _, err := st.UpsertMonitor(ctx, Monitor{
		CatalogKey:     1002,
		MediaType:      MediaMovie,
		TMDBID:         872585,
		MonitorMode:    ModeAll,
		QualityProfile: "hd-1080",
	}); err != nil {
		t.Fatal(err)
	}
	// 3. Monitored show with 1 monitored missing episode, 1 unmonitored episode,
	//    and 1 monitored daily/air-date episode.
	if _, err := st.UpsertMonitor(ctx, Monitor{
		CatalogKey:     2001,
		MediaType:      MediaShow,
		TMDBID:         95396,
		TVDBID:         371980,
		MonitorMode:    ModeAll,
		QualityProfile: "hd-1080",
	}); err != nil {
		t.Fatal(err)
	}
	airDate := time.Date(2026, 11, 29, 0, 0, 0, 0, time.UTC).Unix()
	if err := st.SetEpisodeMonitors(ctx, []EpisodeMonitor{
		{CatalogKey: 2001, Season: 2, Episode: 5, Monitored: true},
		{CatalogKey: 2001, Season: 2, Episode: 6, Monitored: false},
		{CatalogKey: 2001, Season: 2, Episode: 7, Monitored: true, AirDate: airDate},
	}); err != nil {
		t.Fatal(err)
	}
	// 4. Unmonitored movie (ModeNone) must be ignored.
	if _, err := st.UpsertMonitor(ctx, Monitor{
		CatalogKey:     1099,
		MediaType:      MediaMovie,
		TMDBID:         999999,
		MonitorMode:    ModeNone,
		QualityProfile: "hd-1080",
	}); err != nil {
		t.Fatal(err)
	}

	meta := map[int64]MonitorMetadata{
		1001: {Title: "Dune: Part Two", Year: 2024},
		1002: {Title: "Oppenheimer", Year: 2023},
		2001: {Title: "Severance", Year: 2022},
		1099: {Title: "Ignored Movie", Year: 2024},
	}

	feed := &fakeRSSFeed{
		name:     "nzbgeek",
		dailyCap: 100,
		items: []core.Release{
			// Matches movie 1001 by title+year.
			{ID: "rel-dune", Indexer: "nzbgeek", Name: "Dune.Part.Two.2024.1080p.WEB-DL.DDP5.1.H.264-GRP", Size: 4 << 30},
			// Wrong year for movie 1001 -> must NOT match.
			{ID: "rel-dune-1984", Indexer: "nzbgeek", Name: "Dune.Part.Two.1984.1080p.BluRay-OLD", Size: 5 << 30},
			// Matches movie 1002 by reported TMDB ID despite obfuscated name.
			{ID: "rel-opp-obf", Indexer: "nzbgeek", Name: "f8a7c6b5d4e3123456.1080p.BluRay-OBF", Size: 6 << 30, TitleIDs: core.IDs{TMDB: 872585}},
			// Obfuscated without ID -> must NOT match.
			{ID: "rel-noise-obf", Indexer: "nzbgeek", Name: "a1b2c3d4e5f6999999.1080p.WEB-DL-OBF", Size: 3 << 30},
			// Matches S02E05 (monitored).
			{ID: "rel-sev-s02e05", Indexer: "nzbgeek", Name: "Severance.S02E05.1080p.WEB-DL.DDP5.1-NTb", Size: 2 << 30},
			// Matches S02E06 (unmonitored) -> must NOT match.
			{ID: "rel-sev-s02e06", Indexer: "nzbgeek", Name: "Severance.S02E06.1080p.WEB-DL.DDP5.1-NTb", Size: 2 << 30},
			// Matches S02E07 by air date (2026-11-29).
			{ID: "rel-sev-s02e07", Indexer: "nzbgeek", Name: "Severance.2026.11.29.1080p.WEB-DL-NTb", Size: 2 << 30},
			// Full season pack -> must NOT match single episode slots.
			{ID: "rel-sev-pack", Indexer: "nzbgeek", Name: "Severance.S02.COMPLETE.1080p.WEB-DL-PACK", Size: 20 << 30},
			// Non-video bait & ModeNone movie & passworded & torrent -> must NOT match.
			{ID: "rel-bait", Indexer: "nzbgeek", Name: "Dune.Part.Two.2024.1080p.mkv.exe", Size: 1 << 20},
			{ID: "rel-ignored", Indexer: "nzbgeek", Name: "Ignored.Movie.2024.1080p.WEB-DL-GRP", Size: 3 << 30},
			{ID: "rel-pw", Indexer: "nzbgeek", Name: "Severance.S02E05.1080p.BluRay-PW", Size: 3 << 30, Password: true},
			{ID: "rel-tor", Indexer: "nzbgeek", Name: "Severance.S02E05.2160p.BluRay-TOR", Size: 8 << 30, Protocol: core.ProtocolTorrent},
		},
		nzbs: map[string][]byte{
			"rel-dune":       []byte("nzb-dune"),
			"rel-opp-obf":    []byte("nzb-opp"),
			"rel-sev-s02e05": []byte("nzb-s02e05"),
			"rel-sev-s02e07": []byte("nzb-s02e07"),
		},
	}

	nzbStore := newMemNZBFullStore()
	validator := stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
		return Verdict{Status: StatusComplete}, nil
	}}

	syncer, err := NewRSSSyncer(RSSSyncDeps{
		Store:     st,
		Feeds:     StaticRSSFeeds(feed),
		Validator: validator,
		NZBStore:  nzbStore,
		Metadata: MonitorMetadataResolverFunc(func(_ context.Context, mon Monitor) (MonitorMetadata, error) {
			return meta[mon.CatalogKey], nil
		}),
	}, RSSSyncOptions{Now: clk.now})
	if err != nil {
		t.Fatalf("NewRSSSyncer: %v", err)
	}

	summary, err := syncer.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if summary.FeedsPolled != 1 {
		t.Fatalf("FeedsPolled = %d, want 1", summary.FeedsPolled)
	}
	if summary.Installed != 4 || summary.Upgraded != 0 || summary.Failed != 0 {
		t.Fatalf("summary = %+v, want Installed=4 Upgraded=0 Failed=0", summary)
	}

	// Only ONE RSS call for all 4 monitored titles/episodes, plus 4 NZB fetches.
	rssCalls, fetchCalls := feed.counts()
	if rssCalls != 1 || fetchCalls != 4 {
		t.Fatalf("feed calls = (%d rss, %d fetch), want (1, 4)", rssCalls, fetchCalls)
	}

	// Verify installed rows in validated_releases.
	for _, want := range []struct {
		key     int64
		s, e    int
		relID   string
		profile string
	}{
		{1001, 0, 0, "rel-dune", "hd-1080"},
		{1002, 0, 0, "rel-opp-obf", "hd-1080"},
		{2001, 2, 5, "rel-sev-s02e05", "hd-1080"},
		{2001, 2, 7, "rel-sev-s02e07", "hd-1080"},
	} {
		got, err := st.ReadyRelease(ctx, want.key, want.s, want.e, want.profile)
		if err != nil {
			t.Fatalf("ReadyRelease(%d, S%02dE%02d): %v", want.key, want.s, want.e, err)
		}
		if got.ReleaseID != want.relID {
			t.Fatalf("slot (%d, S%02dE%02d) ReleaseID = %q, want %q", want.key, want.s, want.e, got.ReleaseID, want.relID)
		}
		if got.CheckStage != 0 || got.NextCheckAt != clk.now().Add(DefaultInitialRecheckInterval).Unix() {
			t.Fatalf("slot (%d, S%02dE%02d) schedule = stage %d next %d", want.key, want.s, want.e, got.CheckStage, got.NextCheckAt)
		}
	}

	// Unmonitored episode S02E06 and ModeNone movie 1099 must NOT be stored.
	if _, err := st.GetValidatedRelease(ctx, 2001, 2, 6, "hd-1080"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unmonitored S02E06 should not be stored, err=%v", err)
	}
	if _, err := st.GetValidatedRelease(ctx, 1099, 0, 0, "hd-1080"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ModeNone movie 1099 should not be stored, err=%v", err)
	}
}

func TestRSSAtomicUpgradeSwapDropsOldBlobsAndStopsAtCutoff(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)

	// Set up real blobcache namespace for both NZBs and head/tail cache blobs.
	cache, err := blobcache.Open(t.TempDir(), blobcache.Options{SweepPeriod: -1})
	if err != nil {
		t.Fatalf("blobcache.Open: %v", err)
	}
	defer cache.Close()
	nzbNS := cache.Namespace("aiolib_nzb", blobcache.Quota{MaxBytes: 16 << 20})
	probeNS := cache.Namespace("aiolib_probe", blobcache.Quota{MaxBytes: 16 << 20})
	nzbStore, err := NewBlobCacheNZBStore(nzbNS)
	if err != nil {
		t.Fatal(err)
	}
	cacheDel, err := NewBlobCacheDeleter(probeNS)
	if err != nil {
		t.Fatal(err)
	}

	// Seed existing below-cutoff 720p HDTV release with NZB + head/tail blobs.
	oldNZBKey, err := nzbStore.PutNZB(ctx, "rel-old-720", []byte("old-720p-nzb-payload"))
	if err != nil {
		t.Fatal(err)
	}
	oldHeadRef, err := probeNS.Put(ctx, "head/rel-old-720", bytes.NewReader([]byte("old-head-bytes")), int64(len("old-head-bytes")))
	if err != nil {
		t.Fatal(err)
	}
	oldTailRef, err := probeNS.Put(ctx, "tail/rel-old-720", bytes.NewReader([]byte("old-tail-bytes")), int64(len("old-tail-bytes")))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := st.UpsertMonitor(ctx, Monitor{
		CatalogKey:     3001,
		MediaType:      MediaShow,
		TMDBID:         555,
		MonitorMode:    ModeAll,
		QualityProfile: "hd-cutoff-webdl",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEpisodeMonitors(ctx, []EpisodeMonitor{
		{CatalogKey: 3001, Season: 1, Episode: 3, Monitored: true},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey:     3001,
		Season:         1,
		Episode:        3,
		ReleaseID:      "rel-old-720",
		ReleaseTitle:   "Andor.S01E03.720p.HDTV.x264-OLD",
		Indexer:        "geek",
		QualityProfile: "hd-cutoff-webdl",
		SizeBytes:      800 << 20,
		NZBBlobKey:     oldNZBKey,
		Status:         ReleaseReady,
		ProbeJSON:      `{"video":"h264","height":720}`,
		HeadBlobKey:    oldHeadRef.String(),
		TailBlobKey:    oldTailRef.String(),
		CheckedAt:      clk.now().Add(-48 * time.Hour).Unix(),
		NextCheckAt:    clk.now().Add(5 * 24 * time.Hour).Unix(),
		CheckStage:     1,
	}); err != nil {
		t.Fatal(err)
	}

	// Policy: QualityOrder [bluray-1080, webdl-1080, hdtv-720], Cutoff = "webdl-1080".
	qual := NewProfileQualityEvaluator(map[string]QualityPolicy{
		"hd-cutoff-webdl": {
			Profile: core.QualityProfile{
				Name: "hd-cutoff-webdl",
				QualityOrder: []core.QualityItem{
					{Name: "BluRay-1080p", Qualities: []string{"bluray-1080"}},
					{Name: "WEB-DL-1080p", Qualities: []string{"webdl-1080", "webrip-1080"}},
					{Name: "HDTV-720p", Qualities: []string{"hdtv-720"}},
				},
			},
			Cutoff: "webdl-1080",
		},
	}, QualityPolicy{})

	// Poll 1: feed contains a lower-quality 720p HDTV (ignored) and a 1080p WEB-DL (upgrade!).
	feed := &fakeRSSFeed{
		name:     "geek",
		dailyCap: 100,
		items: []core.Release{
			{ID: "rel-same-720", Indexer: "geek", Name: "Andor.S01E03.720p.HDTV.x264-OTHER", Size: 900 << 20},
			{ID: "rel-up-webdl", Indexer: "geek", Name: "Andor.S01E03.1080p.WEB-DL.DDP5.1.H.264-NTb", Size: 2500 << 20},
		},
		nzbs: map[string][]byte{
			"rel-up-webdl": []byte("new-1080p-webdl-nzb-payload"),
		},
	}

	var newHeadKey, newTailKey string
	prober := ReleaseProberFunc(func(ctx context.Context, rel core.Release, _ []byte, _ Verdict) (ProbeResult, error) {
		hRef, err := probeNS.Put(ctx, "head/"+rel.ID, bytes.NewReader([]byte("new-head-bytes")), int64(len("new-head-bytes")))
		if err != nil {
			return ProbeResult{}, err
		}
		tRef, err := probeNS.Put(ctx, "tail/"+rel.ID, bytes.NewReader([]byte("new-tail-bytes")), int64(len("new-tail-bytes")))
		if err != nil {
			return ProbeResult{}, err
		}
		newHeadKey, newTailKey = hRef.String(), tRef.String()
		return ProbeResult{
			ProbeJSON:   `{"video":"h264","height":1080,"audio":"eac3"}`,
			HeadBlobKey: newHeadKey,
			TailBlobKey: newTailKey,
		}, nil
	})

	syncer, err := NewRSSSyncer(RSSSyncDeps{
		Store:      st,
		Feeds:      StaticRSSFeeds(feed),
		Validator:  stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) { return Verdict{Status: StatusRepairable}, nil }},
		NZBStore:   nzbStore,
		CacheBlobs: cacheDel,
		Prober:     prober,
		Quality:    qual,
		Metadata: MonitorMetadataResolverFunc(func(_ context.Context, _ Monitor) (MonitorMetadata, error) {
			return MonitorMetadata{Title: "Andor", Year: 2022}, nil
		}),
	}, RSSSyncOptions{Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}

	summary, err := syncer.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce #1: %v", err)
	}
	if summary.Upgraded != 1 || summary.Installed != 0 {
		t.Fatalf("summary #1 = %+v, want Upgraded=1", summary)
	}
	if len(summary.Results) != 1 || summary.Results[0].Outcome != RSSOutcomeUpgraded {
		t.Fatalf("results #1 = %+v", summary.Results)
	}
	if len(summary.Results[0].DroppedBlobs) != 3 {
		t.Fatalf("DroppedBlobs = %v, want 3 old blobs dropped (nzb+head+tail)", summary.Results[0].DroppedBlobs)
	}

	// Verify DB row atomically swapped.
	got, err := st.ReadyRelease(ctx, 3001, 1, 3, "hd-cutoff-webdl")
	if err != nil {
		t.Fatalf("ReadyRelease after upgrade: %v", err)
	}
	if got.ReleaseID != "rel-up-webdl" || !got.PAR2Repairable || got.CheckStage != 0 {
		t.Fatalf("upgraded row = %+v", got)
	}
	if got.ProbeJSON != `{"video":"h264","height":1080,"audio":"eac3"}` || got.HeadBlobKey != newHeadKey || got.TailBlobKey != newTailKey {
		t.Fatalf("upgraded probe metadata = %+v", got)
	}
	if got.NextCheckAt != clk.now().Add(DefaultInitialRecheckInterval).Unix() {
		t.Fatalf("NextCheckAt = %d, want %d", got.NextCheckAt, clk.now().Add(DefaultInitialRecheckInterval).Unix())
	}

	// Old .nzb and head/tail blobs must be deleted from blobcache; new ones present.
	if _, err := nzbStore.GetNZB(ctx, oldNZBKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old NZB blob should be dropped, err=%v", err)
	}
	if _, err := probeNS.Open(oldHeadRef); !errors.Is(err, blobcache.ErrNotFound) {
		t.Fatalf("old head blob should be dropped, err=%v", err)
	}
	if _, err := probeNS.Open(oldTailRef); !errors.Is(err, blobcache.ErrNotFound) {
		t.Fatalf("old tail blob should be dropped, err=%v", err)
	}
	if gotNZB, err := nzbStore.GetNZB(ctx, got.NZBBlobKey); err != nil || string(gotNZB) != "new-1080p-webdl-nzb-payload" {
		t.Fatalf("new NZB blob = (%q, %v)", string(gotNZB), err)
	}
	if f, err := probeNS.Open(blobcache.Ref(newHeadKey)); err != nil {
		t.Fatalf("new head blob missing: %v", err)
	} else {
		f.Close()
	}

	// Poll 2: even if a higher-tier 1080p BluRay arrives, the slot is ALREADY at
	// cutoff ("webdl-1080"), so 0 RSS calls and 0 upgrades should occur!
	feed.mu.Lock()
	feed.items = []core.Release{
		{ID: "rel-up-bluray", Indexer: "geek", Name: "Andor.S01E03.1080p.BluRay.x264-BR", Size: 5 << 30},
	}
	feed.nzbs["rel-up-bluray"] = []byte("bluray-nzb")
	feed.mu.Unlock()

	summary2, err := syncer.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce #2: %v", err)
	}
	if summary2.FeedsPolled != 0 || summary2.Upgraded != 0 {
		t.Fatalf("PollOnce #2 should skip polling when all monitored slots meet cutoff, got %+v", summary2)
	}
	rssCalls, fetchCalls := feed.counts()
	if rssCalls != 1 || fetchCalls != 1 {
		t.Fatalf("feed calls after cutoff = (%d rss, %d fetch), want (1, 1)", rssCalls, fetchCalls)
	}
}

func TestRSSFailedUpgradePreservesReadyReleaseAndBlocklists(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)

	nzbStore := newMemNZBFullStore()
	cacheBlobs := newMemCacheBlobs()
	oldNZBKey, err := nzbStore.PutNZB(ctx, "rel-existing-720", []byte("existing-720-nzb"))
	if err != nil {
		t.Fatal(err)
	}
	cacheBlobs.put("blob:old-head", []byte("head"))
	cacheBlobs.put("blob:old-tail", []byte("tail"))

	if _, err := st.UpsertMonitor(ctx, Monitor{
		CatalogKey:     4001,
		MediaType:      MediaMovie,
		TMDBID:         4242,
		MonitorMode:    ModeAll,
		QualityProfile: "uhd",
	}); err != nil {
		t.Fatal(err)
	}
	origChecked := clk.now().Add(-72 * time.Hour).Unix()
	origNext := clk.now().Add(4 * 24 * time.Hour).Unix()
	origRow, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey:     4001,
		Season:         0,
		Episode:        0,
		ReleaseID:      "rel-existing-720",
		ReleaseTitle:   "Arrival.2016.720p.WEB-DL.H264-ORIG",
		Indexer:        "geek",
		QualityProfile: "uhd",
		SizeBytes:      2 << 30,
		NZBBlobKey:     oldNZBKey,
		Status:         ReleaseReady,
		ProbeJSON:      `{"video":"h264","height":720}`,
		HeadBlobKey:    "blob:old-head",
		TailBlobKey:    "blob:old-tail",
		CheckedAt:      origChecked,
		NextCheckAt:    origNext,
		CheckStage:     1,
	})
	if err != nil {
		t.Fatal(err)
	}

	qual := NewProfileQualityEvaluator(map[string]QualityPolicy{
		"uhd": {Cutoff: "remux-2160"},
	}, QualityPolicy{})
	bl := newFakeBlocklist()

	// Two upgrade candidates:
	// 1) 2160p Remux -> fails STAT+PAR2 (unrepairable) -> must be blocklisted
	// 2) 1080p BluRay -> passes STAT+PAR2, fails container probe (ErrProbeRejected) -> must be blocklisted + staged probe blobs cleaned
	feed := &fakeRSSFeed{
		name:     "geek",
		dailyCap: 100,
		items: []core.Release{
			{ID: "rel-bad-stat", Indexer: "geek", Name: "Arrival.2016.2160p.UHD.BluRay.REMUX.HEVC-BAD1", Size: 40 << 30},
			{ID: "rel-bad-probe", Indexer: "geek", Name: "Arrival.2016.1080p.BluRay.x264-BAD2", Size: 12 << 30},
		},
		nzbs: map[string][]byte{
			"rel-bad-stat":  []byte("bad-stat-nzb"),
			"rel-bad-probe": []byte("bad-probe-nzb"),
		},
	}

	validator := stubValidator{fn: func(_ context.Context, data []byte) (Verdict, error) {
		if string(data) == "bad-stat-nzb" {
			return Verdict{Status: StatusUnrepairable, Reason: "insufficient par2 recovery blocks"}, nil
		}
		return Verdict{Status: StatusComplete}, nil
	}}
	prober := ReleaseProberFunc(func(_ context.Context, rel core.Release, _ []byte, _ Verdict) (ProbeResult, error) {
		// Simulate writing a staged head blob before discovering encryption.
		cacheBlobs.put("blob:staged-bad-head", []byte("corrupt"))
		return ProbeResult{HeadBlobKey: "blob:staged-bad-head"}, fmt.Errorf("%w: encrypted rar", ErrProbeRejected)
	})

	syncer, err := NewRSSSyncer(RSSSyncDeps{
		Store:      st,
		Feeds:      StaticRSSFeeds(feed),
		Validator:  validator,
		NZBStore:   nzbStore,
		CacheBlobs: cacheBlobs,
		Prober:     prober,
		Blocklist:  bl,
		Quality:    qual,
		Metadata: MonitorMetadataResolverFunc(func(_ context.Context, _ Monitor) (MonitorMetadata, error) {
			return MonitorMetadata{Title: "Arrival", Year: 2016}, nil
		}),
	}, RSSSyncOptions{Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}

	summary, err := syncer.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce #1: %v", err)
	}
	if summary.Upgraded != 0 || summary.FailedPreserved != 1 {
		t.Fatalf("summary #1 = %+v, want Upgraded=0 FailedPreserved=1", summary)
	}
	if len(summary.Results) != 1 || summary.Results[0].Outcome != RSSOutcomeFailedPreserved {
		t.Fatalf("results #1 = %+v", summary.Results)
	}
	if summary.Results[0].CandidatesTried != 2 {
		t.Fatalf("CandidatesTried = %d, want 2", summary.Results[0].CandidatesTried)
	}

	// Both failed upgrades must be blocklisted in resolver_bad.
	for _, badID := range []string{"rel-bad-stat", "rel-bad-probe"} {
		blocked, _ := bl.ReleaseBlocked(ctx, badID)
		if !blocked {
			t.Fatalf("failed upgrade %q was not blocklisted", badID)
		}
	}

	// Staged bad probe blob must be cleaned up.
	if cacheBlobs.has("blob:staged-bad-head") {
		t.Fatal("staged bad probe blob should have been cleaned up on probe rejection")
	}

	// Existing ready release row and ALL its blobs must be 100% preserved!
	got, err := st.ReadyRelease(ctx, 4001, 0, 0, "uhd")
	if err != nil {
		t.Fatalf("existing ready release lost after failed upgrade: %v", err)
	}
	if got != origRow {
		t.Fatalf("existing ready release mutated:\n got: %+v\nwant: %+v", got, origRow)
	}
	if !nzbStore.has(oldNZBKey) || !cacheBlobs.has("blob:old-head") || !cacheBlobs.has("blob:old-tail") {
		t.Fatal("existing ready release blobs were disturbed on failed upgrade")
	}

	// Second poll with the same RSS items must skip both blocklisted candidates
	// with 0 new NZB fetches!
	summary2, err := syncer.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce #2: %v", err)
	}
	if len(summary2.Results) != 1 || summary2.Results[0].Outcome != RSSOutcomeSkipped || summary2.Results[0].CandidatesSkippedBlocked != 2 {
		t.Fatalf("PollOnce #2 results = %+v, want skipped with 2 blocked", summary2.Results)
	}
	_, fetchCalls := feed.counts()
	if fetchCalls != 2 {
		t.Fatalf("fetchCalls = %d, want 2 (no refetch of blocklisted candidates)", fetchCalls)
	}
}

func TestRSSUpgradeFallbackToSecondCandidateAfterFirstFails(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)

	nzbStore := newMemNZBFullStore()
	oldNZBKey, _ := nzbStore.PutNZB(ctx, "rel-720", []byte("720-nzb"))

	if _, err := st.UpsertMonitor(ctx, Monitor{
		CatalogKey:     4100,
		MediaType:      MediaMovie,
		TMDBID:         777,
		MonitorMode:    ModeAll,
		QualityProfile: "hd",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey:     4100,
		ReleaseID:      "rel-720",
		ReleaseTitle:   "Heat.1995.720p.HDTV-OLD",
		Indexer:        "geek",
		QualityProfile: "hd",
		NZBBlobKey:     oldNZBKey,
		Status:         ReleaseReady,
		NextCheckAt:    clk.now().Add(24 * time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	bl := newFakeBlocklist()
	feed := &fakeRSSFeed{
		name:     "geek",
		dailyCap: 100,
		items: []core.Release{
			// Listed lower-first in RSS, but ranker tries 1080p BluRay BEFORE 1080p WEB-DL.
			{ID: "rel-good-webdl", Indexer: "geek", Name: "Heat.1995.1080p.WEB-DL-GOOD", Size: 4 << 30},
			{ID: "rel-bad-bluray", Indexer: "geek", Name: "Heat.1995.1080p.BluRay-BAD", Size: 10 << 30},
		},
		nzbs: map[string][]byte{
			"rel-bad-bluray": []byte("bad-bluray"),
			"rel-good-webdl": []byte("good-webdl"),
		},
	}

	var order []string
	validator := stubValidator{fn: func(_ context.Context, data []byte) (Verdict, error) {
		order = append(order, string(data))
		if string(data) == "bad-bluray" {
			return Verdict{Status: StatusUnrepairable, Reason: "missing articles"}, nil
		}
		return Verdict{Status: StatusComplete}, nil
	}}

	syncer, err := NewRSSSyncer(RSSSyncDeps{
		Store:     st,
		Feeds:     StaticRSSFeeds(feed),
		Validator: validator,
		NZBStore:  nzbStore,
		Blocklist: bl,
		Quality:   NewProfileQualityEvaluator(map[string]QualityPolicy{"hd": {Cutoff: "bluray-1080"}}, QualityPolicy{}),
		Metadata: MonitorMetadataResolverFunc(func(_ context.Context, _ Monitor) (MonitorMetadata, error) {
			return MonitorMetadata{Title: "Heat", Year: 1995}, nil
		}),
	}, RSSSyncOptions{Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}

	summary, err := syncer.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if summary.Upgraded != 1 {
		t.Fatalf("summary = %+v, want Upgraded=1", summary)
	}
	if len(order) != 2 || order[0] != "bad-bluray" || order[1] != "good-webdl" {
		t.Fatalf("validation order = %v, want [bad-bluray good-webdl]", order)
	}
	if blocked, _ := bl.ReleaseBlocked(ctx, "rel-bad-bluray"); !blocked {
		t.Fatal("failed higher-tier candidate rel-bad-bluray should be blocklisted")
	}
	got, err := st.ReadyRelease(ctx, 4100, 0, 0, "hd")
	if err != nil || got.ReleaseID != "rel-good-webdl" {
		t.Fatalf("ReadyRelease = (%+v, %v), want rel-good-webdl", got, err)
	}
	if nzbStore.has(oldNZBKey) {
		t.Fatal("old 720p NZB should be dropped after upgrade to rel-good-webdl")
	}
}

func TestRSSConcurrentConflictRollsBackNewBlobsAndPreservesWinner(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)

	nzbStore := newMemNZBFullStore()
	cacheBlobs := newMemCacheBlobs()
	oldNZBKey, _ := nzbStore.PutNZB(ctx, "rel-v1", []byte("v1-nzb"))
	winNZBKey, _ := nzbStore.PutNZB(ctx, "rel-concurrent-winner", []byte("winner-nzb"))

	if _, err := st.UpsertMonitor(ctx, Monitor{
		CatalogKey:     4200,
		MediaType:      MediaMovie,
		TMDBID:         888,
		MonitorMode:    ModeAll,
		QualityProfile: "hd",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey:     4200,
		ReleaseID:      "rel-v1",
		ReleaseTitle:   "Alien.1979.720p.HDTV-V1",
		Indexer:        "geek",
		QualityProfile: "hd",
		NZBBlobKey:     oldNZBKey,
		Status:         ReleaseReady,
		NextCheckAt:    clk.now().Add(24 * time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	bl := newFakeBlocklist()
	feed := &fakeRSSFeed{
		name:     "geek",
		dailyCap: 100,
		items: []core.Release{
			{ID: "rel-v2-rss", Indexer: "geek", Name: "Alien.1979.1080p.WEB-DL-V2", Size: 4 << 30},
		},
		nzbs: map[string][]byte{
			"rel-v2-rss": []byte("v2-rss-nzb"),
		},
	}

	// Simulate another worker upgrading the slot while RSSSyncer is validating.
	validator := stubValidator{fn: func(vctx context.Context, _ []byte) (Verdict, error) {
		if _, err := st.UpsertValidatedRelease(vctx, ValidatedRelease{
			CatalogKey:     4200,
			ReleaseID:      "rel-concurrent-winner",
			ReleaseTitle:   "Alien.1979.1080p.BluRay-WIN",
			Indexer:        "manual",
			QualityProfile: "hd",
			NZBBlobKey:     winNZBKey,
			Status:         ReleaseReady,
			NextCheckAt:    clk.now().Add(24 * time.Hour).Unix(),
		}); err != nil {
			return Verdict{}, err
		}
		return Verdict{Status: StatusComplete}, nil
	}}
	prober := ReleaseProberFunc(func(_ context.Context, _ core.Release, _ []byte, _ Verdict) (ProbeResult, error) {
		cacheBlobs.put("blob:v2-head", []byte("h"))
		cacheBlobs.put("blob:v2-tail", []byte("t"))
		return ProbeResult{HeadBlobKey: "blob:v2-head", TailBlobKey: "blob:v2-tail"}, nil
	})

	syncer, err := NewRSSSyncer(RSSSyncDeps{
		Store:      st,
		Feeds:      StaticRSSFeeds(feed),
		Validator:  validator,
		NZBStore:   nzbStore,
		CacheBlobs: cacheBlobs,
		Prober:     prober,
		Blocklist:  bl,
		Metadata: MonitorMetadataResolverFunc(func(_ context.Context, _ Monitor) (MonitorMetadata, error) {
			return MonitorMetadata{Title: "Alien", Year: 1979}, nil
		}),
	}, RSSSyncOptions{Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}

	summary, err := syncer.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if len(summary.Results) != 1 || summary.Results[0].Outcome != RSSOutcomeConflict {
		t.Fatalf("results = %+v, want RSSOutcomeConflict", summary.Results)
	}
	// Concurrent winner must remain intact.
	got, err := st.ReadyRelease(ctx, 4200, 0, 0, "hd")
	if err != nil || got.ReleaseID != "rel-concurrent-winner" {
		t.Fatalf("ReadyRelease = (%+v, %v), want rel-concurrent-winner", got, err)
	}
	// Newly staged blobs from the losing RSS swap must be rolled back.
	if nzbStore.has("nzb:rel-v2-rss") || cacheBlobs.has("blob:v2-head") || cacheBlobs.has("blob:v2-tail") {
		t.Fatal("losing swap's newly staged blobs should be cleaned up on conflict")
	}
	// Conflict must NOT blocklist rel-v2-rss.
	if blocked, _ := bl.ReleaseBlocked(ctx, "rel-v2-rss"); blocked {
		t.Fatal("concurrent conflict must not blocklist valid release")
	}
}

func TestRSSRespectsPerIndexerDailyBudgetAndInteractiveReserve(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)

	if _, err := st.UpsertMonitor(ctx, Monitor{
		CatalogKey:     5001,
		MediaType:      MediaMovie,
		TMDBID:         1234,
		MonitorMode:    ModeAll,
		QualityProfile: "hd",
	}); err != nil {
		t.Fatal(err)
	}

	// Indexer A: DailyCap=5, InteractiveReserve=0.20 => BackgroundLimit=4.
	// Pre-consume 3 background calls -> 1 call left (enough for RSS poll, NOT for NZB fetch).
	// Indexer B: DailyCap=5, pre-consume 4 background calls -> 0 calls left (RSS skipped!).
	// Indexer C: DailyCap=10, 0 calls used -> polls RSS and fetches NZB via fallback!
	for i := 0; i < 3; i++ {
		if ok, err := st.TryReserveBackgroundCapped(ctx, "idx-a", 5, 0.20); err != nil || !ok {
			t.Fatalf("seed idx-a #%d: (%v, %v)", i, ok, err)
		}
	}
	for i := 0; i < 4; i++ {
		if ok, err := st.TryReserveBackgroundCapped(ctx, "idx-b", 5, 0.20); err != nil || !ok {
			t.Fatalf("seed idx-b #%d: (%v, %v)", i, ok, err)
		}
	}

	feedA := &fakeRSSFeed{
		name:     "idx-a",
		dailyCap: 5,
		items: []core.Release{
			{ID: "rel-a", Indexer: "idx-a", Name: "Blade.Runner.1982.1080p.BluRay-GRP", Size: 8 << 30},
		},
		nzbs: map[string][]byte{"rel-a": []byte("nzb-from-a")},
	}
	feedB := &fakeRSSFeed{
		name:     "idx-b",
		dailyCap: 5,
		items: []core.Release{
			{ID: "rel-b", Indexer: "idx-b", Name: "Blade.Runner.1982.1080p.BluRay-OTHER", Size: 8 << 30},
		},
	}
	feedC := &fakeRSSFeed{
		name:     "idx-c",
		dailyCap: 10,
		items: []core.Release{
			// Same release name+size as idx-a -> merged as fallback copy on idx-c!
			{ID: "rel-c", Indexer: "idx-c", Name: "Blade.Runner.1982.1080p.BluRay-GRP", Size: 8 << 30},
		},
		nzbs: map[string][]byte{"rel-c": []byte("nzb-from-c")},
	}

	nzbStore := newMemNZBFullStore()
	syncer, err := NewRSSSyncer(RSSSyncDeps{
		Store:     st,
		Feeds:     StaticRSSFeeds(feedA, feedB, feedC),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) { return Verdict{Status: StatusComplete}, nil }},
		NZBStore:  nzbStore,
		Metadata: MonitorMetadataResolverFunc(func(_ context.Context, _ Monitor) (MonitorMetadata, error) {
			return MonitorMetadata{Title: "Blade Runner", Year: 1982}, nil
		}),
	}, RSSSyncOptions{
		InteractiveReserve: 0.20,
		Now:                clk.now,
	})
	if err != nil {
		t.Fatal(err)
	}

	summary, err := syncer.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if summary.FeedsPolled != 2 || summary.BudgetExhausted != 1 || summary.Installed != 1 {
		t.Fatalf("summary = %+v, want FeedsPolled=2 BudgetExhausted=1 Installed=1", summary)
	}

	// idx-b was completely skipped (0 RSS, 0 fetch).
	if rssB, fetchB := feedB.counts(); rssB != 0 || fetchB != 0 {
		t.Fatalf("idx-b calls = (%d, %d), want (0, 0)", rssB, fetchB)
	}
	// idx-a used its 4th and final background call on FetchRSS; FetchNZB had to
	// fall back to idx-c so idx-a's interactive reserve (1 call) stays untouched!
	if rssA, fetchA := feedA.counts(); rssA != 1 || fetchA != 0 {
		t.Fatalf("idx-a calls = (%d, %d), want (1, 0)", rssA, fetchA)
	}
	if rssC, fetchC := feedC.counts(); rssC != 1 || fetchC != 1 {
		t.Fatalf("idx-c calls = (%d, %d), want (1, 1)", rssC, fetchC)
	}
	usageA, _ := st.BudgetFor(ctx, "idx-a")
	if usageA.BackgroundCalls != 4 {
		t.Fatalf("idx-a BackgroundCalls = %d, want 4 (interactive reserve protected)", usageA.BackgroundCalls)
	}
}

func TestRSSSharedBlobNotDeletedWhenStillReferenced(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)

	nzbStore := newMemNZBFullStore()
	sharedKey, _ := nzbStore.PutNZB(ctx, "rel-shared-pack", []byte("shared-multi-ep-nzb"))

	if _, err := st.UpsertMonitor(ctx, Monitor{
		CatalogKey:     6001,
		MediaType:      MediaShow,
		TMDBID:         6001,
		MonitorMode:    ModeAll,
		QualityProfile: "hd",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEpisodeMonitors(ctx, []EpisodeMonitor{
		{CatalogKey: 6001, Season: 1, Episode: 1, Monitored: true},
		{CatalogKey: 6001, Season: 1, Episode: 2, Monitored: true},
	}); err != nil {
		t.Fatal(err)
	}
	// Both E01 and E02 point to the same multi-episode NZB blob key.
	for _, ep := range []int{1, 2} {
		if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
			CatalogKey:     6001,
			Season:         1,
			Episode:        ep,
			ReleaseID:      "rel-shared-pack",
			ReleaseTitle:   "Lost.S01E01E02.720p.HDTV-SHARED",
			Indexer:        "geek",
			QualityProfile: "hd",
			NZBBlobKey:     sharedKey,
			Status:         ReleaseReady,
			NextCheckAt:    clk.now().Add(24 * time.Hour).Unix(),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Only E01 upgrades; E02 still references sharedKey!
	feed := &fakeRSSFeed{
		name:     "geek",
		dailyCap: 100,
		items: []core.Release{
			{ID: "rel-e01-1080", Indexer: "geek", Name: "Lost.S01E01.1080p.BluRay-UP", Size: 4 << 30},
		},
		nzbs: map[string][]byte{"rel-e01-1080": []byte("e01-1080-nzb")},
	}
	syncer, err := NewRSSSyncer(RSSSyncDeps{
		Store:     st,
		Feeds:     StaticRSSFeeds(feed),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) { return Verdict{Status: StatusComplete}, nil }},
		NZBStore:  nzbStore,
		Metadata: MonitorMetadataResolverFunc(func(_ context.Context, _ Monitor) (MonitorMetadata, error) {
			return MonitorMetadata{Title: "Lost", Year: 2004}, nil
		}),
	}, RSSSyncOptions{Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}

	summary, err := syncer.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if summary.Upgraded != 1 {
		t.Fatalf("summary = %+v, want Upgraded=1", summary)
	}
	if !nzbStore.has(sharedKey) {
		t.Fatal("shared NZB blob was deleted even though S01E02 still references it")
	}
}

func TestRSSProperRepackUpgradeAndDurableNZBDelete(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)

	durable, err := blobcache.OpenDurableStore(t.TempDir(), nil, nil)
	if err != nil {
		t.Fatalf("OpenDurableStore: %v", err)
	}
	nzbStore, err := NewDurableNZBStore(durable, "aio_library")
	if err != nil {
		t.Fatal(err)
	}
	oldKey, err := nzbStore.PutNZB(ctx, "rel-orig", []byte("orig-webdl-nzb"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := st.UpsertMonitor(ctx, Monitor{
		CatalogKey:     6100,
		MediaType:      MediaMovie,
		TMDBID:         6100,
		MonitorMode:    ModeAll,
		QualityProfile: "hd",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey:     6100,
		ReleaseID:      "rel-orig",
		ReleaseTitle:   "Parasite.2019.1080p.WEB-DL.H.264-ORIG",
		Indexer:        "geek",
		QualityProfile: "hd",
		NZBBlobKey:     oldKey,
		Status:         ReleaseReady,
		NextCheckAt:    clk.now().Add(24 * time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}

	feed := &fakeRSSFeed{
		name:     "geek",
		dailyCap: 100,
		items: []core.Release{
			{ID: "rel-proper", Indexer: "geek", Name: "Parasite.2019.PROPER.1080p.WEB-DL.H.264-GRP", Size: 4 << 30},
		},
		nzbs: map[string][]byte{"rel-proper": []byte("proper-webdl-nzb")},
	}
	syncer, err := NewRSSSyncer(RSSSyncDeps{
		Store:     st,
		Feeds:     StaticRSSFeeds(feed),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) { return Verdict{Status: StatusComplete}, nil }},
		NZBStore:  nzbStore,
		Quality: NewProfileQualityEvaluator(map[string]QualityPolicy{
			"hd": {Cutoff: "bluray-1080", AllowProperRepackUpgrades: true},
		}, QualityPolicy{}),
		Metadata: MonitorMetadataResolverFunc(func(_ context.Context, _ Monitor) (MonitorMetadata, error) {
			return MonitorMetadata{Title: "Parasite", Year: 2019}, nil
		}),
	}, RSSSyncOptions{Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}

	summary, err := syncer.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if summary.Upgraded != 1 {
		t.Fatalf("summary = %+v, want Upgraded=1", summary)
	}
	if _, err := nzbStore.GetNZB(ctx, oldKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old durable NZB should have been deleted, err=%v", err)
	}
}

func TestRSSRunLoopWakeYieldAndCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, clk := newTestStore(t)

	if _, err := st.UpsertMonitor(ctx, Monitor{
		CatalogKey:     7001,
		MediaType:      MediaMovie,
		TMDBID:         7001,
		MonitorMode:    ModeAll,
		QualityProfile: "hd",
	}); err != nil {
		t.Fatal(err)
	}

	var playing atomic.Bool
	playing.Store(true)
	var polls atomic.Int64
	doneCh := make(chan struct{}, 1)

	feed := &fakeRSSFeed{
		name:     "geek",
		dailyCap: 100,
		items: []core.Release{
			{ID: "rel-run", Indexer: "geek", Name: "Interstellar.2014.1080p.BluRay-GRP", Size: 10 << 30},
		},
		nzbs: map[string][]byte{"rel-run": []byte("interstellar-nzb")},
	}
	nzbStore := newMemNZBFullStore()
	syncer, err := NewRSSSyncer(RSSSyncDeps{
		Store: st,
		Feeds: StaticRSSFeeds(feed),
		Validator: stubValidator{fn: func(_ context.Context, _ []byte) (Verdict, error) {
			polls.Add(1)
			select {
			case doneCh <- struct{}{}:
			default:
			}
			return Verdict{Status: StatusComplete}, nil
		}},
		NZBStore:       nzbStore,
		PlaybackActive: playing.Load,
		Metadata: MonitorMetadataResolverFunc(func(_ context.Context, _ Monitor) (MonitorMetadata, error) {
			return MonitorMetadata{Title: "Interstellar", Year: 2014}, nil
		}),
	}, RSSSyncOptions{
		PollInterval:    time.Hour,
		PlaybackBackoff: time.Hour,
		Now:             clk.now,
	})
	if err != nil {
		t.Fatal(err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- syncer.Run(ctx) }()

	// While playback is active, initial pass yields without polling RSS.
	time.Sleep(25 * time.Millisecond)
	if rssCalls, _ := feed.counts(); rssCalls != 0 {
		t.Fatalf("expected 0 RSS polls while playback active, got %d", rssCalls)
	}

	// Stop playback and Wake() -> RSS poll executes immediately!
	playing.Store(false)
	syncer.Wake()

	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Run loop to poll after Wake")
	}

	// Wait for the poll pass to finish persisting the validated release before
	// cancelling the Run loop context.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := st.ReadyRelease(context.Background(), 7001, 0, 0, "hd"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("ReadyRelease after Wake: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run returned %v, want context.Canceled", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Run to exit on cancel")
	}
	if _, err := st.ReadyRelease(context.Background(), 7001, 0, 0, "hd"); err != nil {
		t.Fatalf("ReadyRelease after Run: %v", err)
	}
}

func TestRSSNewznabAndNNTPEndToEnd(t *testing.T) {
	ctx := context.Background()
	st, clk := newTestStore(t)

	// Start real in-process NNTP server and post complete articles for two NZBs,
	// and a third NZB with a missing article so its upgrade fails STAT+PAR2.
	srv := nntptest.Start(t, nntptest.Options{})
	epPost, err := srv.Post(map[string][]byte{"Severance.S02E01.mkv": makePayload(4*256, 1)}, 256, nntptest.PostOptions{})
	if err != nil {
		t.Fatalf("Post ep: %v", err)
	}
	upPost, err := srv.Post(map[string][]byte{"Matrix.1999.mkv": makePayload(4*256, 2)}, 256, nntptest.PostOptions{})
	if err != nil {
		t.Fatalf("Post up: %v", err)
	}
	badPost, err := srv.Post(map[string][]byte{"Inception.2010.mkv": makePayload(4*256, 3)}, 256, nntptest.PostOptions{})
	if err != nil {
		t.Fatalf("Post bad: %v", err)
	}
	badFile := postedFileByName(t, badPost, "Inception.2010.mkv")
	srv.Remove(badFile.Segments[0].MessageID)

	epNZB := epPost.NZB
	upNZB := upPost.NZB
	badNZB := badPost.NZB

	var (
		rssHTTPCount atomic.Int64
		nzbHTTPCount atomic.Int64
	)
	var baseURL string
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("t") {
		case "caps":
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?>
<caps>
  <limits max="100" default="100"/>
  <searching><search available="yes"/><tv-search available="yes"/><movie-search available="yes"/></searching>
  <categories>
    <category id="2000" name="Movies"/>
    <category id="5000" name="TV"/>
  </categories>
</caps>`))
		case "search":
			rssHTTPCount.Add(1)
			w.Header().Set("Content-Type", "application/xml")
			_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/">
  <channel>
    <item>
      <title>Severance.S02E01.1080p.WEB-DL.DDP5.1-NTb</title>
      <guid>guid-ep-1</guid>
      <link>%s/api?t=get&amp;id=ep1</link>
      <pubDate>Mon, 30 Nov 2026 20:00:00 +0000</pubDate>
      <enclosure url="%s/api?t=get&amp;id=ep1" length="2147483648" type="application/x-nzb"/>
      <newznab:attr name="category" value="5040"/>
      <newznab:attr name="tvdbid" value="371980"/>
    </item>
    <item>
      <title>Matrix.1999.1080p.BluRay.x264-GOOD</title>
      <guid>guid-movie-good</guid>
      <link>%s/api?t=get&amp;id=up1</link>
      <pubDate>Mon, 30 Nov 2026 20:05:00 +0000</pubDate>
      <enclosure url="%s/api?t=get&amp;id=up1" length="8589934592" type="application/x-nzb"/>
      <newznab:attr name="category" value="2040"/>
      <newznab:attr name="tmdbid" value="603"/>
    </item>
    <item>
      <title>Inception.2010.1080p.BluRay.x264-MISSING</title>
      <guid>guid-movie-bad</guid>
      <link>%s/api?t=get&amp;id=bad1</link>
      <pubDate>Mon, 30 Nov 2026 20:10:00 +0000</pubDate>
      <enclosure url="%s/api?t=get&amp;id=bad1" length="9663676416" type="application/x-nzb"/>
      <newznab:attr name="category" value="2040"/>
      <newznab:attr name="tmdbid" value="27205"/>
    </item>
  </channel>
</rss>`, baseURL, baseURL, baseURL, baseURL, baseURL, baseURL)
		case "get":
			nzbHTTPCount.Add(1)
			w.Header().Set("Content-Type", "application/x-nzb")
			switch r.URL.Query().Get("id") {
			case "ep1":
				_, _ = w.Write(epNZB)
			case "up1":
				_, _ = w.Write(upNZB)
			case "bad1":
				_, _ = w.Write(badNZB)
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer httpSrv.Close()
	baseURL = httpSrv.URL

	// Wire real newznab.Manager backed by an isolated migrated DB.
	nbDB, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = nbDB.Close() })
	mgr := newznab.NewManager(nbDB, []config.Indexer{
		{
			Name:       "TestNab",
			URL:        httpSrv.URL,
			APIKey:     "test-key",
			Enabled:    true,
			DailyLimit: 50,
		},
	}, newznab.Options{HTTPClient: httpSrv.Client()})
	defer mgr.Close()

	// Wire real usenet.Fetcher + Validator.
	fetcher := newTestFetcher(t, []config.UsenetProvider{srv.Provider("local-nntp", 2)}, usenet.Options{Retries: 0})
	validator, err := NewValidator(fetcher, ValidatorOptions{Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}

	// Real blobcache NZB store.
	nzbStore, _ := newTestBlobNZBStore(t)
	oldMatrixKey, _ := nzbStore.PutNZB(ctx, "old-matrix-720", []byte("old-matrix-nzb"))
	oldIncepKey, _ := nzbStore.PutNZB(ctx, "old-incep-720", []byte("old-incep-nzb"))

	// Seed monitors:
	// 1) Missing episode Severance S02E01
	// 2) Below-cutoff movie Matrix (720p -> upgrades to 1080p BluRay)
	// 3) Below-cutoff movie Inception (720p -> upgrade fails STAT, preserved!)
	if _, err := st.UpsertMonitor(ctx, Monitor{CatalogKey: 8001, MediaType: MediaShow, TMDBID: 95396, TVDBID: 371980, MonitorMode: ModeAll, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetEpisodeMonitors(ctx, []EpisodeMonitor{{CatalogKey: 8001, Season: 2, Episode: 1, Monitored: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertMonitor(ctx, Monitor{CatalogKey: 8002, MediaType: MediaMovie, TMDBID: 603, MonitorMode: ModeAll, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey: 8002, ReleaseID: "old-matrix-720", ReleaseTitle: "Matrix.1999.720p.HDTV-OLD",
		Indexer: "TestNab", QualityProfile: "hd", NZBBlobKey: oldMatrixKey, Status: ReleaseReady,
		NextCheckAt: clk.now().Add(24 * time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertMonitor(ctx, Monitor{CatalogKey: 8003, MediaType: MediaMovie, TMDBID: 27205, MonitorMode: ModeAll, QualityProfile: "hd"}); err != nil {
		t.Fatal(err)
	}
	origIncep, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
		CatalogKey: 8003, ReleaseID: "old-incep-720", ReleaseTitle: "Inception.2010.720p.HDTV-OLD",
		Indexer: "TestNab", QualityProfile: "hd", NZBBlobKey: oldIncepKey, Status: ReleaseReady,
		NextCheckAt: clk.now().Add(24 * time.Hour).Unix(),
	})
	if err != nil {
		t.Fatal(err)
	}

	bl := newFakeBlocklist()
	syncer, err := NewRSSSyncer(RSSSyncDeps{
		Store:     st,
		Feeds:     NewznabRSSProvider(mgr),
		Validator: validator,
		NZBStore:  nzbStore,
		Blocklist: bl,
		Quality:   NewProfileQualityEvaluator(map[string]QualityPolicy{"hd": {Cutoff: "bluray-1080"}}, QualityPolicy{}),
	}, RSSSyncOptions{Now: clk.now})
	if err != nil {
		t.Fatal(err)
	}

	summary, err := syncer.PollOnce(ctx)
	if err != nil {
		t.Fatalf("PollOnce: %v", err)
	}
	if summary.FeedsPolled != 1 || summary.Installed != 1 || summary.Upgraded != 1 || summary.FailedPreserved != 1 {
		t.Fatalf("summary = %+v, want FeedsPolled=1 Installed=1 Upgraded=1 FailedPreserved=1", summary)
	}
	if rssHTTPCount.Load() != 1 {
		t.Fatalf("RSS HTTP requests = %d, want 1", rssHTTPCount.Load())
	}
	if nzbHTTPCount.Load() != 3 {
		t.Fatalf("NZB HTTP requests = %d, want 3", nzbHTTPCount.Load())
	}

	// Verify Severance S02E01 installed.
	if rel, err := st.ReadyRelease(ctx, 8001, 2, 1, "hd"); err != nil || !strings.Contains(rel.ReleaseTitle, "Severance.S02E01") {
		t.Fatalf("Severance S02E01 = (%+v, %v)", rel, err)
	}
	// Verify Matrix upgraded and old NZB blob dropped.
	if rel, err := st.ReadyRelease(ctx, 8002, 0, 0, "hd"); err != nil || !strings.Contains(rel.ReleaseTitle, "1080p.BluRay") {
		t.Fatalf("Matrix = (%+v, %v)", rel, err)
	}
	if _, err := nzbStore.GetNZB(ctx, oldMatrixKey); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old Matrix NZB should be dropped, err=%v", err)
	}
	// Verify Inception failed upgrade preserved existing 720p release and blocklisted bad candidate.
	gotIncep, err := st.ReadyRelease(ctx, 8003, 0, 0, "hd")
	if err != nil || gotIncep != origIncep {
		t.Fatalf("Inception = (%+v, %v), want preserved %+v", gotIncep, err, origIncep)
	}
	if _, err := nzbStore.GetNZB(ctx, oldIncepKey); err != nil {
		t.Fatalf("old Inception NZB must remain intact, err=%v", err)
	}
	if len(bl.bad) != 1 {
		t.Fatalf("blocklist = %v, want 1 failed Inception upgrade blocklisted", bl.bad)
	}
}
