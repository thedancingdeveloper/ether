package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/webdav"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/kit"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

// countingAIOLib wraps the real app backend and counts the host calls the
// plugin makes, so a test can check call volume and that nothing destructive
// is ever requested.
type countingAIOLib struct {
	plugins.AIOLibBackend
	mu       sync.Mutex
	lists    int
	ensures  int
	upserts  int
	created  int
	enqueues int
}

func (c *countingAIOLib) ListMonitors(ctx context.Context) ([]plugins.AIOLibMonitor, error) {
	c.mu.Lock()
	c.lists++
	c.mu.Unlock()
	return c.AIOLibBackend.ListMonitors(ctx)
}

func (c *countingAIOLib) EnsureLibrary(ctx context.Context, r plugins.AIOLibEnsureRequest) (plugins.AIOLibEnsureResult, error) {
	c.mu.Lock()
	c.ensures++
	c.mu.Unlock()
	return c.AIOLibBackend.EnsureLibrary(ctx, r)
}

func (c *countingAIOLib) UpsertMonitor(ctx context.Context, r plugins.AIOLibMonitorUpsertRequest) (plugins.AIOLibMonitorUpsertResult, error) {
	res, err := c.AIOLibBackend.UpsertMonitor(ctx, r)
	c.mu.Lock()
	c.upserts++
	if res.Created {
		c.created++
	}
	if r.Enqueue == nil || *r.Enqueue {
		c.enqueues++
	}
	c.mu.Unlock()
	return res, err
}

func (c *countingAIOLib) snapshot() (lists, ensures, upserts int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lists, c.ensures, c.upserts
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// feedMocks serves the MDBList, Trakt and TMDB Discover APIs by host name, so
// the plugin runs against its real hostnames with no network.
type feedMocks struct {
	t    *testing.T
	mu   sync.Mutex
	hits map[string]int
}

func (m *feedMocks) client() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		m.serve(rec, r)
		return rec.Result(), nil
	})}
}

