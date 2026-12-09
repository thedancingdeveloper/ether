package examples_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/agent/tools"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/personalize"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/plugins/kit"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	nzbvaultKey     = "test-read-only-key"
	nzbvaultCatalog = "http://nzbvault-catalog.nzbvault.svc:8080"
)

// fakeNzbvault serves /api/v1/titles/available with a cursor that is the
// next item offset. It records every request it answers.
type fakeNzbvault struct {
	mu       sync.Mutex
	movies   []map[string]any
	shows    []map[string]any
	etag     string
	status   int    // non-zero: answer every request with this status
	rawBody  string // non-empty: answer every request with this body
	requests []*http.Request
}

func (f *fakeNzbvault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, r.Clone(context.Background()))
	if r.URL.Path != "/api/v1/titles/available" {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Authorization") != "Bearer "+nzbvaultKey {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if f.status != 0 {
		http.Error(w, "upstream failure", f.status)
		return
	}
	if f.rawBody != "" {
		_, _ = io.WriteString(w, f.rawBody)
		return
	}
	var all []map[string]any
	switch r.URL.Query().Get("type") {
	case "movie":
		all = f.movies
	case "tv":
		all = f.shows
	default:
		http.Error(w, "bad type", http.StatusBadRequest)
		return
	}
	start := 0
	if c := r.URL.Query().Get("cursor"); c != "" {
		start, _ = strconv.Atoi(c)
	} else if f.etag != "" {
		if r.Header.Get("If-None-Match") == f.etag {
			w.Header().Set("ETag", f.etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", f.etag)
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 500 {
		limit = 500
	}
	end := min(start+limit, len(all))
	next := ""
	if end < len(all) {
		next = strconv.Itoa(end)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"items": all[start:end], "next_cursor": next})
}

func (f *fakeNzbvault) reset() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = nil
}

