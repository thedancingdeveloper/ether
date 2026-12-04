package arrreconcile

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/aiolib"
)

var now = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

// ---- fake AIO Library source ----

type fakeSource struct {
	entries  []aiolib.ReadyEntry
	monitors map[int64]aiolib.Monitor
	eps      map[int64][]aiolib.EpisodeMonitor
	ready    map[SlotKey]bool
	jobs     map[int64][]aiolib.QueueItem
}

func newFakeSource() *fakeSource {
	return &fakeSource{monitors: map[int64]aiolib.Monitor{}, eps: map[int64][]aiolib.EpisodeMonitor{}, ready: map[SlotKey]bool{}, jobs: map[int64][]aiolib.QueueItem{}}
}

func (f *fakeSource) addMovie(key, tmdb int64, ownership string) {
	f.monitors[key] = aiolib.Monitor{CatalogKey: key, MediaType: aiolib.MediaMovie, TMDBID: tmdb, Title: "M", ArrOwnership: ownership, ArrHasFile: true}
	f.entries = append(f.entries, aiolib.ReadyEntry{CatalogKey: key, MediaType: aiolib.MediaMovie, Title: "M"})
	f.ready[SlotKey{CatalogKey: key}] = true
}

func (f *fakeSource) addEpisode(key, tvdb int64, season, ep int) {
	f.monitors[key] = aiolib.Monitor{CatalogKey: key, MediaType: aiolib.MediaShow, TVDBID: tvdb, Title: "S"}
	f.eps[key] = append(f.eps[key], aiolib.EpisodeMonitor{CatalogKey: key, Season: season, Episode: ep, Monitored: true, HasFile: true})
	f.entries = append(f.entries, aiolib.ReadyEntry{CatalogKey: key, MediaType: aiolib.MediaShow, Title: "S", Season: season, Episode: ep})
	f.ready[SlotKey{key, season, ep}] = true
}

func (f *fakeSource) ReadyEntries(context.Context) ([]aiolib.ReadyEntry, error) {
	var out []aiolib.ReadyEntry
	for _, e := range f.entries {
		if f.ready[SlotKey{e.CatalogKey, e.Season, e.Episode}] {
			out = append(out, e)
		}
	}
	return out, nil
}
func (f *fakeSource) GetMonitor(_ context.Context, k int64) (aiolib.Monitor, error) {
	return f.monitors[k], nil
}
func (f *fakeSource) ListEpisodeMonitors(_ context.Context, k int64, _ bool) ([]aiolib.EpisodeMonitor, error) {
	return f.eps[k], nil
}
func (f *fakeSource) HasReadyRelease(_ context.Context, k int64, s, e int, _ string) (bool, error) {
	return f.ready[SlotKey{k, s, e}], nil
}
func (f *fakeSource) ListQueueByKey(_ context.Context, k int64) ([]aiolib.QueueItem, error) {
	return f.jobs[k], nil
}

// ---- mock Arr v3 server ----

type mockArr struct {
	t   *testing.T
	mu  sync.Mutex
	log []string // "METHOD path" of every mutating request
	// radarr
	movies map[int64]map[string]any // id -> movie
	// sonarr
	series   map[int64]int64 // tvdb -> series id
	episodes map[int64]*sonarrEpisode
	files    map[int64]time.Time // episode file id -> dateAdded
	srv      *httptest.Server
}

func newMockArr(t *testing.T) *mockArr {
	m := &mockArr{t: t, movies: map[int64]map[string]any{}, series: map[int64]int64{}, episodes: map[int64]*sonarrEpisode{}, files: map[int64]time.Time{}}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockArr) client() *ArrClient { return &ArrClient{BaseURL: m.srv.URL, APIKey: "k"} }

func (m *mockArr) addMovie(id, tmdb int64, monitored bool, fileID int64, added time.Time) {
	mv := map[string]any{"id": id, "tmdbId": tmdb, "title": "M", "monitored": monitored, "hasFile": fileID != 0, "qualityProfileId": 7}
	if fileID != 0 {
		mv["movieFile"] = map[string]any{"id": fileID, "dateAdded": added.Format(time.RFC3339)}
	}
	m.movies[id] = mv
}

func (m *mockArr) addEpisode(seriesID, tvdb, id int64, season, ep int, fileID int64, added time.Time) {
	m.series[tvdb] = seriesID
	m.episodes[id] = &sonarrEpisode{ID: id, SeriesID: seriesID, SeasonNumber: season, EpisodeNumber: ep, Monitored: true, HasFile: fileID != 0, EpisodeFileID: fileID}
	if fileID != 0 {
		m.files[fileID] = added
	}
}