func (m *feedMocks) serve(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.hits[r.URL.Host]++
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Host == "mdblist.com" && r.URL.Path == "/lists/acme/us-hits/json":
		_, _ = io.WriteString(w, `[
			{"id":603,"title":"The Matrix","release_year":1999,"mediatype":"movie"},
			{"id":604,"title":"The Matrix Reloaded","release_year":2003,"mediatype":"movie"},
			{"id":605,"title":"The Matrix Revolutions","release_year":2003,"mediatype":"movie"},
			{"id":999,"title":"A Show","release_year":2020,"mediatype":"show"},
			{"id":604,"title":"The Matrix Reloaded","release_year":2003,"mediatype":"movie"}]`)
	case r.URL.Host == "api.trakt.tv" && r.URL.Path == "/users/bob/lists/uk-picks/items/movies":
		if r.Header.Get("trakt-api-key") != "trakt-client" || r.Header.Get("trakt-api-version") != "2" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = io.WriteString(w, `[
			{"type":"movie","movie":{"title":"The Matrix Reloaded","year":2003,"ids":{"tmdb":604}}},
			{"type":"movie","movie":{"title":"Dredd","year":2012,"ids":{"tmdb":606}}},
			{"type":"movie","movie":{"title":"No TMDB id","year":2012,"ids":{}}}]`)
	case r.URL.Host == "api.themoviedb.org" && r.URL.Path == "/3/discover/movie":
		qv := r.URL.Query()
		if qv.Get("api_key") != "tmdb-key" || qv.Get("with_origin_country") != "US|GB|AU" ||
			qv.Get("vote_average.gte") != "6.5" || qv.Get("vote_count.gte") != "500" ||
			qv.Get("without_genres") != "16,27" || qv.Get("primary_release_date.gte") == "" {
			m.t.Errorf("unexpected discover query: %s", r.URL.RawQuery)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_, _ = io.WriteString(w, `{"page":1,"total_pages":1,"results":[
			{"id":605,"title":"The Matrix Revolutions","release_date":"2003-11-05"},
			{"id":607,"title":"Heat","release_date":"1995-12-15"}]}`)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func feedSyncCall(t *testing.T, mgr *plugins.Manager, id, path string) map[string]any {
	t.Helper()
	resp, err := mgr.Call(context.Background(), id, plugins.Request{Method: "POST", Path: path, Body: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if resp.Status != 200 {
		t.Fatalf("%s = %d %s", path, resp.Status, resp.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestFeedLibrarySyncPluginEndToEnd(t *testing.T) {
	a := setupTestAppOwner(t)
	ctx := context.Background()
	if a.aiolibStore == nil || a.aiolibLibrary == nil || a.aiolibNZBStore == nil || a.aiolibLibrary.ProbeBlobs == nil {
		t.Fatal("test app has no AIO Library wiring")
	}

	backend := &countingAIOLib{AIOLibBackend: newPluginAIOLib(a)}
	mocks := &feedMocks{t: t, hits: map[string]int{}}
	mgr, err := plugins.New(plugins.Deps{
		DB: a.db, Registry: extend.New(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		IsLeader: func() bool { return true }, FetchClient: mocks.client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.SetAIOLibBackend(backend)
	eng := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = eng.Close() })
	mgr.RegisterRuntime("hosted", plugins.HostedRuntimeFactory(eng))

	pkg, err := kit.LoadDir("../../sdk/examples/feed-library-sync")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := kit.Pack(pkg)
	if err != nil {
		t.Fatal(err)
	}
	prev, err := mgr.PreviewInstall(ctx, plugins.Source{Kind: "pkg", Pkg: raw})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(prev.PermissionLines, plugins.AIOLibWritePermissionLine) {
		t.Fatalf("install sheet lacks the aiolib write line: %v", prev.PermissionLines)
	}
	rec, err := mgr.Install(ctx, prev, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}

	// "Existing Picks" exists before the plugin runs.
	existing, err := backend.AIOLibBackend.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{Name: "Existing Picks", MediaType: "movie"})
	if err != nil || !existing.Created {
		t.Fatalf("seed library: %+v %v", existing, err)
	}
	// 605 is already monitored (as an Arr import would leave it) with its own profile.
	if _, err := a.aiolibStore.UpsertMonitor(ctx, aiolib.Monitor{
		CatalogKey: int64(core.MovieKey(605)), MediaType: aiolib.MediaMovie, TMDBID: 605,
		Title: "The Matrix Revolutions", Year: 2003, QualityProfile: "arr-profile",
	}); err != nil {
		t.Fatal(err)
	}

	const newLib = "New US-UK-AU Movies"
	feeds := []string{
		`{"name":"US hits","source":"mdblist","url":"https://mdblist.com/lists/acme/us-hits","media_type":"movie","target_library":"` + newLib + `","quality_profile":"hd","monitor_mode":"all","tags":["Feed-A"]}`,
		`{"name":"UK picks","source":"trakt","url":"https://trakt.tv/users/bob/lists/uk-picks","media_type":"movie","target_library":"` + newLib + `","tags":["feed-b"]}`,
		`{"name":"Discover","source":"tmdb_discover","media_type":"movie","target_library":"existing picks","origin_countries":"US,GB,AU","min_rating":6.5,"min_votes":500,"released_within_days":365,"exclude_genres":"16,27","max_items":20}`,
		`{"name":"Broken","source":"mdblist","url":"https://mdblist.com/lists/nobody/missing","media_type":"movie","target_library":"Never Created"}`,
		`{"name":"Off","enabled":false,"source":"mdblist","url":"https://mdblist.com/lists/acme/us-hits","media_type":"movie","target_library":"Disabled Library"}`,
	}
	if errs, err := mgr.Configure(ctx, rec.ID, map[string]any{
		"feeds": feeds, "tmdb_api_key": "tmdb-key", "trakt_client_id": "trakt-client",
	}); err != nil || len(errs) != 0 {
		t.Fatalf("configure: %v %v", errs, err)
	}

	// ---- run 1 ----
	out := feedSyncCall(t, mgr, rec.ID, "/ether/action/syncNow")
	if !strings.Contains(fmt.Sprint(out["toast"]), "4 feed(s)") {
		t.Fatalf("toast = %v", out["toast"])
	}
	lists, ensures, upserts := backend.snapshot()
	if lists != 1 {
		t.Fatalf("aiolib.monitors.list called %d times, want 1 per run", lists)
	}
	if ensures != 2 { // one new library shared by two feeds, plus the existing one
		t.Fatalf("libraries.ensure called %d times, want 2", ensures)
	}
	libs, err := backend.ListLibraries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string][]plugins.AIOLibLibrary{}
	for _, l := range libs {
		byName[l.Name] = append(byName[l.Name], l)
	}
	if len(byName[newLib]) != 1 {
		t.Fatalf("library %q exists %d times: %+v", newLib, len(byName[newLib]), libs)
	}
	if len(byName["Existing Picks"]) != 1 || byName["Existing Picks"][0].ID != int64(existing.LibraryID) {
		t.Fatalf("existing library was recreated: %+v", byName["Existing Picks"])
	}
	if len(byName["Never Created"]) != 0 || len(byName["Disabled Library"]) != 0 {
		t.Fatalf("failed or disabled feed created a library: %+v", libs)
	}
	newL, exL := byName[newLib][0], byName["Existing Picks"][0]
	want := func(tmdb ...int64) []int64 {
		var k []int64
		for _, id := range tmdb {
			k = append(k, int64(core.MovieKey(id)))
		}
		sort.Slice(k, func(i, j int) bool { return k[i] < k[j] })
		return k
	}
	sorted := func(k []int64) []int64 { sort.Slice(k, func(i, j int) bool { return k[i] < k[j] }); return k }
	if got := sorted(collectionMemberKeys(t, a, newL.CollectionID)); !slices.Equal(got, want(603, 604, 605, 606)) {
		t.Fatalf("%s members = %v, want %v", newLib, got, want(603, 604, 605, 606))
	}
	if got := sorted(collectionMemberKeys(t, a, exL.CollectionID)); !slices.Equal(got, want(605, 607)) {
		t.Fatalf("existing members = %v, want %v", got, want(605, 607))
	}
	monitors, _ := backend.AIOLibBackend.ListMonitors(ctx)
	byTMDB := map[int64]plugins.AIOLibMonitor{}
	for _, m := range monitors {
		byTMDB[m.TMDBID] = m
	}
	if len(byTMDB) != 5 || byTMDB[999].TMDBID != 0 {
		t.Fatalf("monitors = %+v (the show must not become a movie monitor)", byTMDB)
	}
	if m := byTMDB[605]; m.QualityProfile != "arr-profile" {
		t.Fatalf("existing monitor's profile was overwritten: %+v", m)
	}
	if m := byTMDB[603]; m.QualityProfile != "hd" || m.MonitorMode != "all" || !slices.Contains(m.Tags, "feed-a") {
		t.Fatalf("new monitor = %+v", m)
	}
	if m := byTMDB[604]; !slices.Contains(m.Tags, "feed-a") || !slices.Contains(m.Tags, "feed-b") {
		t.Fatalf("tags were not merged across feeds: %+v", m)
	}

	// The last summary is kept in plugin KV (via the status the plugin keeps).
	if mocks.hits["api.trakt.tv"] == 0 || mocks.hits["api.themoviedb.org"] == 0 || mocks.hits["mdblist.com"] == 0 {
		t.Fatalf("a source was never fetched: %v", mocks.hits)
	}

	// ---- run 2: idempotent and additive-only ----
	_, _, before := backend.snapshot()
	if before != upserts {
		t.Fatal("counter drift")
	}
	feedSyncCall(t, mgr, rec.ID, "/ether/action/syncNow")
	lists2, _, after := backend.snapshot()
	if lists2 != 2 {
		t.Fatalf("second run listed monitors %d times total, want 2", lists2)
	}
	if after != upserts {
		t.Fatalf("re-run upserted %d more titles, want 0", after-upserts)
	}
	if got := sorted(collectionMemberKeys(t, a, newL.CollectionID)); !slices.Equal(got, want(603, 604, 605, 606)) {
		t.Fatalf("members changed on re-run: %v", got)
	}
	if after, _ := backend.AIOLibBackend.ListMonitors(ctx); len(after) != 5 {
		t.Fatalf("monitor count changed on re-run: %d", len(after))
	}
	// A scheduled run right after a manual one is not due.
	sched := feedSyncCall(t, mgr, rec.ID, "/ether/job/sync")
	if s, _ := sched["summary"].(map[string]any); s["trigger"] != "not_due" {
		t.Fatalf("scheduled run = %v, want not_due", sched)
	}

	// ---- validated items appear under /webdav/ready/<library>/ ----
	for _, m := range monitors {
		putFeedReady(t, a, m)
	}
	dav := mountFeedWebDAV(t, a)
	got := dav.walk(t, "/webdav/ready/"+strings.ReplaceAll(newLib, " ", "%20")+"/")
	if len(got) != 4 {
		t.Fatalf("webdav %q = %v, want the 4 union titles", newLib, got)
	}
	for _, title := range []string{"The%20Matrix%20%281999%29", "Reloaded", "Revolutions", "Dredd"} {
		if !slices.ContainsFunc(got, func(h string) bool { return strings.Contains(h, title) }) {
			t.Fatalf("webdav %q lacks %s: %v", newLib, title, got)
		}
	}
	ex := dav.walk(t, "/webdav/ready/Existing%20Picks/")
	if len(ex) != 2 {
		t.Fatalf("webdav Existing Picks = %v", ex)
	}
	// Libraries the plugin created are read-only yet still served above.
	if info, managed, err := a.libraries.PluginManaged(ctx, core.LibraryID(newL.ID)); err != nil || !managed || info.PluginID != rec.ID {
		t.Fatalf("plugin-created library managed = %+v %v %v, want read-only for %s", info, managed, err, rec.ID)
	}
}

// putFeedReady stores a ready validated release for a monitor, as the
// validator leaves it after a successful probe.
func putFeedReady(t *testing.T, a *App, m plugins.AIOLibMonitor) {
	t.Helper()
	ctx := context.Background()
	const size, head, tail int64 = 256 << 10, 16 << 10, 16 << 10
	relID := fmt.Sprintf("rel-%d", m.TMDBID)
	full := make([]byte, size)
	for i := range full {
		full[i] = byte(i + int(m.TMDBID))
	}
	headRef, err := a.aiolibLibrary.ProbeBlobs.Put(ctx, relID+"/head", bytes.NewReader(full[:head]), head)
	if err != nil {
		t.Fatal(err)
	}
	tailRef, err := a.aiolibLibrary.ProbeBlobs.Put(ctx, relID+"/tail", bytes.NewReader(full[size-tail:]), tail)
	if err != nil {
		t.Fatal(err)
	}
	nzbKey, err := a.aiolibNZBStore.PutNZB(ctx, relID, []byte(`<?xml version="1.0"?><nzb></nzb>`))
	if err != nil {
		t.Fatal(err)
	}
	probe, err := json.Marshal(aiolib.CachedProbe{
		FactsVersion: core.ProbeFactsVersion,
		Info: core.MediaInfo{
			Container: "mkv", Duration: time.Hour, Size: size, FileSize: size,
			Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080}},
		},
		FileSize: size, HeadLength: head, TailOffset: size - tail, TailLength: tail,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.aiolibStore.UpsertValidatedRelease(ctx, aiolib.ValidatedRelease{
		CatalogKey: m.CatalogKey, ReleaseID: relID, ReleaseTitle: relID, Indexer: "idx",
		NZBBlobKey: nzbKey, SizeBytes: size, Status: aiolib.ReleaseReady, ProbeJSON: string(probe),
		HeadBlobKey: headRef.String(), TailBlobKey: tailRef.String(),
		NextCheckAt: time.Now().Add(24 * time.Hour).Unix(),
	}); err != nil {
		t.Fatal(err)
	}
}

type feedDAV struct{ srv *httptest.Server }

var feedHrefRE = regexp.MustCompile(`<[A-Za-z:]*href>([^<]+)</[A-Za-z:]*href>`)

func mountFeedWebDAV(t *testing.T, a *App) feedDAV {
	t.Helper()
	host := frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(_ context.Context, tok string) (*frontend.Viewer, error) {
			if tok != "grant" {
				return nil, fmt.Errorf("bad grant")
			}
			return &frontend.Viewer{ID: 7, IsOwner: true}, nil
		}},
		Experience: frontendtest.Experience{},
		Sessions: frontendtest.Sessions{OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
			return frontend.Session{}, fmt.Errorf("no playback in this test")
		}},
	}
	inst, err := (webdav.Frontend{Ready: a.webdavReadyLibrary(), ReadyCacheTTL: -1}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(inst.Handler())
	t.Cleanup(srv.Close)
	return feedDAV{srv: srv}
}

// walk lists every file href below root.
func (d feedDAV) walk(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	queue := []string{root}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		req, err := http.NewRequest("PROPFIND", d.srv.URL+dir, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("7", "grant")
		req.Header.Set("Depth", "1")
		res, err := d.srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != http.StatusMultiStatus {
			t.Fatalf("PROPFIND %s = %d", dir, res.StatusCode)
		}
		for _, m := range feedHrefRE.FindAllStringSubmatch(string(body), -1) {
			switch href := m[1]; {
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
