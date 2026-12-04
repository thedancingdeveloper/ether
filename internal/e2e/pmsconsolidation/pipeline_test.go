// Package pmsconsolidation_test is the end-to-end check for the PMS
// consolidation pipeline (WI-5157..WI-5160): Sonarr/Radarr import with
// ownership tags into a real AIO Library store, the /webdav/ready tree served
// from that store's ProbeBlobs, and the arrreconcile disk-retirement and
// decay fail-back passes, all against local mock Arr and PMS servers. It
// never talks to a live Ether, Plex, Sonarr or Radarr.
package pmsconsolidation_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/arrreconcile"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/webdav"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	apiKey   = "e2e-key"
	tagKeep  = 1
	tagEther = 2

	fileSize int64 = 256 << 10
	headLen  int64 = 16 << 10
	tailLen  int64 = 16 << 10
)

var now = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

// events is one ordered log shared by the mock Arr apps and the mock PMS, so
// the test can check that Plex scanned before the disk copy was touched.
type events struct {
	mu  sync.Mutex
	log []string
}

func (e *events) add(s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.log = append(e.log, s)
}

func (e *events) snapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.log...)
}

func (e *events) reset() {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.log = nil
}

// ---- mock Sonarr + Radarr v3 (one server; their paths do not overlap) ----

type mockArr struct {
	mu       sync.Mutex
	ev       *events
	movies   map[int64]map[string]any
	series   map[int64]map[string]any
	episodes map[int64]map[string]any
	epFiles  map[int64]time.Time
	srv      *httptest.Server
}

func newMockArr(t *testing.T, ev *events) *mockArr {
	m := &mockArr{ev: ev, movies: map[int64]map[string]any{}, series: map[int64]map[string]any{}, episodes: map[int64]map[string]any{}, epFiles: map[int64]time.Time{}}
	m.srv = httptest.NewServer(http.HandlerFunc(m.serve))
	t.Cleanup(m.srv.Close)
	return m
}

func (m *mockArr) addMovie(id, tmdb int64, title string, year int, fileID int64, added time.Time, tags ...int64) {
	mv := map[string]any{"id": id, "title": title, "year": year, "tmdbId": tmdb, "monitored": true, "hasFile": fileID != 0, "tags": tags, "qualityProfileId": 4}
	if fileID != 0 {
		mv["movieFile"] = map[string]any{"id": fileID, "dateAdded": added.Format(time.RFC3339)}
	}
	m.movies[id] = mv
}

func (m *mockArr) addSeries(id, tmdb, tvdb int64, title string) {
	m.series[id] = map[string]any{"id": id, "title": title, "tmdbId": tmdb, "tvdbId": tvdb, "monitored": true, "seasons": []map[string]any{{"seasonNumber": 1, "monitored": true}}, "tags": []int64{}}
}

func (m *mockArr) addEpisode(id, seriesID int64, season, ep int, fileID int64, added time.Time) {
	m.episodes[id] = map[string]any{"id": id, "seriesId": seriesID, "seasonNumber": season, "episodeNumber": ep, "title": "E", "airDateUtc": "2022-09-21T01:00:00Z", "monitored": true, "hasFile": fileID != 0, "episodeFileId": fileID}
	if fileID != 0 {
		m.epFiles[fileID] = added
	}
}