func (f *fakeNzbvault) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeNzbvault) set(fn func(*fakeNzbvault)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func nzbvaultMovies(n int) []map[string]any {
	out := make([]map[string]any, 0, n)
	for i := range n {
		out = append(out, map[string]any{
			"tmdb_id": 100000 + i, "imdb_id": fmt.Sprintf("tt%07d", 1000000+i),
			"type": "movie", "first_seen": "2026-12-01T00:00:00Z", "last_verified": "2026-12-08T00:00:00Z",
		})
	}
	return out
}

// nzbvaultHost is the plugin host for the hosted-runtime test. HTTPFetch
// forwards to the fake nzbvault server, keeping the plugin's path and query.
type nzbvaultHost struct {
	fixtureHost
	mu       sync.Mutex
	secret   string
	upstream string
	urls     []string
}

func (h *nzbvaultHost) SecretGet(_ context.Context, name string) (string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if name != "apiKey" {
		return "", fmt.Errorf("undeclared secret %q", name)
	}
	return h.secret, nil
}

func (h *nzbvaultHost) HTTPFetch(ctx context.Context, r plugins.FetchRequest) (plugins.FetchResponse, error) {
	h.mu.Lock()
	h.urls = append(h.urls, r.URL)
	h.mu.Unlock()
	u, err := url.Parse(r.URL)
	if err != nil {
		return plugins.FetchResponse{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.upstream+u.RequestURI(), nil)
	if err != nil {
		return plugins.FetchResponse{}, err
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return plugins.FetchResponse{}, err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	hdr := map[string]string{}
	for k, v := range resp.Header {
		hdr[k] = v[0]
	}
	return plugins.FetchResponse{Status: resp.StatusCode, Headers: hdr, Body: body}, nil
}

func packNzbvaultLists(t *testing.T) *kit.Package {
	t.Helper()
	ctx := context.Background()
	pkg, err := kit.LoadDir("nzbvault-lists")
	if err != nil {
		t.Fatal(err)
	}
	if rep := kit.Check(ctx, pkg); !rep.OK {
		t.Fatalf("source check failed: %+v", rep.Errors)
	}
	raw, err := kit.Pack(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if out := os.Getenv("NZBVAULT_LISTS_PKG_OUT"); out != "" {
		if err := os.WriteFile(out, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s (%d bytes)", out, len(raw))
	}
	packed, err := kit.LoadPkgBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	if rep := kit.Check(ctx, packed); !rep.OK {
		t.Fatalf("packed check failed: %+v", rep.Errors)
	}
	return packed
}

func TestNzbvaultListsPackage(t *testing.T) {
	packed := packNzbvaultLists(t)
	m := packed.Manifest
	if m.Ether.Runtime.Entry != "dist/plugin.js" {
		t.Fatalf("packed entry = %q, want dist/plugin.js", m.Ether.Runtime.Entry)
	}
	if m.Ether.Kind != "integration" || !m.HasCapability(plugins.CapListSource) {
		t.Fatalf("kind=%q caps=%v, want integration with list_source", m.Ether.Kind, m.Ether.Capabilities)
	}
	if got := m.Ether.Permissions.Network; len(got) != 1 || got[0] != "nzbvault-catalog.nzbvault.svc" {
		t.Fatalf("network = %v", got)
	}
	if got := m.Ether.Permissions.Secrets; len(got) != 1 || got[0] != "apiKey" {
		t.Fatalf("secrets = %v", got)
	}
	for key, typ := range map[string]string{"movies": "movie", "shows": "series"} {
		ls, ok := m.ListSource(key)
		if !ok {
			t.Fatalf("list %s missing", key)
		}
		if ls.Refresh != "1h" || ls.RequestedItems() != plugins.MaxListItems {
			t.Fatalf("list %s refresh=%q items=%d", key, ls.Refresh, ls.RequestedItems())
		}
		if ls.Catalog != typ+"/"+key {
			t.Fatalf("list %s catalog = %q", key, ls.Catalog)
		}
	}
}

func TestNzbvaultListsHostedRuntime(t *testing.T) {
	ctx := context.Background()
	packed := packNzbvaultLists(t)

	shows := []map[string]any{
		{"tvdb_id": 81189, "tmdb_id": 1396, "imdb_id": "tt0903747", "type": "tv"},
		{"tvdb_id": 121361, "type": "tv"},
		{"imdb_id": "tt0944947", "type": "tv"},
		{"type": "tv"},                         // no ids: skipped
		{"tmdb_id": 1396, "type": "tv"},        // duplicate: skipped
		{"imdb_id": "not-an-id", "type": "tv"}, // invalid id: skipped
	}
	nz := &fakeNzbvault{movies: nzbvaultMovies(2600), shows: shows, etag: `"v1"`}
	srv := httptest.NewServer(nz)
	defer srv.Close()

	host := &nzbvaultHost{
		fixtureHost: fixtureHost{kv: map[string][]byte{}, settings: map[string]any{}},
		secret:      nzbvaultKey,
		upstream:    srv.URL,
	}
	engine := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer engine.Close()
	rt, err := plugins.HostedRuntimeFactory(engine)(plugins.Installed{
		ID: packed.Manifest.ID, Manifest: packed.Manifest, Host: host,
		Files: func(p string) ([]byte, bool) { v, ok := packed.Files[p]; return v, ok },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	call := func(path string) plugins.Response {
		t.Helper()
		resp, err := rt.Call(ctx, plugins.Request{Method: "GET", Path: path})
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		return resp
	}
	type page struct {
		Metas []struct {
			ID     string `json:"id"`
			Type   string `json:"type"`
			TMDBID int    `json:"tmdb_id"`
			IMDBID string `json:"imdb_id"`
			TVDBID int    `json:"tvdb_id"`
		} `json:"metas"`
		HasMore bool `json:"hasMore"`
	}
	read := func(path string) page {
		t.Helper()
		resp := call(path)
		if resp.Status != 200 {
			t.Fatalf("GET %s: status %d %s", path, resp.Status, resp.Body)
		}
		var p page
		if err := json.Unmarshal(resp.Body, &p); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// Movies: skip 0 syncs four upstream pages of 500 and stops at 2,000.
	first := read("/catalog/movie/movies.json")
	if len(first.Metas) != 500 || !first.HasMore {
		t.Fatalf("movies page 0: %d metas hasMore=%v", len(first.Metas), first.HasMore)
	}
	if m := first.Metas[0]; m.ID != "tmdb:100000" || m.Type != "movie" || m.TMDBID != 100000 || m.IMDBID != "tt1000000" {
		t.Fatalf("first movie meta = %+v", m)
	}
	if n := nz.count(); n != 4 {
		t.Fatalf("movie sync made %d upstream requests, want 4", n)
	}
	for i, r := range nz.requests {
		q := r.URL.Query()
		if q.Get("type") != "movie" || q.Get("limit") != "500" {
			t.Fatalf("request %d query = %s", i, r.URL.RawQuery)
		}
		if want := map[int]string{0: "", 1: "500", 2: "1000", 3: "1500"}[i]; q.Get("cursor") != want {
			t.Fatalf("request %d cursor = %q, want %q", i, q.Get("cursor"), want)
		}
		if r.Header.Get("Authorization") != "Bearer "+nzbvaultKey {
			t.Fatal("missing bearer auth")
		}
	}
	if !strings.HasPrefix(host.urls[0], nzbvaultCatalog+"/api/v1/titles/available?") {
		t.Fatalf("plugin fetched %q, want the default catalogue URL", host.urls[0])
	}
	// Later skip pages come from the cache.
	var total = len(first.Metas)
	for skip := 500; ; skip += 500 {
		p := read(fmt.Sprintf("/catalog/movie/movies/skip=%d.json", skip))
		total += len(p.Metas)
		if !p.HasMore {
			break
		}
	}
	if total != plugins.MaxListItems {
		t.Fatalf("movies total = %d, want %d", total, plugins.MaxListItems)
	}
	if n := nz.count(); n != 4 {
		t.Fatalf("skip pages hit upstream: %d requests", n)
	}

	// Shows: tv type, ids kept, invalid and duplicate items dropped.
	nz.reset()
	sp := read("/catalog/series/shows.json")
	if len(sp.Metas) != 3 || sp.HasMore {
		t.Fatalf("shows = %+v", sp)
	}
	if got := []string{sp.Metas[0].ID, sp.Metas[1].ID, sp.Metas[2].ID}; got[0] != "tmdb:1396" || got[1] != "tvdb:121361" || got[2] != "tt0944947" {
		t.Fatalf("show ids = %v", got)
	}
	if sp.Metas[0].TVDBID != 81189 || sp.Metas[0].IMDBID != "tt0903747" || sp.Metas[0].Type != "series" {
		t.Fatalf("show meta = %+v", sp.Metas[0])
	}
	if q := nz.requests[0].URL.Query(); q.Get("type") != "tv" {
		t.Fatalf("shows query = %s", nz.requests[0].URL.RawQuery)
	}

	// A fresh cache answers skip 0 without a request; a stale one revalidates
	// with If-None-Match and keeps the list on 304.
	nz.reset()
	read("/catalog/movie/movies.json")
	if n := nz.count(); n != 0 {
		t.Fatalf("fresh cache made %d requests", n)
	}
	ageCache(t, host, "list:movies")
	if p := read("/catalog/movie/movies.json"); len(p.Metas) != 500 {
		t.Fatalf("304 revalidation lost the list: %d", len(p.Metas))
	}
	if n := nz.count(); n != 1 || nz.requests[0].Header.Get("If-None-Match") != `"v1"` {
		t.Fatalf("revalidation: %d requests, If-None-Match=%q", n, nz.requests[0].Header.Get("If-None-Match"))
	}

	// Empty list.
	nz.set(func(f *fakeNzbvault) { f.shows, f.etag = nil, `"v2"` })
	ageCache(t, host, "list:shows")
	if p := read("/catalog/series/shows.json"); len(p.Metas) != 0 || p.HasMore {
		t.Fatalf("empty shows = %+v", p)
	}

	// Errors: upstream 5xx, malformed JSON, missing items, bad key, no key.
	for _, tc := range []struct {
		name   string
		setup  func()
		status int
		msg    string
	}{
		{"server error", func() { nz.set(func(f *fakeNzbvault) { f.status = 503 }) }, 502, "HTTP 503"},
		{"malformed json", func() { nz.set(func(f *fakeNzbvault) { f.rawBody = "{not json" }) }, 502, "invalid JSON"},
		{"missing items", func() { nz.set(func(f *fakeNzbvault) { f.rawBody = `{"next_cursor":""}` }) }, 502, "items list"},
		{"rejected key", func() { host.mu.Lock(); host.secret = "wrong"; host.mu.Unlock() }, 401, "refused the API key"},
		{"no key", func() { host.mu.Lock(); host.secret = ""; host.mu.Unlock() }, 401, "Add the nzbvault API key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			nz.set(func(f *fakeNzbvault) { f.status, f.rawBody = 0, "" })
			host.mu.Lock()
			host.secret = nzbvaultKey
			host.mu.Unlock()
			tc.setup()
			ageCache(t, host, "list:movies")
			resp := call("/catalog/movie/movies.json")
			if resp.Status != tc.status || !strings.Contains(string(resp.Body), tc.msg) {
				t.Fatalf("status=%d body=%s, want %d containing %q", resp.Status, resp.Body, tc.status, tc.msg)
			}
		})
	}
	nz.set(func(f *fakeNzbvault) { f.status, f.rawBody = 0, "" })
	host.mu.Lock()
	host.secret = nzbvaultKey
	host.mu.Unlock()

	// Unknown catalogs and type mismatches are 404.
	for _, p := range []string{"/catalog/series/movies.json", "/catalog/movie/other.json"} {
		if resp := call(p); resp.Status != 404 {
			t.Fatalf("%s status = %d", p, resp.Status)
		}
	}

	// A configured base URL is used, trailing slash trimmed.
	host.mu.Lock()
	host.settings = map[string]any{"baseUrl": "http://other-catalog.example:9090/"}
	host.urls = nil
	host.mu.Unlock()
	ageCache(t, host, "list:shows")
	read("/catalog/series/shows.json")
	if !strings.HasPrefix(host.urls[0], "http://other-catalog.example:9090/api/v1/titles/available?type=tv") {
		t.Fatalf("custom base URL fetch = %q", host.urls[0])
	}

	// Connection test reports the movie count.
	resp := call("/ether/test")
	if !strings.Contains(string(resp.Body), `"ok":true`) || !strings.Contains(string(resp.Body), "2000 movies") {
		t.Fatalf("test = %s", resp.Body)
	}
}

// ageCache backdates a cached list so the next skip-0 read syncs again.
func ageCache(t *testing.T, h *nzbvaultHost, key string) {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	raw, ok := h.kv[key]
	if !ok {
		return
	}
	var v map[string]any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	v["at"] = 0
	h.kv[key], _ = json.Marshal(v)
}

// redirectTransport sends every request to the fake nzbvault server and
// records the host the plugin asked for.
type redirectTransport struct {
	target *url.URL
	mu     sync.Mutex
	hosts  []string
}

func (rt *redirectTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.hosts = append(rt.hosts, req.URL.Host)
	rt.mu.Unlock()
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = rt.target.Scheme, rt.target.Host
	out.Host = ""
	return http.DefaultTransport.RoundTrip(out)
}

// TestNzbvaultListsManagerEndToEnd installs the package through the plugin
// manager, stores the API key as a plugin secret, and previews catalogue
// collections fed by each list.
func TestNzbvaultListsManagerEndToEnd(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db := store.OpenTest(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	cat, err := catalog.New(db, nil, config.Catalog{Language: "en-US", Region: "US", MinPopularity: 1, MinVotes: 1}, log)
	if err != nil {
		t.Fatal(err)
	}
	seed := []core.Title{
		{Key: core.MovieKey(603), Type: core.TypeMovie, IDs: core.IDs{TMDB: 603, IMDB: "tt0133093"}, Title: "Available Movie", Year: 1999, Released: time.Date(1999, 3, 31, 0, 0, 0, 0, time.UTC), Rating: 8, Popularity: 80, VoteCount: 1000},
		{Key: core.MovieKey(604), Type: core.TypeMovie, IDs: core.IDs{TMDB: 604, IMDB: "tt0234215"}, Title: "Missing Movie", Year: 2003, Released: time.Date(2003, 5, 15, 0, 0, 0, 0, time.UTC), Rating: 7, Popularity: 70, VoteCount: 900},
		{Key: core.ShowKey(1396), Type: core.TypeShow, IDs: core.IDs{TMDB: 1396, IMDB: "tt0903747", TVDB: 81189}, Title: "Available Show", Year: 2008, Released: time.Date(2008, 1, 20, 0, 0, 0, 0, time.UTC), Rating: 9, Popularity: 90, VoteCount: 2000},
	}
	for _, title := range seed {
		if err := cat.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	cols, err := collections.New(db, cat, log, collections.WithIndexTTL(time.Hour), collections.WithLiveTTL(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	pers, err := personalize.New(personalize.Options{DB: db, Catalog: cat, Collections: cols, Logger: log, RefreshEvery: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pers.Close() })

	nz := &fakeNzbvault{
		movies: []map[string]any{{"tmdb_id": 603, "imdb_id": "tt0133093", "type": "movie"}},
		shows:  []map[string]any{{"tvdb_id": 81189, "type": "tv"}},
	}
	srv := httptest.NewServer(nz)
	defer srv.Close()
	target, _ := url.Parse(srv.URL)
	transport := &redirectTransport{target: target}

	engine := wasm.NewEngine(log)
	defer engine.Close()
	reg := extend.New()
	mgr, err := plugins.New(plugins.Deps{
		DB: db, Sealer: cfg, Registry: reg, Tools: tools.NewCatalogue(), Logger: log,
		IsLeader:     func() bool { return true },
		CheckPackage: kit.CheckInstall,
		FetchClient:  &http.Client{Transport: transport},
	})
	if err != nil {
		t.Fatal(err)
	}
	mgr.RegisterRuntime("hosted", plugins.HostedRuntimeFactory(engine))
	adapters.Attach(mgr, cols, pers, nil)
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}

	pkg, err := kit.LoadDir("nzbvault-lists")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := kit.Pack(pkg)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := mgr.PreviewInstall(ctx, plugins.Source{Kind: "pkg", Pkg: raw})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := mgr.Install(ctx, preview, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.Configure(ctx, rec.ID, map[string]any{"baseUrl": nzbvaultCatalog, "apiKey": nzbvaultKey}); err != nil {
		t.Fatalf("Configure: %v", err)
	}

	moviesKind := extend.PluginID(rec.ID, "movies")
	showsKind := extend.PluginID(rec.ID, "shows")
	for _, k := range []string{moviesKind, showsKind} {
		if _, ok := cols.KindRegistry().Lookup(k); !ok {
			t.Fatalf("collection source %s not registered", k)
		}
	}

	moviesPrev, err := cols.Preview(ctx, core.CollectionSpec{
		Name: "Movies in nzbvault", MediaType: "movie",
		Sources: []core.CollectionSource{{Kind: moviesKind}}, Sort: "source", Refresh: "daily",
	}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(moviesPrev.Items) != 1 || moviesPrev.Items[0].Key != core.MovieKey(603) {
		t.Fatalf("movies preview = %+v (warnings %v)", moviesPrev.Items, moviesPrev.Warnings)
	}
	showsPrev, err := cols.Preview(ctx, core.CollectionSpec{
		Name: "Shows in nzbvault", MediaType: "show",
		Sources: []core.CollectionSource{{Kind: showsKind}}, Sort: "source", Refresh: "daily",
	}, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(showsPrev.Items) != 1 || showsPrev.Items[0].Key != core.ShowKey(1396) {
		t.Fatalf("shows preview = %+v (warnings %v)", showsPrev.Items, showsPrev.Warnings)
	}

	transport.mu.Lock()
	defer transport.mu.Unlock()
	if len(transport.hosts) == 0 {
		t.Fatal("no request reached nzbvault")
	}
	for _, h := range transport.hosts {
		if h != "nzbvault-catalog.nzbvault.svc:8080" {
			t.Fatalf("plugin fetched host %q", h)
		}
	}
	for _, r := range nz.requests {
		if r.Header.Get("Authorization") != "Bearer "+nzbvaultKey {
			t.Fatalf("request without the stored key: %v", r.URL)
		}
	}
}