func (m *mockArr) mutations() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.log...)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func idFrom(p, prefix string) int64 {
	n, _ := strconv.ParseInt(strings.TrimPrefix(p, prefix), 10, 64)
	return n
}

func (m *mockArr) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.Header.Get("X-Api-Key") != "k" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	p := r.URL.Path
	if r.Method != http.MethodGet {
		m.log = append(m.log, r.Method+" "+p)
	}
	switch {
	case r.Method == http.MethodGet && p == "/api/v3/movie":
		tmdb, _ := strconv.ParseInt(r.URL.Query().Get("tmdbId"), 10, 64)
		out := []map[string]any{}
		for _, mv := range m.movies {
			if mv["tmdbId"].(int64) == tmdb {
				out = append(out, mv)
			}
		}
		writeJSON(w, out)
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v3/movie/"):
		writeJSON(w, m.movies[idFrom(p, "/api/v3/movie/")])
	case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v3/movie/"):
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		id := idFrom(p, "/api/v3/movie/")
		if body["qualityProfileId"] == nil {
			m.t.Errorf("movie PUT dropped fields: %v", body)
		}
		m.movies[id]["monitored"] = body["monitored"]
		writeJSON(w, m.movies[id])
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v3/moviefile/"):
		fid := idFrom(p, "/api/v3/moviefile/")
		for _, mv := range m.movies {
			if f, ok := mv["movieFile"].(map[string]any); ok && f["id"].(int64) == fid {
				delete(mv, "movieFile")
				mv["hasFile"] = false
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodGet && p == "/api/v3/series":
		tvdb, _ := strconv.ParseInt(r.URL.Query().Get("tvdbId"), 10, 64)
		if id, ok := m.series[tvdb]; ok {
			writeJSON(w, []map[string]any{{"id": id}})
			return
		}
		writeJSON(w, []any{})
	case r.Method == http.MethodGet && p == "/api/v3/episode":
		sid, _ := strconv.ParseInt(r.URL.Query().Get("seriesId"), 10, 64)
		out := []sonarrEpisode{}
		for _, e := range m.episodes {
			if e.SeriesID == sid {
				out = append(out, *e)
			}
		}
		writeJSON(w, out)
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v3/episode/"):
		writeJSON(w, m.episodes[idFrom(p, "/api/v3/episode/")])
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v3/episodefile/"):
		fid := idFrom(p, "/api/v3/episodefile/")
		writeJSON(w, sonarrEpisodeFile{ID: fid, DateAdded: m.files[fid]})
	case r.Method == http.MethodPut && p == "/api/v3/episode/monitor":
		var body struct {
			EpisodeIDs []int64 `json:"episodeIds"`
			Monitored  bool    `json:"monitored"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, id := range body.EpisodeIDs {
			m.episodes[id].Monitored = body.Monitored
		}
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v3/episodefile/"):
		fid := idFrom(p, "/api/v3/episodefile/")
		for _, e := range m.episodes {
			if e.EpisodeFileID == fid {
				e.EpisodeFileID, e.HasFile = 0, false
			}
		}
		delete(m.files, fid)
	case r.Method == http.MethodPost && p == "/api/v3/command":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.log[len(m.log)-1] += " " + body["name"].(string)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func newRec(t *testing.T, cfg Config, src Source, st StateStore) *Reconciler {
	t.Helper()
	cfg.Now = func() time.Time { return now }
	if cfg.MinAge == 0 {
		cfg.MinAge = 14 * 24 * time.Hour
	}
	return New(cfg, src, st)
}

func run(t *testing.T, r *Reconciler) Report {
	t.Helper()
	rep, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rep.Errors {
		t.Errorf("pass error: %v", e)
	}
	return rep
}

func old(days int) time.Time { return now.Add(-time.Duration(days) * 24 * time.Hour) }

func TestDryRunIsDefaultAndMutatesNothing(t *testing.T) {
	radarr := newMockArr(t)
	radarr.addMovie(10, 100, true, 500, old(60))
	src := newFakeSource()
	src.addMovie(1, 100, "")
	st := NewMemoryState()
	r := newRec(t, Config{Radarr: radarr.client()}, src, st)
	if !r.DryRun() {
		t.Fatal("dry run must be the default")
	}
	rep := run(t, r)
	if got := radarr.mutations(); len(got) != 0 {
		t.Fatalf("dry run mutated: %v", got)
	}
	if recs, _ := st.List(); len(recs) != 0 {
		t.Fatalf("dry run wrote state: %v", recs)
	}
	if len(rep.Actions) != 2 || rep.Actions[0].Kind != ActionUnmonitor || rep.Actions[1].Kind != ActionDelete || !rep.Actions[0].DryRun {
		t.Fatalf("planned actions = %+v", rep.Actions)
	}
}

func TestRetirementOrderingWithPMSScan(t *testing.T) {
	var mu sync.Mutex
	var order []string
	pms := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Header.Get("X-Plex-Token") != "tok" || r.URL.Path != "/library/sections/3/refresh" {
			t.Errorf("pms request %s %v", r.URL.Path, r.Header.Get("X-Plex-Token") != "")
		}
		order = append(order, "PMS "+r.URL.Query().Get("path"))
	}))
	defer pms.Close()
	sonarr := newMockArr(t)
	sonarr.addEpisode(5, 900, 77, 1, 2, 300, old(30))
	src := newFakeSource()
	src.addEpisode(2, 900, 1, 2)
	st := NewMemoryState()
	r := newRec(t, Config{
		DisableDryRun: true, Sonarr: sonarr.client(),
		PMS:     &PMSClient{BaseURL: pms.URL, Token: "tok"},
		PMSPath: func(e aiolib.ReadyEntry) (int, string) { return 3, "/mnt/ether/ready/TV/S/Season 01/S - S01E02.mkv" },
	}, src, st)
	run(t, r)
	mu.Lock()
	if len(order) != 1 || !strings.Contains(order[0], "S01E02") {
		t.Fatalf("pms scans = %v", order)
	}
	mu.Unlock()
	want := []string{"PUT /api/v3/episode/monitor", "DELETE /api/v3/episodefile/300"}
	if got := sonarr.mutations(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("mutations = %v, want %v", got, want)
	}
	if ep := sonarr.episodes[77]; ep.Monitored || ep.HasFile {
		t.Fatalf("episode after retire = %+v", ep)
	}
	rec, ok, _ := st.Get(SlotKey{2, 1, 2})
	if !ok || rec.Phase != PhaseRetired || rec.App != AppSonarr || rec.ArrID != 77 {
		t.Fatalf("state = %+v %v", rec, ok)
	}
	// Idempotent: a second pass does nothing.
	rep := run(t, r)
	if len(rep.Actions) != 0 || len(sonarr.mutations()) != 2 {
		t.Fatalf("second pass acted: %+v %v", rep.Actions, sonarr.mutations())
	}
}

func TestAgeThresholdAndKeepLocal(t *testing.T) {
	radarr := newMockArr(t)
	radarr.addMovie(10, 100, true, 500, old(3))  // too new
	radarr.addMovie(11, 101, true, 501, old(90)) // keep-local
	radarr.addMovie(12, 102, true, 502, old(20)) // eligible
	src := newFakeSource()
	src.addMovie(1, 100, "")
	src.addMovie(2, 101, aiolib.ArrOwnershipKeepLocal)
	src.addMovie(3, 102, aiolib.ArrOwnershipEtherStream)
	r := newRec(t, Config{DisableDryRun: true, Radarr: radarr.client()}, src, NewMemoryState())
	rep := run(t, r)
	want := []string{"PUT /api/v3/movie/12", "DELETE /api/v3/moviefile/502"}
	if got := radarr.mutations(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("mutations = %v", got)
	}
	if rep.Skipped[SkipTooNew] != 1 || rep.Skipped[SkipKeepLocal] != 1 {
		t.Fatalf("skipped = %v", rep.Skipped)
	}
}

func TestDailyCapRetiresOldestFirstAndPersistsAcrossRestart(t *testing.T) {
	radarr := newMockArr(t)
	radarr.addMovie(10, 100, true, 500, old(20))
	radarr.addMovie(11, 101, true, 501, old(90)) // oldest
	radarr.addMovie(12, 102, true, 502, old(40))
	src := newFakeSource()
	src.addMovie(1, 100, "")
	src.addMovie(2, 101, "")
	src.addMovie(3, 102, "")
	path := filepath.Join(t.TempDir(), "state.json")
	st, err := OpenFileState(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{DisableDryRun: true, Radarr: radarr.client(), DailyCap: 2}
	rep := run(t, newRec(t, cfg, src, st))
	want := "PUT /api/v3/movie/11,DELETE /api/v3/moviefile/501,PUT /api/v3/movie/12,DELETE /api/v3/moviefile/502"
	if got := strings.Join(radarr.mutations(), ","); got != want {
		t.Fatalf("mutations = %v", got)
	}
	if rep.Skipped[SkipDailyCap] != 1 {
		t.Fatalf("skipped = %v", rep.Skipped)
	}
	// Restart: reload state from disk; the cap is still spent today.
	st2, err := OpenFileState(path)
	if err != nil {
		t.Fatal(err)
	}
	run(t, newRec(t, cfg, src, st2))
	if n := len(radarr.mutations()); n != 4 {
		t.Fatalf("restart exceeded cap: %v", radarr.mutations())
	}
	// Next day the last one goes.
	next := newRec(t, cfg, src, st2)
	next.cfg.Now = func() time.Time { return now.Add(24 * time.Hour) }
	run(t, next)
	if got := radarr.mutations(); len(got) != 6 || got[5] != "DELETE /api/v3/moviefile/500" {
		t.Fatalf("next day = %v", got)
	}
}

func TestInterruptedRetirementResumesWithoutDoubleCounting(t *testing.T) {
	radarr := newMockArr(t)
	radarr.addMovie(10, 100, false, 500, old(60)) // already unmonitored by a crashed pass
	src := newFakeSource()
	src.addMovie(1, 100, "")
	st := NewMemoryState()
	_ = st.Put(Record{Slot: SlotKey{CatalogKey: 1}, App: AppRadarr, ArrID: 10, FileID: 500, Phase: PhasePending, Day: now.Format("2006-01-02")})
	run(t, newRec(t, Config{DisableDryRun: true, Radarr: radarr.client(), DailyCap: 1}, src, st))
	if got := radarr.mutations(); len(got) != 1 || got[0] != "DELETE /api/v3/moviefile/500" {
		t.Fatalf("resume mutations = %v", got)
	}
	if rec, _, _ := st.Get(SlotKey{CatalogKey: 1}); rec.Phase != PhaseRetired {
		t.Fatalf("phase = %s", rec.Phase)
	}
}

func TestDecayFailBack(t *testing.T) {
	sonarr := newMockArr(t)
	sonarr.addEpisode(5, 900, 77, 1, 2, 300, old(30))
	src := newFakeSource()
	src.addEpisode(2, 900, 1, 2)
	st := NewMemoryState()
	r := newRec(t, Config{DisableDryRun: true, Sonarr: sonarr.client()}, src, st)
	run(t, r) // retire
	slot := SlotKey{2, 1, 2}

	// Stream decays; replacement job still running -> no fail-back yet.
	src.ready[slot] = false
	src.jobs[2] = []aiolib.QueueItem{{CatalogKey: 2, Season: 1, Episode: 2, Reason: aiolib.ReasonDecayReplace, State: aiolib.QueueRunning}}
	run(t, r)
	if len(sonarr.mutations()) != 2 {
		t.Fatalf("failed back while replacement pending: %v", sonarr.mutations())
	}
	// A job for another episode does not hold it back once ours fails.
	src.jobs[2] = []aiolib.QueueItem{
		{CatalogKey: 2, Season: 1, Episode: 2, Reason: aiolib.ReasonDecayReplace, State: aiolib.QueueFailed},
		{CatalogKey: 2, Season: 1, Episode: 3, Reason: aiolib.ReasonAired, State: aiolib.QueueQueued},
	}
	rep := run(t, r)
	want := "PUT /api/v3/episode/monitor,DELETE /api/v3/episodefile/300,PUT /api/v3/episode/monitor,POST /api/v3/command EpisodeSearch"
	if got := strings.Join(sonarr.mutations(), ","); got != want {
		t.Fatalf("mutations = %v", got)
	}
	if !sonarr.episodes[77].Monitored {
		t.Fatal("episode not re-monitored")
	}
	if rec, _, _ := st.Get(slot); rec.Phase != PhaseRestoring {
		t.Fatalf("phase = %s (actions %+v)", rec.Phase, rep.Actions)
	}
	// Idempotent: no second search while restoring.
	run(t, r)
	if len(sonarr.mutations()) != 4 {
		t.Fatalf("repeated fail-back: %v", sonarr.mutations())
	}
	// The Arr app restores a file; the record clears.
	sonarr.episodes[77].HasFile, sonarr.episodes[77].EpisodeFileID = true, 301
	sonarr.files[301] = now
	run(t, r)
	if _, ok, _ := st.Get(slot); ok {
		t.Fatal("record not cleared after restore")
	}
}

func TestMovieFailBackUsesMoviesSearch(t *testing.T) {
	radarr := newMockArr(t)
	radarr.addMovie(10, 100, true, 500, old(60))
	src := newFakeSource()
	src.addMovie(1, 100, "")
	r := newRec(t, Config{DisableDryRun: true, Radarr: radarr.client()}, src, NewMemoryState())
	run(t, r)
	src.ready[SlotKey{CatalogKey: 1}] = false // no job at all: nothing will replace it
	run(t, r)
	got := radarr.mutations()
	if len(got) != 4 || got[2] != "PUT /api/v3/movie/10" || got[3] != "POST /api/v3/command MoviesSearch" {
		t.Fatalf("mutations = %v", got)
	}
	if radarr.movies[10]["monitored"] != true {
		t.Fatalf("movie = %v", radarr.movies[10])
	}
}