func (m *mockArr) with(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	fn()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func tailID(p, prefix string) int64 {
	n, _ := strconv.ParseInt(strings.TrimPrefix(p, prefix), 10, 64)
	return n
}

func (m *mockArr) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r.Header.Get("X-Api-Key") != apiKey {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	p, q := r.URL.Path, r.URL.Query()
	if r.Method != http.MethodGet {
		m.ev.add(r.Method + " " + p)
	}
	switch {
	case r.Method == http.MethodGet && p == "/api/v3/tag":
		writeJSON(w, []map[string]any{{"id": tagKeep, "label": "keep-local"}, {"id": tagEther, "label": "ether-stream"}})
	case r.Method == http.MethodGet && p == "/api/v3/movie":
		out := []map[string]any{}
		for id := int64(1); id <= 100; id++ { // stable order
			mv, ok := m.movies[id]
			if !ok {
				continue
			}
			if want := q.Get("tmdbId"); want != "" && strconv.FormatInt(mv["tmdbId"].(int64), 10) != want {
				continue
			}
			out = append(out, mv)
		}
		writeJSON(w, out)
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v3/movie/"):
		writeJSON(w, m.movies[tailID(p, "/api/v3/movie/")])
	case r.Method == http.MethodPut && strings.HasPrefix(p, "/api/v3/movie/"):
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.movies[tailID(p, "/api/v3/movie/")]["monitored"] = body["monitored"]
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v3/moviefile/"):
		fid := tailID(p, "/api/v3/moviefile/")
		for _, mv := range m.movies {
			if f, ok := mv["movieFile"].(map[string]any); ok && f["id"].(int64) == fid {
				delete(mv, "movieFile")
				mv["hasFile"] = false
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodGet && p == "/api/v3/series":
		out := []map[string]any{}
		for id := int64(1); id <= 100; id++ {
			s, ok := m.series[id]
			if !ok {
				continue
			}
			if want := q.Get("tvdbId"); want != "" && strconv.FormatInt(s["tvdbId"].(int64), 10) != want {
				continue
			}
			out = append(out, s)
		}
		writeJSON(w, out)
	case r.Method == http.MethodGet && p == "/api/v3/episode":
		sid, _ := strconv.ParseInt(q.Get("seriesId"), 10, 64)
		out := []map[string]any{}
		for id := int64(1); id <= 1000; id++ {
			if e, ok := m.episodes[id]; ok && e["seriesId"].(int64) == sid {
				out = append(out, e)
			}
		}
		writeJSON(w, out)
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v3/episode/"):
		writeJSON(w, m.episodes[tailID(p, "/api/v3/episode/")])
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/api/v3/episodefile/"):
		fid := tailID(p, "/api/v3/episodefile/")
		writeJSON(w, map[string]any{"id": fid, "dateAdded": m.epFiles[fid].Format(time.RFC3339)})
	case r.Method == http.MethodPut && p == "/api/v3/episode/monitor":
		var body struct {
			EpisodeIDs []int64 `json:"episodeIds"`
			Monitored  bool    `json:"monitored"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, id := range body.EpisodeIDs {
			m.episodes[id]["monitored"] = body.Monitored
		}
		w.WriteHeader(http.StatusAccepted)
	case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v3/episodefile/"):
		fid := tailID(p, "/api/v3/episodefile/")
		for _, e := range m.episodes {
			if e["episodeFileId"].(int64) == fid {
				e["hasFile"], e["episodeFileId"] = false, int64(0)
				delete(m.epFiles, fid)
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
	case r.Method == http.MethodPost && p == "/api/v3/command":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		m.ev.add(fmt.Sprintf("COMMAND %v", body["name"]))
		w.WriteHeader(http.StatusCreated)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// ---- WebDAV adapter (mirrors internal/app/webdav_ready.go) ----

type readyAdapter struct{ lib *aiolib.Library }

func (a readyAdapter) ReadyEntries(ctx context.Context) ([]webdav.ReadyEntry, error) {
	entries, err := a.lib.ReadyEntries(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]webdav.ReadyEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, webdav.ReadyEntry{
			Key: core.RatingKey(e.CatalogKey), Show: e.MediaType == aiolib.MediaShow,
			Title: e.Title, Year: e.Year, Season: e.Season, Episode: e.Episode,
			ReleaseID: e.ReleaseID, Size: e.Size, CheckedAt: e.CheckedAt,
		})
	}
	return out, nil
}

func (a readyAdapter) OpenHeadTail(ctx context.Context, id string, size int64) (core.HeadTailWindow, error) {
	return a.lib.OpenHeadTail(ctx, id, size)
}

// fileBytes is the deterministic content of a release's file.
func fileBytes(releaseID string) []byte {
	b := make([]byte, fileSize)
	seed := len(releaseID)*131 + int(releaseID[len(releaseID)-1])
	for i := range b {
		b[i] = byte((i*31 + (i>>8)*7 + seed) & 0xff)
	}
	return b
}

// putReady stores a ready validated release with a probe and head/tail
// ProbeBlobs, as the validator leaves it after a successful probe.
func putReady(t *testing.T, ctx context.Context, st *aiolib.Store, ns *blobcache.Namespace, key int64, season, episode int, releaseID string) {
	t.Helper()
	full := fileBytes(releaseID)
	headRef, err := ns.Put(ctx, releaseID+"/head", bytes.NewReader(full[:headLen]), headLen)
	if err != nil {
		t.Fatal(err)
	}
	tailRef, err := ns.Put(ctx, releaseID+"/tail", bytes.NewReader(full[fileSize-tailLen:]), tailLen)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := json.Marshal(aiolib.CachedProbe{
		FactsVersion: core.ProbeFactsVersion,
		Info: core.MediaInfo{
			Container: "mkv", Duration: time.Hour, Size: fileSize, FileSize: fileSize,
			Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080}},
		},
		FileSize: fileSize, HeadLength: headLen, TailOffset: fileSize - tailLen, TailLength: tailLen,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertValidatedRelease(ctx, aiolib.ValidatedRelease{
		CatalogKey: key, Season: season, Episode: episode, ReleaseID: releaseID, ReleaseTitle: releaseID,
		Indexer: "idx", NZBBlobKey: "nzb:" + releaseID, SizeBytes: fileSize, Status: aiolib.ReleaseReady,
		ProbeJSON: string(probe), HeadBlobKey: headRef.String(), TailBlobKey: tailRef.String(),
		NextCheckAt: now.Add(24 * time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
}

// groupedAdapter adds Ether library membership to readyAdapter, as
// internal/app/webdav_ready.go does for collection libraries.
type groupedAdapter struct {
	readyAdapter
	groups []webdav.ReadyGroup
}

func (g groupedAdapter) ReadyGroups(context.Context) ([]webdav.ReadyGroup, error) {
	return g.groups, nil
}

// presentNZBs is an NZBPresence holding a fixed set of keys.
type presentNZBs map[string]bool

func (p presentNZBs) HasNZB(key string) bool { return p[key] }

func TestWebDAVReadyExposesEtherLibraries(t *testing.T) {
	ctx := context.Background()
	st, err := aiolib.NewStore(store.OpenTest(t), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	cache, err := blobcache.Open(t.TempDir(), blobcache.Options{SweepPeriod: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	ns := cache.Namespace(aiolib.ProbeCacheNamespace, blobcache.Quota{})
	var nntp atomic.Int64
	lib := &aiolib.Library{Store: st, ProbeBlobs: ns,
		NZBs: presentNZBs{"nzb:rel-heat": true, "nzb:rel-ronin": true, "nzb:rel-vault": true, "nzb:rel-andor": true},
		Load: func(context.Context, string) ([]byte, error) {
			nntp.Add(1)
			return nil, errors.New("e2e: NNTP is not reachable")
		}}

	const heat, ronin, gone, vault, andor = 101, 102, 103, 104, 201
	for _, m := range []aiolib.Monitor{
		{CatalogKey: heat, MediaType: aiolib.MediaMovie, TMDBID: 1, Title: "Heat", Year: 1995},
		{CatalogKey: ronin, MediaType: aiolib.MediaMovie, TMDBID: 2, Title: "Ronin", Year: 1998},
		{CatalogKey: gone, MediaType: aiolib.MediaMovie, TMDBID: 3, Title: "Gone", Year: 2001},
		{CatalogKey: vault, MediaType: aiolib.MediaMovie, TMDBID: 4, Title: "Vault", Year: 1990},
		{CatalogKey: andor, MediaType: aiolib.MediaShow, TMDBID: 5, TVDBID: 6, Title: "Andor", Year: 2022},
	} {
		if _, err := st.UpsertMonitor(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SetArrState(ctx, vault, aiolib.ArrOwnershipKeepLocal, true); err != nil {
		t.Fatal(err)
	}
	putReady(t, ctx, st, ns, heat, 0, 0, "rel-heat")
	putReady(t, ctx, st, ns, ronin, 0, 0, "rel-ronin")
	putReady(t, ctx, st, ns, gone, 0, 0, "rel-gone") // durable .nzb missing
	putReady(t, ctx, st, ns, vault, 0, 0, "rel-vault")
	putReady(t, ctx, st, ns, andor, 1, 2, "rel-andor")

	// "Feed Union" is one library fed by two feeds that both list Heat.
	feedA, feedB := []int64{heat, gone}, []int64{heat, ronin, vault}
	union := map[core.RatingKey]struct{}{}
	for _, k := range append(feedA, feedB...) {
		union[core.RatingKey(k)] = struct{}{}
	}
	yes, no := true, false
	groups := []webdav.ReadyGroup{
		{ID: 1, Name: "Feed Union", Show: &no, Keys: union},
		{ID: 2, Name: "New US-UK-AU TV", Show: &yes, Keys: map[core.RatingKey]struct{}{andor: {}}},
		{ID: 3, Name: "Movies", Show: &no, Keys: map[core.RatingKey]struct{}{ronin: {}}},
		{ID: 4, Name: "../Evil/..", Show: &no, Keys: map[core.RatingKey]struct{}{heat: {}}},
	}
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, tok string) (*frontend.Viewer, error) {
			if tok != "grant" {
				return nil, errors.New("bad grant")
			}
			return &frontend.Viewer{ID: 7, IsOwner: true}, nil
		}},
		Experience: frontendtest.Experience{},
		Sessions: frontendtest.Sessions{OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
			t.Error("library range was not served from ProbeBlobs")
			return frontend.Session{}, errors.New("e2e: no playback")
		}},
	}
	inst, err := (webdav.Frontend{Ready: groupedAdapter{readyAdapter{lib: lib}, groups}, ReadyCacheTTL: -1}).Mount(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	dav := httptest.NewServer(inst.Handler())
	t.Cleanup(dav.Close)
	do := func(method, path string, hdr map[string]string) (int, []byte, http.Header) {
		req, err := http.NewRequestWithContext(ctx, method, dav.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("7", "grant")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := dav.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, body, res.Header
	}
	walk := func(root string) []string {
		var files []string
		queue := []string{root}
		for len(queue) > 0 {
			dir := queue[0]
			queue = queue[1:]
			status, body, _ := do("PROPFIND", dir, map[string]string{"Depth": "1"})
			if status != http.StatusMultiStatus {
				t.Fatalf("PROPFIND %s = %d", dir, status)
			}
			for _, m := range hrefRE.FindAllStringSubmatch(string(body), -1) {
				href := m[1]
				switch {
				case href == dir:
				case strings.HasSuffix(href, "/"):
					queue = append(queue, href)
				default:
					files = append(files, href)
				}
			}
		}
		sort.Strings(files)
		return files
	}

	// Built-in roots are unchanged: every ready, exposable title. Vault is
	// keep-local and Gone has no durable .nzb, so neither appears anywhere.
	builtin := walk("/webdav/ready/Movies/")
	if len(builtin) != 2 || !strings.Contains(builtin[0], "Heat") || !strings.Contains(builtin[1], "Ronin") {
		t.Fatalf("built-in Movies = %v", builtin)
	}
	if tv := walk("/webdav/ready/TV/"); len(tv) != 1 || !strings.Contains(tv[0], "Andor") {
		t.Fatalf("built-in TV = %v", tv)
	}

	// The multi-feed library shows the de-duplicated union of ready files.
	fu := walk("/webdav/ready/Feed%20Union/")
	if len(fu) != 2 || !strings.Contains(fu[0], "Heat%20%281995%29/Heat") || !strings.Contains(fu[1], "Ronin") {
		t.Fatalf("Feed Union = %v", fu)
	}
	if tv := walk("/webdav/ready/New%20US-UK-AU%20TV/"); len(tv) != 1 || !strings.HasSuffix(tv[0], "/Andor/Season%2001/Andor%20-%20S01E02.mkv") {
		t.Fatalf("TV library = %v", tv)
	}

	// A library literally named "Movies" is disambiguated, never merged
	// into the built-in root; a hostile name is neutralised.
	_, body, _ := do("PROPFIND", "/webdav/ready/", map[string]string{"Depth": "1"})
	var roots []string
	for _, m := range hrefRE.FindAllStringSubmatch(string(body), -1) {
		roots = append(roots, m[1])
	}
	sort.Strings(roots)
	for _, want := range []string{"/webdav/ready/Movies/", "/webdav/ready/Movies%20%5B3%5D/", "/webdav/ready/Evil/", "/webdav/ready/TV/"} {
		if i := sort.SearchStrings(roots, want); i == len(roots) || roots[i] != want {
			t.Fatalf("root %q missing from %v", want, roots)
		}
	}
	if got := walk("/webdav/ready/Movies%20%5B3%5D/"); len(got) != 1 || !strings.Contains(got[0], "Ronin") {
		t.Fatalf("collision library = %v", got)
	}
	if status, _, _ := do("GET", "/webdav/ready/Feed%20Union/../../etc/passwd", nil); status == http.StatusOK {
		t.Fatalf("traversal served %d", status)
	}

	// Range GET from a library sub-tree streams the pinned release's
	// ProbeBlobs: 206, exact bytes, no playback session and no NNTP.
	path := "/webdav/ready/Feed%20Union/Heat%20%281995%29/Heat%20%281995%29.mkv"
	status, got, h := do("GET", path, map[string]string{"Range": "bytes=0-4095"})
	if status != http.StatusPartialContent || !bytes.Equal(got, fileBytes("rel-heat")[:4096]) ||
		h.Get("Content-Range") != fmt.Sprintf("bytes 0-4095/%d", fileSize) {
		t.Fatalf("library range = %d (%d bytes) %q", status, len(got), h.Get("Content-Range"))
	}
	if n := nntp.Load(); n != 0 {
		t.Fatalf("library range reached upstream: %d", n)
	}
}

var hrefRE = regexp.MustCompile(`<[A-Za-z:]*href>([^<]+)</[A-Za-z:]*href>`)

func TestPMSConsolidationPipeline(t *testing.T) {
	ctx := context.Background()
	ev := &events{}

	// ---- 1. AIO Library: real store and ProbeBlobs; NZB loads are counted
	// as NNTP fetches and must stay zero. ----
	st, err := aiolib.NewStore(store.OpenTest(t), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	cache, err := blobcache.Open(t.TempDir(), blobcache.Options{SweepPeriod: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	ns := cache.Namespace(aiolib.ProbeCacheNamespace, blobcache.Quota{})
	var nntp atomic.Int64
	lib := &aiolib.Library{Store: st, ProbeBlobs: ns, Load: func(context.Context, string) ([]byte, error) {
		nntp.Add(1)
		return nil, errors.New("e2e: NNTP is not reachable")
	}}

	// ---- 2. Sonarr/Radarr import with ownership tags. ----
	arr := newMockArr(t, ev)
	old := now.Add(-60 * 24 * time.Hour)
	arr.addMovie(1, 949, "Heat", 1995, 501, old)                                // plain: retire
	arr.addMovie(2, 8195, "Ronin", 1998, 502, old)                              // later keep-local
	arr.addMovie(3, 1001, "Fresh", 2026, 503, now.Add(-24*time.Hour), tagEther) // too new
	arr.addMovie(4, 2002, "Vault", 1990, 504, old, tagKeep)                     // keep-local, never managed
	arr.addSeries(10, 83867, 393189, "Andor")
	arr.addEpisode(100, 10, 1, 2, 900, old)

	importArr := func(kind string) aiolib.ArrImportResult {
		t.Helper()
		res, err := aiolib.ImportFromArr(ctx, st, aiolib.ArrImportRequest{Type: kind, URL: arr.srv.URL, APIKey: apiKey}, aiolib.ArrImportOptions{HTTPClient: arr.srv.Client()})
		if err != nil {
			t.Fatalf("import %s: %v", kind, err)
		}
		return res
	}
	rr := importArr(aiolib.ArrTypeRadarr)
	sr := importArr(aiolib.ArrTypeSonarr)
	if rr.Imported != 3 || rr.SkippedKeepLocal != 1 || sr.Imported != 1 {
		t.Fatalf("import radarr=%+v sonarr=%+v", rr, sr)
	}
	keys := map[string]int64{}
	for _, it := range append(rr.Items, sr.Items...) {
		keys[it.Title] = it.CatalogKey
	}
	for title, k := range keys {
		m, err := st.GetMonitor(ctx, k)
		if err != nil {
			t.Fatalf("%s monitor: %v", title, err)
		}
		if title != "Andor" && !m.ArrHasFile {
			t.Fatalf("%s: HasFile not imported: %+v", title, m)
		}
	}
	if m, _ := st.GetMonitor(ctx, keys["Fresh"]); m.ArrOwnership != aiolib.ArrOwnershipEtherStream {
		t.Fatalf("ether-stream tag not imported: %+v", m)
	}
	if eps, _ := st.ListEpisodeMonitors(ctx, keys["Andor"], false); len(eps) != 1 || !eps[0].HasFile {
		t.Fatalf("episode HasFile not imported: %+v", eps)
	}

	putReady(t, ctx, st, ns, keys["Heat"], 0, 0, "rel-heat")
	putReady(t, ctx, st, ns, keys["Ronin"], 0, 0, "rel-ronin")
	putReady(t, ctx, st, ns, keys["Fresh"], 0, 0, "rel-fresh")
	putReady(t, ctx, st, ns, keys["Andor"], 1, 2, "rel-andor")

	// Ronin becomes keep-local after Ether manages it: the sync refreshes
	// ownership without dropping the monitor.
	arr.with(func() { arr.movies[2]["tags"] = []int64{tagKeep} })
	if res := importArr(aiolib.ArrTypeRadarr); res.Preserved < 1 {
		t.Fatalf("keep-local re-sync: %+v", res)
	}
	if m, err := st.GetMonitor(ctx, keys["Ronin"]); err != nil || m.ArrOwnership != aiolib.ArrOwnershipKeepLocal {
		t.Fatalf("Ronin ownership: %+v %v", m, err)
	}

	// ---- 3. /webdav/ready over the real library. ----
	var sessionsOpened atomic.Int64
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, tok string) (*frontend.Viewer, error) {
			if tok != "grant" {
				return nil, errors.New("bad grant")
			}
			return &frontend.Viewer{ID: 7, IsOwner: true}, nil
		}},
		Experience: frontendtest.Experience{},
		Sessions: frontendtest.Sessions{OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
			sessionsOpened.Add(1)
			return frontend.Session{}, errors.New("e2e: no playback")
		}},
	}
	// The ready tree is cached for a short TTL; each scan below steps the
	// clock past it, like a scanner returning after the TTL.
	var readyClock atomic.Int64
	readyNow := func() time.Time { return time.Unix(readyClock.Load(), 0) }
	inst, err := (webdav.Frontend{Ready: readyAdapter{lib: lib}, Now: readyNow}).Mount(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	dav := httptest.NewServer(inst.Handler())
	t.Cleanup(dav.Close)
	do := func(method, path string, hdr map[string]string) (int, []byte, http.Header) {
		req, err := http.NewRequestWithContext(ctx, method, dav.URL+path, nil)
		if err != nil {
			t.Error(err)
			return 0, nil, nil
		}
		req.SetBasicAuth("7", "grant")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := dav.Client().Do(req)
		if err != nil {
			t.Error(err)
			return 0, nil, nil
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, body, res.Header
	}
	// Walk the tree the way rclone does: Depth 1 PROPFIND per directory.
	listFiles := func() map[string]bool {
		readyClock.Add(int64(webdav.DefaultReadyCacheTTL / time.Second))
		files := map[string]bool{}
		queue := []string{"/webdav/ready/"}
		for len(queue) > 0 {
			dir := queue[0]
			queue = queue[1:]
			status, body, _ := do("PROPFIND", dir, map[string]string{"Depth": "1"})
			if status != http.StatusMultiStatus {
				t.Fatalf("PROPFIND %s = %d", dir, status)
			}
			for _, m := range hrefRE.FindAllStringSubmatch(string(body), -1) {
				href := m[1]
				if i := strings.Index(href, "/webdav/ready/"); i > 0 {
					href = href[i:]
				}
				switch {
				case href == dir:
				case strings.HasSuffix(href, "/"):
					queue = append(queue, href)
				default:
					files[href] = true
				}
			}
		}
		return files
	}

	scanStart := time.Now()
	files := listFiles()
	scanTook := time.Since(scanStart)
	var heatPath, andorPath string
	for f := range files {
		switch {
		case strings.Contains(f, "Heat"):
			heatPath = f
		case strings.Contains(f, "Andor"):
			andorPath = f
		case strings.Contains(f, "Ronin"), strings.Contains(f, "Vault"):
			t.Fatalf("keep-local title exposed over WebDAV: %s", f)
		}
	}
	if len(files) != 3 || heatPath == "" || andorPath == "" {
		t.Fatalf("ready tree files = %v", files)
	}
	t.Logf("scan: %d files listed in %s", len(files), scanTook)

	// A Plex scan: HEAD for size/validators, then head and tail probes.
	for f := range files {
		status, _, h := do("HEAD", f, nil)
		if status != http.StatusOK || h.Get("Content-Length") != strconv.FormatInt(fileSize, 10) || h.Get("ETag") == "" {
			t.Fatalf("HEAD %s = %d %v", f, status, h)
		}
	}
	checkRange := func(path, releaseID string, start, end int64) {
		status, body, h := do("GET", path, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", start, end)})
		want := fileBytes(releaseID)[start : end+1]
		if status != http.StatusPartialContent || !bytes.Equal(body, want) ||
			h.Get("Content-Range") != fmt.Sprintf("bytes %d-%d/%d", start, end, fileSize) {
			t.Errorf("GET %s %d-%d = %d (%d bytes) %q", path, start, end, status, len(body), h.Get("Content-Range"))
		}
	}
	checkRange(heatPath, "rel-heat", 0, headLen-1)
	checkRange(heatPath, "rel-heat", fileSize-tailLen, fileSize-1)
	checkRange(andorPath, "rel-andor", 0, 4095)
	checkRange(andorPath, "rel-andor", fileSize-1024, fileSize-1)

	// Multi-stream: many concurrent viewers probing head and tail of both
	// files at once.
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 8; j++ {
				off := int64((i*977 + j*131) % int(headLen-4096))
				if i%2 == 0 {
					checkRange(heatPath, "rel-heat", off, off+4095)
				} else {
					checkRange(andorPath, "rel-andor", fileSize-tailLen+off, fileSize-tailLen+off+4095)
				}
			}
		}(i)
	}
	wg.Wait()
	if n, s := nntp.Load(), sessionsOpened.Load(); n != 0 || s != 0 {
		t.Fatalf("head/tail reads reached upstream: nzb loads=%d sessions=%d", n, s)
	}
	// A mid-file range is not in ProbeBlobs: it must leave the cache path
	// for the playback path, never be answered as a 206 from cache.
	if status, _, _ := do("GET", heatPath, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", fileSize/2, fileSize/2+1023)}); status == http.StatusPartialContent {
		t.Fatalf("mid-file range served from cache")
	}

	// ---- 4. arrreconcile: dry run, then live retirement with PMS scan. ----
	var pmsScans []string
	pms := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Plex-Token") != "pms-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ev.add("PMS " + r.URL.Path)
		pmsScans = append(pmsScans, r.URL.Query().Get("path"))
	}))
	t.Cleanup(pms.Close)
	cfg := arrreconcile.Config{
		Sonarr: &arrreconcile.ArrClient{BaseURL: arr.srv.URL, APIKey: apiKey},
		Radarr: &arrreconcile.ArrClient{BaseURL: arr.srv.URL, APIKey: apiKey},
		PMS:    &arrreconcile.PMSClient{BaseURL: pms.URL, Token: "pms-token"},
		PMSPath: func(e aiolib.ReadyEntry) (int, string) {
			if e.MediaType == aiolib.MediaShow {
				return 2, fmt.Sprintf("/mnt/ether/TV/%s/Season %02d", e.Title, e.Season)
			}
			return 1, fmt.Sprintf("/mnt/ether/Movies/%s (%d)", e.Title, e.Year)
		},
		Now: func() time.Time { return now },
	}
	state := arrreconcile.NewMemoryState()
	src := arrreconcile.LibrarySource{Library: lib}

	ev.reset()
	dry := arrreconcile.New(cfg, src, state)
	rep, err := dry.Run(ctx)
	if err != nil || !dry.DryRun() {
		t.Fatalf("dry run: %v", err)
	}
	if got := ev.snapshot(); len(got) != 0 {
		t.Fatalf("dry run mutated: %v", got)
	}
	if recs, _ := state.List(); len(recs) != 0 {
		t.Fatalf("dry run wrote state: %v", recs)
	}
	planned := map[string]int{}
	for _, a := range rep.Actions {
		planned[a.Kind]++
	}
	if planned[arrreconcile.ActionDelete] != 2 || planned[arrreconcile.ActionUnmonitor] != 2 || planned[arrreconcile.ActionPMSScan] != 2 ||
		rep.Skipped[arrreconcile.SkipTooNew] != 1 {
		t.Fatalf("dry-run plan: actions=%v skipped=%v errors=%v", planned, rep.Skipped, rep.Errors)
	}

	cfg.DisableDryRun = true
	live := arrreconcile.New(cfg, src, state)
	rep, err = live.Run(ctx)
	if err != nil || len(rep.Errors) != 0 {
		t.Fatalf("live run: %v %v", err, rep.Errors)
	}
	log := ev.snapshot()
	want := []string{
		"PMS /library/sections/1/refresh", "PUT /api/v3/movie/1", "DELETE /api/v3/moviefile/501",
		"PMS /library/sections/2/refresh", "PUT /api/v3/episode/monitor", "DELETE /api/v3/episodefile/900",
	}
	if !sameMultiset(log, want) || !before(log, "PMS /library/sections/1/refresh", "DELETE /api/v3/moviefile/501") ||
		!before(log, "PMS /library/sections/2/refresh", "DELETE /api/v3/episodefile/900") {
		t.Fatalf("live run calls = %v", log)
	}
	if len(pmsScans) != 2 {
		t.Fatalf("pms scans = %v", pmsScans)
	}
	arr.with(func() {
		if arr.movies[1]["monitored"] != false || arr.movies[1]["hasFile"] != false || arr.episodes[100]["hasFile"] != false {
			t.Errorf("arr state after retirement: heat=%v andor=%v", arr.movies[1], arr.episodes[100])
		}
		if arr.movies[2]["hasFile"] != true || arr.movies[4]["hasFile"] != true || arr.movies[3]["hasFile"] != true {
			t.Errorf("keep-local or too-new disk copy touched")
		}
	})

	// A second pass is a no-op (idempotent).
	ev.reset()
	if rep, err = live.Run(ctx); err != nil || len(rep.Actions) != 0 || len(ev.snapshot()) != 0 {
		t.Fatalf("second pass: %v %v %v", rep.Actions, ev.snapshot(), err)
	}

	// The next Arr sync sees Heat unmonitored with no file; Ether keeps
	// managing it and the stream stays on /webdav/ready.
	if res := importArr(aiolib.ArrTypeRadarr); res.Preserved < 1 {
		t.Fatalf("post-retirement sync: %+v", res)
	}
	importArr(aiolib.ArrTypeSonarr)
	if ok, _ := st.HasReadyRelease(ctx, keys["Heat"], 0, 0, ""); !ok {
		t.Fatalf("ready release lost after retirement sync")
	}
	if files := listFiles(); !files[heatPath] || !files[andorPath] {
		t.Fatalf("retired titles left the ready tree: %v", files)
	}

	// ---- 5. Decay with no replacement: fail back to disk. ----
	for _, slot := range []struct {
		key    int64
		se, ep int
	}{{keys["Heat"], 0, 0}, {keys["Andor"], 1, 2}} {
		rel, err := st.ReadyRelease(ctx, slot.key, slot.se, slot.ep, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := st.SetReleaseStatus(ctx, rel.ID, aiolib.ReleaseDecayed); err != nil {
			t.Fatal(err)
		}
	}
	// A decay_replace job still in flight holds fail-back for Andor.
	if _, _, err := st.Enqueue(ctx, keys["Andor"], 1, 2, aiolib.ReasonDecayReplace, 0); err != nil {
		t.Fatal(err)
	}
	ev.reset()
	if rep, err = live.Run(ctx); err != nil || len(rep.Errors) != 0 {
		t.Fatalf("fail-back run: %v %v", err, rep.Errors)
	}
	if got := ev.snapshot(); !sameMultiset(got, []string{"PUT /api/v3/movie/1", "POST /api/v3/command", "COMMAND MoviesSearch"}) {
		t.Fatalf("fail-back (Andor replacement pending) calls = %v", got)
	}
	if files := listFiles(); files[heatPath] || files[andorPath] {
		t.Fatalf("decayed titles still listed: %v", files)
	}

	// The replacement search ends without a candidate: Andor fails back too.
	// The validator worker claims the job and fails it for good.
	job, err := st.ClaimNext(ctx)
	if err != nil || job.CatalogKey != keys["Andor"] || job.Reason != aiolib.ReasonDecayReplace {
		t.Fatalf("claim: %+v %v", job, err)
	}
	if err := st.Fail(ctx, job.ID, "no healthy candidate", 0, 1); err != nil {
		t.Fatal(err)
	}
	ev.reset()
	if rep, err = live.Run(ctx); err != nil || len(rep.Errors) != 0 {
		t.Fatalf("fail-back run 2: %v %v", err, rep.Errors)
	}
	if got := ev.snapshot(); !sameMultiset(got, []string{"PUT /api/v3/episode/monitor", "POST /api/v3/command", "COMMAND EpisodeSearch"}) {
		t.Fatalf("fail-back (Andor) calls = %v", got)
	}
	arr.with(func() {
		if arr.movies[1]["monitored"] != true || arr.episodes[100]["monitored"] != true {
			t.Errorf("not re-monitored: heat=%v andor=%v", arr.movies[1]["monitored"], arr.episodes[100]["monitored"])
		}
	})

	// Sonarr/Radarr grab a disk copy again; the next pass closes the record.
	arr.with(func() {
		arr.movies[1]["hasFile"] = true
		arr.movies[1]["movieFile"] = map[string]any{"id": int64(601), "dateAdded": now.Format(time.RFC3339)}
		arr.episodes[100]["hasFile"], arr.episodes[100]["episodeFileId"] = true, int64(901)
		arr.epFiles[901] = now
	})
	if rep, err = live.Run(ctx); err != nil {
		t.Fatal(err)
	}
	restored := 0
	for _, a := range rep.Actions {
		if a.Kind == arrreconcile.ActionRestored {
			restored++
		}
	}
	if recs, _ := state.List(); restored != 2 || len(recs) != 0 {
		t.Fatalf("restore: actions=%v records=%v", rep.Actions, recs)
	}
	if n := nntp.Load(); n != 0 {
		t.Fatalf("pipeline loaded %d NZBs", n)
	}
}

func sameMultiset(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	c := map[string]int{}
	for _, s := range got {
		c[s]++
	}
	for _, s := range want {
		c[s]--
	}
	for _, n := range c {
		if n != 0 {
			return false
		}
	}
	return true
}

func before(log []string, a, b string) bool {
	ia, ib := -1, -1
	for i, s := range log {
		if s == a && ia < 0 {
			ia = i
		}
		if s == b && ib < 0 {
			ib = i
		}
	}
	return ia >= 0 && ib >= 0 && ia < ib
}
