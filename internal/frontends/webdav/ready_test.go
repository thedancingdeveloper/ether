package webdav

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
)

type fakeReady struct {
	entries []ReadyEntry
	data    map[string][]byte

	mu    sync.Mutex
	calls int
	err   error
	gate  chan struct{} // when set, ReadyEntries blocks until it is closed
}

func (f *fakeReady) ReadyEntries(context.Context) ([]ReadyEntry, error) {
	f.mu.Lock()
	f.calls++
	gate, entries, err := f.gate, append([]ReadyEntry(nil), f.entries...), f.err
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	return entries, err
}

func (f *fakeReady) entriesCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}
func readyServer(t *testing.T, ready *fakeReady) (*httptest.Server, func(method, path string, hdr map[string]string) (int, string, http.Header)) {
	t.Helper()
	return readyServerWith(t, Frontend{Ready: ready})
}

func readyServerWith(t *testing.T, fe Frontend) (*httptest.Server, func(method, path string, hdr map[string]string) (int, string, http.Header)) {
	t.Helper()
	identity := frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
		switch token {
		case "grant":
			return &frontend.Viewer{ID: 7, IsOwner: true}, nil
		case "delegated":
			return &frontend.Viewer{ID: 9, IsOwner: true, Delegated: true}, nil
		case "viewer":
			return &frontend.Viewer{ID: 8}, nil
		}
		return nil, errors.New("bad grant")
	}}
	sessions := frontendtest.Sessions{OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
		t.Fatal("ready tree opened a playback session")
		return frontend.Session{}, nil
	}}
	host := frontend.Host{Identity: identity, Experience: frontendtest.Experience{}, Sessions: sessions}
	inst, err := fe.Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(inst.Handler())
	t.Cleanup(srv.Close)
	do := func(method, path string, hdr map[string]string) (int, string, http.Header) {
		req, err := http.NewRequest(method, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		switch user := hdr["X-Test-User"]; user {
		case "":
			req.SetBasicAuth("7", "grant")
		case "anonymous":
		default:
			id, token, _ := strings.Cut(user, ":")
			req.SetBasicAuth(id, token)
		}
		delete(hdr, "X-Test-User")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body), res.Header
	}
	return srv, do
}

func newFakeReady() *fakeReady {
	movie := bytes.Repeat([]byte("0123456789abcdef"), 16) // 256 bytes
	ep := bytes.Repeat([]byte("ZYXWVUTSRQPONMLK"), 16)
	checked := time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC)
	return &fakeReady{
		entries: []ReadyEntry{
			{Key: 101, Item: 101, Title: "Heat", Year: 1995, ReleaseID: "rel-heat", Size: int64(len(movie)), CheckedAt: checked},
			{Key: 202, Item: andorItem, Show: true, Title: "Andor", Season: 1, Episode: 2, ReleaseID: "rel-andor", Size: int64(len(ep)), CheckedAt: checked},
		},
		data: map[string][]byte{"rel-heat": movie, "rel-andor": ep},
	}
}

// andorItem is the playable episode key of the Andor entry.
const andorItem frontend.RatingKey = 2020102

const andorFile = "/webdav/ready/TV/Andor/Season%2001/Andor%20-%20S01E02.mkv"

const heatFile = "/webdav/ready/Movies/Heat%20%281995%29/Heat%20%281995%29.mkv"

func TestReadyTreeIsOwnerOnly(t *testing.T) {
	_, do := readyServer(t, newFakeReady())
	cases := []struct {
		method, path string
		hdr          map[string]string
		ownerStatus  int
	}{
		{"OPTIONS", "/webdav/ready", nil, http.StatusNoContent},
		{"OPTIONS", heatFile, nil, http.StatusNoContent},
		{"PROPFIND", "/webdav/ready/", map[string]string{"Depth": "1"}, http.StatusMultiStatus},
		{"PROPFIND", heatFile, map[string]string{"Depth": "0"}, http.StatusMultiStatus},
		{http.MethodHead, heatFile, nil, http.StatusOK},
		// Bytes go to the stream path, which this host leaves unavailable.
		{http.MethodGet, heatFile, map[string]string{"Range": "bytes=0-15"}, http.StatusServiceUnavailable},
	}
	callers := []struct {
		user string
		want func(owner int) int
	}{
		{"", func(owner int) int { return owner }},
		{"8:viewer", func(int) int { return http.StatusForbidden }},
		{"9:delegated", func(int) int { return http.StatusForbidden }},
		{"anonymous", func(int) int { return http.StatusUnauthorized }},
	}
	for _, c := range cases {
		for _, caller := range callers {
			hdr := map[string]string{"X-Test-User": caller.user}
			for k, v := range c.hdr {
				hdr[k] = v
			}
			if got, _, _ := do(c.method, c.path, hdr); got != caller.want(c.ownerStatus) {
				t.Errorf("%q %s %s = %d, want %d", caller.user, c.method, c.path, got, caller.want(c.ownerStatus))
			}
		}
	}
	// Regular viewers keep the rest of /webdav, and the root does not list ready.
	viewer := func(depth string) map[string]string {
		return map[string]string{"X-Test-User": "8:viewer", "Depth": depth}
	}
	if got, _, _ := do("OPTIONS", "/webdav/", viewer("")); got != http.StatusNoContent {
		t.Errorf("viewer OPTIONS /webdav/ = %d, want 204", got)
	}
	if got, body, _ := do("PROPFIND", "/webdav/", viewer("1")); got != http.StatusMultiStatus || strings.Contains(body, "/webdav/ready") {
		t.Errorf("viewer PROPFIND /webdav/ = %d %s", got, body)
	}
}

func TestReadyTreeOptionsAndPropfind(t *testing.T) {
	ready := newFakeReady()
	_, do := readyServer(t, ready)

	if status, _, h := do("OPTIONS", "/webdav/ready/", nil); status != http.StatusNoContent || h.Get("DAV") != "1" || !strings.Contains(h.Get("Allow"), "PROPFIND") {
		t.Fatalf("OPTIONS %d %v", status, h)
	}
	status, body, _ := do("PROPFIND", "/webdav/ready/", map[string]string{"Depth": "1"})
	if status != http.StatusMultiStatus || !strings.Contains(body, "/webdav/ready/Movies/") || !strings.Contains(body, "/webdav/ready/TV/") {
		t.Fatalf("root %d %s", status, body)
	}
	for _, depth := range []string{"infinity", ""} {
		if status, _, _ := do("PROPFIND", "/webdav/ready/", map[string]string{"Depth": depth}); status != http.StatusForbidden {
			t.Fatalf("Depth %q = %d, want 403", depth, status)
		}
	}
	status, body, _ = do("PROPFIND", "/webdav/ready/Movies/Heat%20%281995%29/", map[string]string{"Depth": "1"})
	if status != http.StatusMultiStatus ||
		!strings.Contains(body, "Heat (1995).mkv") ||
		!strings.Contains(body, "<getcontentlength>256</getcontentlength>") ||
		!strings.Contains(body, `<getetag>&#34;rel-heat-256&#34;</getetag>`) ||
		!strings.Contains(body, "<getlastmodified>Mon, 30 Nov 2026 08:00:00 GMT</getlastmodified>") {
		t.Fatalf("movie dir %d %s", status, body)
	}
	status, body, _ = do("PROPFIND", "/webdav/ready/TV/Andor/Season%2001/Andor%20-%20S01E02.mkv", map[string]string{"Depth": "0"})
	if status != http.StatusMultiStatus || !strings.Contains(body, "<getcontentlength>256</getcontentlength>") || !strings.Contains(body, "rel-andor-256") {
		t.Fatalf("episode %d %s", status, body)
	}
	if status, _, _ := do("PROPFIND", "/webdav/ready/Movies/Nope/", map[string]string{"Depth": "0"}); status != http.StatusNotFound {
		t.Fatalf("missing = %d", status)
	}
	// Only ready entries are listed: nothing else under Movies.
	_, body, _ = do("PROPFIND", "/webdav/ready/Movies/", map[string]string{"Depth": "1"})
	if strings.Count(body, "<response>") != 2 {
		t.Fatalf("movies listing %s", body)
	}
}

func TestReadyHeadAndValidatorsAreStable(t *testing.T) {
	ready := newFakeReady()
	_, do := readyServer(t, ready)

	status, _, h := do("HEAD", heatFile, nil)
	if status != 200 || h.Get("Content-Length") != "256" || h.Get("Accept-Ranges") != "bytes" || h.Get("ETag") != `"rel-heat-256"` || h.Get("Last-Modified") != "Mon, 30 Nov 2026 08:00:00 GMT" {
		t.Fatalf("HEAD %d %v", status, h)
	}
	_, _, h2 := do("HEAD", heatFile, nil)
	if h2.Get("ETag") != h.Get("ETag") || h2.Get("Last-Modified") != h.Get("Last-Modified") {
		t.Fatal("validators changed between requests")
	}
	if status, body, h := do("GET", heatFile, map[string]string{"If-None-Match": `"other", "rel-heat-256"`}); status != http.StatusNotModified || body != "" || h.Get("ETag") != `"rel-heat-256"` {
		t.Fatalf("If-None-Match %d %q", status, body)
	}
	if status, _, _ := do("HEAD", heatFile, map[string]string{"If-None-Match": `W/"rel-heat-256"`}); status != http.StatusNotModified {
		t.Fatalf("weak If-None-Match %d", status)
	}
	if status, _, _ := do("GET", heatFile, map[string]string{"If-Modified-Since": "Mon, 30 Nov 2026 08:00:00 GMT"}); status != http.StatusNotModified {
		t.Fatalf("If-Modified-Since %d", status)
	}
	if status, _, _ := do("GET", heatFile, map[string]string{"If-Match": `"stale-1"`}); status != http.StatusPreconditionFailed {
		t.Fatalf("If-Match %d", status)
	}
	if status, _, h := do("HEAD", heatFile, map[string]string{"Range": "bytes=0-9"}); status != http.StatusPartialContent || h.Get("Content-Range") != "bytes 0-9/256" || h.Get("Content-Length") != "10" {
		t.Fatalf("ranged HEAD %d %v", status, h)
	}
}

func TestReadyGetStreamsThePlayableItem(t *testing.T) {
	ready := newFakeReady()
	clock := &fakeClock{t: time.Date(2026, 12, 9, 7, 0, 0, 0, time.UTC)}
	rec, get := graceServer(t, ready, clock)

	if code := get(http.MethodGet, heatFile, "bytes=0-63"); code != http.StatusPartialContent {
		t.Fatalf("movie GET = %d", code)
	}
	if code := get(http.MethodGet, andorFile, "bytes=0-15"); code != http.StatusPartialContent {
		t.Fatalf("episode GET = %d", code)
	}
	if code := get(http.MethodGet, heatFile, ""); code != http.StatusPartialContent {
		t.Fatalf("full GET = %d", code)
	}
	// A movie plays its own key; an episode plays the episode key, never the
	// show key the tree groups it under.
	if n := len(rec.ids[101]); n != 2 {
		t.Fatalf("movie streams = %d, want 2", n)
	}
	if n := len(rec.ids[andorItem]); n != 1 {
		t.Fatalf("episode streams = %d, want 1", n)
	}
	if n := len(rec.ids[202]); n != 0 {
		t.Fatalf("show key streamed %d times", n)
	}
}

func TestReadyRangeEdgeCases(t *testing.T) {
	ready := newFakeReady()
	_, do := readyServer(t, ready)

	for _, rng := range []string{"bytes=256-", "bytes=1000-2000", "bytes=-0"} {
		status, _, h := do("GET", heatFile, map[string]string{"Range": rng})
		if status != http.StatusRequestedRangeNotSatisfiable || h.Get("Content-Range") != "bytes */256" {
			t.Fatalf("%s: %d %v", rng, status, h)
		}
	}
	// A range, a stale If-Range, or a full GET goes to the stream path,
	// which is unavailable in this host.
	for _, hdr := range []map[string]string{
		{"Range": "bytes=60-70"},
		{"Range": "bytes=0-3", "If-Range": `"rel-heat-1"`},
		{},
	} {
		if status, _, _ := do("GET", heatFile, hdr); status != http.StatusServiceUnavailable {
			t.Fatalf("%v: %d, want stream fallback", hdr, status)
		}
	}
	if status, _, _ := do("PUT", heatFile, nil); status == http.StatusCreated || status == http.StatusOK {
		t.Fatalf("PUT accepted")
	}
}

func TestReadyTreeAbsentWithoutLibrary(t *testing.T) {
	host := frontend.Host{
		Identity:   frontendtest.Identity{ResolveFunc: func(context.Context, string) (*frontend.Viewer, error) { return &frontend.Viewer{ID: 7}, nil }},
		Experience: frontendtest.Experience{}, Sessions: frontendtest.Sessions{},
	}
	inst, err := (Frontend{}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("PROPFIND", "/webdav/ready/", nil)
	req.Header.Set("Depth", "0")
	req.SetBasicAuth("7", "grant")
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unmounted /ready = %d", rec.Code)
	}
	if isReadyPath("/readyish") || !isReadyPath("/ready") || !isReadyPath("/ready/Movies") {
		t.Fatal("isReadyPath")
	}
}

// fakeGrouped adds Ether library membership to fakeReady.
type fakeGrouped struct {
	*fakeReady
	groups []ReadyGroup
	err    error
}

func (f *fakeGrouped) ReadyGroups(context.Context) ([]ReadyGroup, error) { return f.groups, f.err }

func keySet(keys ...frontend.RatingKey) map[frontend.RatingKey]struct{} {
	out := map[frontend.RatingKey]struct{}{}
	for _, k := range keys {
		out[k] = struct{}{}
	}
	return out
}

func boolp(b bool) *bool { return &b }

func TestReadyLibrariesExposedAlongsideBuiltinRoots(t *testing.T) {
	base := newFakeReady()
	base.entries = append(base.entries, ReadyEntry{Key: 303, Item: 303, Title: "Ronin", Year: 1998, ReleaseID: "rel-ronin", Size: 256, CheckedAt: base.entries[0].CheckedAt})
	base.data["rel-ronin"] = base.data["rel-heat"]
	lib := &fakeGrouped{fakeReady: base, groups: []ReadyGroup{
		{ID: 5, Name: "New US-UK-AU Movies", Show: boolp(false), Keys: keySet(101, 999)},
		{ID: 6, Name: "New US-UK-AU TV", Show: boolp(true), Keys: keySet(202)},
		{ID: 7, Name: "Mixed", Keys: keySet(101, 202)},
	}}
	_, do := readyServerWith(t, Frontend{Ready: lib})

	// Built-in roots still list everything.
	_, body, _ := do("PROPFIND", "/webdav/ready/Movies/", map[string]string{"Depth": "1"})
	if strings.Count(body, "<response>") != 3 {
		t.Fatalf("built-in Movies changed: %s", body)
	}
	_, body, _ = do("PROPFIND", "/webdav/ready/", map[string]string{"Depth": "1"})
	for _, want := range []string{"/webdav/ready/Movies/", "/webdav/ready/TV/", "New%20US-UK-AU%20Movies", "New%20US-UK-AU%20TV", "/webdav/ready/Mixed/"} {
		if !strings.Contains(body, want) {
			t.Fatalf("root missing %q: %s", want, body)
		}
	}
	// A movie library lists only its ready members, flat; 999 is not ready
	// and 303 is not a member.
	_, body, _ = do("PROPFIND", "/webdav/ready/New%20US-UK-AU%20Movies/", map[string]string{"Depth": "1"})
	if strings.Count(body, "<response>") != 2 || !strings.Contains(body, "Heat%20%281995%29") || strings.Contains(body, "Ronin") {
		t.Fatalf("movie library: %s", body)
	}
	// A TV library lists show folders directly.
	status, body, _ := do("PROPFIND", "/webdav/ready/New%20US-UK-AU%20TV/Andor/Season%2001/", map[string]string{"Depth": "1"})
	if status != http.StatusMultiStatus || !strings.Contains(body, "Andor - S01E02.mkv") {
		t.Fatalf("tv library %d %s", status, body)
	}
	// A mixed library separates Movies/ and TV/.
	if status, _, _ := do("PROPFIND", "/webdav/ready/Mixed/Movies/Heat%20%281995%29/", map[string]string{"Depth": "0"}); status != http.StatusMultiStatus {
		t.Fatalf("mixed movies = %d", status)
	}
	if status, _, _ := do("PROPFIND", "/webdav/ready/Mixed/TV/Andor/", map[string]string{"Depth": "0"}); status != http.StatusMultiStatus {
		t.Fatalf("mixed tv = %d", status)
	}
	// A pinned library hides entries of the other media type.
	if status, _, _ := do("PROPFIND", "/webdav/ready/New%20US-UK-AU%20Movies/Andor/", map[string]string{"Depth": "0"}); status != http.StatusNotFound {
		t.Fatalf("cross-type leak = %d", status)
	}
}

func TestReadyLibraryFolderIsOwnerOnly(t *testing.T) {
	base := newFakeReady()
	lib := &fakeGrouped{fakeReady: base, groups: []ReadyGroup{{ID: 5, Name: "Films", Show: boolp(false), Keys: keySet(101)}}}
	_, do := readyServerWith(t, Frontend{Ready: lib})
	status, _, h := do("HEAD", "/webdav/ready/Films/Heat%20%281995%29/Heat%20%281995%29.mkv", nil)
	if status != http.StatusOK || h.Get("ETag") != `"rel-heat-256"` || h.Get("Content-Length") != "256" {
		t.Fatalf("library HEAD: %d %v", status, h)
	}
	if status, _, _ := do("PROPFIND", "/webdav/ready/Films/", map[string]string{"Depth": "0", "X-Test-User": "8:viewer"}); status == http.StatusMultiStatus {
		t.Fatalf("viewer listed a library folder: %d", status)
	}
}

func TestReadyLibraryNameSanitisingAndCollisions(t *testing.T) {
	entries := []ReadyEntry{{Key: 1, Item: 1, Title: "Heat", Year: 1995, ReleaseID: "r", Size: 1}}
	keys := keySet(1)
	tree := buildReadyTree(entries,
		ReadyGroup{ID: 9, Name: "movies", Show: boolp(false), Keys: keys},
		ReadyGroup{ID: 3, Name: "TV", Show: boolp(true), Keys: keys},
		ReadyGroup{ID: 4, Name: "../etc/passwd", Keys: keys},
		ReadyGroup{ID: 8, Name: "Kids", Keys: keys},
		ReadyGroup{ID: 2, Name: "kids", Keys: keys},
	)
	var got []string
	for _, c := range tree.children {
		got = append(got, c.name)
		if strings.ContainsAny(c.name, `/\`) || c.name == ".." || c.name == "." {
			t.Fatalf("unsafe folder name %q", c.name)
		}
	}
	want := []string{"kids [2]", "Kids [8]", "Movies", "TV", "etc passwd", "movies [9]", "TV [3]"}
	sort.Strings(want)
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("names = %q, want %q", got, want)
	}
	// Built-in roots keep their full content, not the library's.
	if tree.child("Movies").child("Heat (1995)") == nil {
		t.Fatal("built-in Movies clobbered")
	}
	// Listing order must not change the outcome.
	rev := buildReadyTree(entries,
		ReadyGroup{ID: 2, Name: "kids", Keys: keys},
		ReadyGroup{ID: 8, Name: "Kids", Keys: keys},
	)
	if rev.child("kids [2]") == nil || rev.child("Kids [8]") == nil {
		t.Fatal("collision names depend on listing order")
	}
}

func TestReadyLibraryUnionOfFeedsIsDeduplicated(t *testing.T) {
	// One library fed by two sources: members overlap on key 1.
	entries := []ReadyEntry{
		{Key: 1, Item: 1, Title: "Heat", Year: 1995, ReleaseID: "a", Size: 1},
		{Key: 2, Item: 2, Title: "Ronin", Year: 1998, ReleaseID: "b", Size: 1},
		{Key: 3, Item: 3, Title: "Out", Year: 2000, ReleaseID: "c", Size: 1},
	}
	tree := buildReadyTree(entries, ReadyGroup{ID: 1, Name: "Mixed Feeds", Show: boolp(false), Keys: keySet(1, 1, 2)})
	lib := tree.child("Mixed Feeds")
	if lib == nil || len(lib.children) != 2 || lib.child("Out (2000)") != nil {
		t.Fatalf("union wrong: %+v", lib)
	}
}

func TestReadyGroupErrorsAreNotCached(t *testing.T) {
	lib := &fakeGrouped{fakeReady: newFakeReady(), err: errors.New("boom")}
	_, do := readyServerWith(t, Frontend{Ready: lib})
	if status, _, _ := do("PROPFIND", "/webdav/ready/", map[string]string{"Depth": "1"}); status != http.StatusServiceUnavailable {
		t.Fatalf("group error = %d", status)
	}
}

func TestParseRange(t *testing.T) {
	for _, c := range []struct {
		h        string
		ok       bool
		bad      bool
		start, e int64
	}{
		{"", false, false, 0, 0},
		{"items=0-1", false, false, 0, 0},
		{"bytes=0-1,4-5", false, false, 0, 0},
		{"bytes=5-2", false, false, 0, 0},
		{"bytes=abc", false, false, 0, 0},
		{"bytes=0-0", true, false, 0, 0},
		{"bytes=-500", true, false, 0, 99},
		{"bytes=100-", true, true, 0, 0},
	} {
		r, ok, err := parseRange(c.h, 100)
		if ok != c.ok || (err != nil) != c.bad || (ok && !c.bad && (r.start != c.start || r.end != c.e)) {
			t.Fatalf("%q: %+v %v %v", c.h, r, ok, err)
		}
	}
}

type deviceRecorder struct {
	authenticatedRanges
	mu  sync.Mutex
	ids map[frontend.RatingKey][]string
}

func (f *deviceRecorder) ServeAuthenticated(w http.ResponseWriter, _ *http.Request, _ string, request frontend.PlanRequest) {
	f.mu.Lock()
	f.ids[request.Item] = append(f.ids[request.Item], request.Device.ID)
	f.mu.Unlock()
	w.WriteHeader(http.StatusPartialContent)
	_, _ = w.Write([]byte("x"))
}

func TestReadyStreamScopesDevicePerFile(t *testing.T) {
	ready := newFakeReady()
	ready.entries = append(ready.entries, ReadyEntry{Key: 303, Item: 303, Title: "Ronin", Year: 1998, ReleaseID: "rel-ronin", Size: 256, CheckedAt: ready.entries[0].CheckedAt})
	ready.data["rel-ronin"] = bytes.Repeat([]byte("q"), 256)
	rec := &deviceRecorder{ids: map[frontend.RatingKey][]string{}}
	identity := frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
		if token != "grant" {
			return nil, errors.New("bad grant")
		}
		return &frontend.Viewer{ID: 7, IsOwner: true}, nil
	}}
	host := frontend.Host{
		Identity: identity, Experience: frontendtest.Experience{}, Sessions: frontendtest.Sessions{}, LazyStreams: rec, Capabilities: frontendtest.Capabilities{},
		ClientIP: func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.0.2.1"), true },
	}
	inst, err := (Frontend{Ready: ready}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(inst.Handler())
	defer srv.Close()
	get := func(path, rng string) {
		req, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("7", "grant")
		req.Header.Set("Range", rng)
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		if res.StatusCode != http.StatusPartialContent {
			t.Fatalf("%s %s: %d", path, rng, res.StatusCode)
		}
	}
	const roninFile = "/webdav/ready/Movies/Ronin%20%281998%29/Ronin%20%281998%29.mkv"
	// Mid-file ranges fall outside the probe window and reach the stream path.
	get(heatFile, "bytes=100-149")
	get(heatFile, "bytes=150-199")
	get(roninFile, "bytes=100-149")
	heat, ronin := rec.ids[101], rec.ids[303]
	if len(heat) != 2 || len(ronin) != 1 {
		t.Fatalf("calls heat=%v ronin=%v", heat, ronin)
	}
	if heat[0] != heat[1] {
		t.Fatalf("same file got different devices %q %q", heat[0], heat[1])
	}
	if heat[0] == ronin[0] {
		t.Fatalf("different files share device %q", heat[0])
	}
	if !strings.HasPrefix(heat[0], "webdav-") || !strings.HasPrefix(ronin[0], "webdav-") {
		t.Fatalf("device ids lost connection prefix: %q %q", heat[0], ronin[0])
	}
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestReadyTreeCachedWithinTTL(t *testing.T) {
	ready := newFakeReady()
	clock := &fakeClock{t: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)}
	_, do := readyServerWith(t, Frontend{Ready: ready, ReadyCacheTTL: 15 * time.Second, Now: clock.now})

	for range 3 {
		if code, _, _ := do("PROPFIND", "/webdav/ready/Movies/", map[string]string{"Depth": "1"}); code != http.StatusMultiStatus {
			t.Fatalf("PROPFIND = %d", code)
		}
		if code, _, _ := do(http.MethodHead, heatFile, nil); code != http.StatusOK {
			t.Fatalf("HEAD = %d", code)
		}
		if code, _, _ := do(http.MethodGet, heatFile, map[string]string{"Range": "bytes=0-15"}); code != http.StatusServiceUnavailable {
			t.Fatalf("GET = %d", code)
		}
		clock.advance(4 * time.Second)
	}
	if n := ready.entriesCalls(); n != 1 {
		t.Fatalf("ReadyEntries calls within TTL = %d, want 1", n)
	}

	// After expiry the tree is rebuilt and sees added and removed entries.
	ready.mu.Lock()
	ready.entries = []ReadyEntry{{Key: 303, Item: 303, Title: "Ronin", Year: 1998, ReleaseID: "rel-ronin", Size: 256, CheckedAt: ready.entries[0].CheckedAt}}
	ready.mu.Unlock()
	if _, body, _ := do("PROPFIND", "/webdav/ready/Movies/", map[string]string{"Depth": "1"}); !strings.Contains(body, "Heat") {
		t.Fatal("cached tree should still list Heat before expiry")
	}
	clock.advance(15 * time.Second)
	_, body, _ := do("PROPFIND", "/webdav/ready/Movies/", map[string]string{"Depth": "1"})
	if strings.Contains(body, "Heat") || !strings.Contains(body, "Ronin") {
		t.Fatalf("refreshed tree did not pick up changes: %s", body)
	}
	// Heat was served moments ago, so the grace window still covers it;
	// once the window lapses a removed file is a plain 404.
	clock.advance(readyGraceWindow)
	if code, _, _ := do(http.MethodHead, heatFile, nil); code != http.StatusNotFound {
		t.Fatalf("removed file HEAD = %d", code)
	}
	// The lapsed window also expires the tree, so this HEAD rebuilds it.
	if n := ready.entriesCalls(); n != 3 {
		t.Fatalf("ReadyEntries calls after expiry = %d, want 3", n)
	}
}

// graceServer mounts the /ready tree with a playback recorder, so ranges
// outside the probe window reach the stream path. It returns a helper that
// issues one authenticated request and reports its status.
func graceServer(t *testing.T, ready *fakeReady, clock *fakeClock) (*deviceRecorder, func(method, path, rng string) int) {
	t.Helper()
	rec := &deviceRecorder{ids: map[frontend.RatingKey][]string{}}
	identity := frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
		if token != "grant" {
			return nil, errors.New("bad grant")
		}
		return &frontend.Viewer{ID: 7, IsOwner: true}, nil
	}}
	host := frontend.Host{
		Identity: identity, Experience: frontendtest.Experience{}, Sessions: frontendtest.Sessions{}, LazyStreams: rec, Capabilities: frontendtest.Capabilities{},
		ClientIP: func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.0.2.1"), true },
	}
	inst, err := (Frontend{Ready: ready, Now: clock.now}).Mount(context.Background(), host)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(inst.Handler())
	t.Cleanup(srv.Close)
	return rec, func(method, path, rng string) int {
		req, err := http.NewRequest(method, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("7", "grant")
		if rng != "" {
			req.Header.Set("Range", rng)
		}
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, res.Body)
		_ = res.Body.Close()
		return res.StatusCode
	}
}

func TestReadyGraceKeepsRecentlyServedFileAfterTreeDropsIt(t *testing.T) {
	ready := newFakeReady()
	clock := &fakeClock{t: time.Date(2026, 12, 6, 7, 0, 0, 0, time.UTC)}
	rec, get := graceServer(t, ready, clock)

	if code := get(http.MethodGet, heatFile, "bytes=100-149"); code != http.StatusPartialContent {
		t.Fatalf("first GET = %d", code)
	}
	// The release is decayed mid-play: the library no longer lists Heat and
	// the cached tree expires.
	ready.mu.Lock()
	ready.entries = ready.entries[1:]
	ready.mu.Unlock()
	clock.advance(DefaultReadyCacheTTL)

	if code := get(http.MethodGet, heatFile, "bytes=150-199"); code != http.StatusPartialContent {
		t.Fatalf("range GET after decay = %d, want 206 via grace", code)
	}
	if code := get(http.MethodHead, heatFile, ""); code != http.StatusOK {
		t.Fatalf("HEAD after decay = %d, want 200 via grace", code)
	}
	if got := rec.ids[101]; len(got) != 2 {
		t.Fatalf("grace streams = %q, want two streams of Heat", got)
	}
}

func TestReadyGraceExpiresAfterWindow(t *testing.T) {
	ready := newFakeReady()
	clock := &fakeClock{t: time.Date(2026, 12, 6, 7, 0, 0, 0, time.UTC)}
	rec, get := graceServer(t, ready, clock)

	if code := get(http.MethodGet, heatFile, "bytes=100-149"); code != http.StatusPartialContent {
		t.Fatalf("first GET = %d", code)
	}
	ready.mu.Lock()
	ready.entries = ready.entries[1:]
	ready.mu.Unlock()
	clock.advance(readyGraceWindow)

	if code := get(http.MethodGet, heatFile, "bytes=150-199"); code != http.StatusNotFound {
		t.Fatalf("range GET after window = %d, want 404", code)
	}
	if n := len(rec.ids[101]); n != 1 {
		t.Fatalf("streams after window = %d, want only the first", n)
	}
}

func TestReadyGraceIgnoresFilesNeverServed(t *testing.T) {
	ready := newFakeReady()
	ready.entries = ready.entries[1:] // Heat was never listed for this viewer
	clock := &fakeClock{t: time.Date(2026, 12, 6, 7, 0, 0, 0, time.UTC)}
	rec, get := graceServer(t, ready, clock)

	if code := get(http.MethodGet, heatFile, "bytes=100-149"); code != http.StatusNotFound {
		t.Fatalf("never-served GET = %d, want 404", code)
	}
	if n := len(rec.ids[101]); n != 0 {
		t.Fatalf("never-served file reached the stream path %d times", n)
	}
}

func TestReadyTreeErrorsAreNotCached(t *testing.T) {
	ready := newFakeReady()
	ready.err = errors.New("db locked")
	_, do := readyServerWith(t, Frontend{Ready: ready})
	if code, _, _ := do(http.MethodHead, heatFile, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("failing HEAD = %d", code)
	}
	ready.mu.Lock()
	ready.err = nil
	ready.mu.Unlock()
	if code, _, _ := do(http.MethodHead, heatFile, nil); code != http.StatusOK {
		t.Fatalf("retry HEAD = %d", code)
	}
	if code, _, _ := do(http.MethodHead, heatFile, nil); code != http.StatusOK {
		t.Fatalf("cached HEAD = %d", code)
	}
	if n := ready.entriesCalls(); n != 2 {
		t.Fatalf("ReadyEntries calls = %d, want 2 (one failure, one success)", n)
	}
}

func TestReadyTreeCacheDisabledWithNegativeTTL(t *testing.T) {
	ready := newFakeReady()
	_, do := readyServerWith(t, Frontend{Ready: ready, ReadyCacheTTL: -1})
	for range 3 {
		do(http.MethodHead, heatFile, nil)
	}
	if n := ready.entriesCalls(); n != 3 {
		t.Fatalf("ReadyEntries calls = %d, want 3", n)
	}
}

func TestReadyTreeConcurrentColdRequestsCoalesce(t *testing.T) {
	ready := newFakeReady()
	gate := make(chan struct{})
	ready.gate = gate
	clock := &fakeClock{t: time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)}
	_, do := readyServerWith(t, Frontend{Ready: ready, Now: clock.now})

	run := func() {
		const n = 16
		var wg sync.WaitGroup
		codes := make([]int, n)
		for k := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if k%2 == 0 {
					codes[k], _, _ = do("PROPFIND", "/webdav/ready/", map[string]string{"Depth": "1"})
				} else {
					codes[k], _, _ = do(http.MethodHead, heatFile, nil)
				}
			}()
		}
		// Let the requests pile up behind the in-flight refresh.
		deadline := time.Now().Add(2 * time.Second)
		for ready.entriesCalls() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		close(gate)
		wg.Wait()
		for k, c := range codes {
			if c != http.StatusMultiStatus && c != http.StatusOK {
				t.Fatalf("request %d = %d", k, c)
			}
		}
	}
	run()
	if n := ready.entriesCalls(); n != 1 {
		t.Fatalf("cold cache ReadyEntries calls = %d, want 1", n)
	}
	clock.advance(DefaultReadyCacheTTL)
	gate = make(chan struct{})
	ready.mu.Lock()
	ready.gate = gate
	ready.mu.Unlock()
	run()
	if n := ready.entriesCalls(); n != 2 {
		t.Fatalf("expired cache ReadyEntries calls = %d, want 2", n)
	}
}

func TestReadyContainerExtensionAndSpecials(t *testing.T) {
	entries := []ReadyEntry{
		{Key: 1, Item: 1, Title: "Heat", Year: 1995, ReleaseID: "a", Size: 1, Container: "MP4"},
		{Key: 2, Item: 2, Title: "Ronin", Year: 1998, ReleaseID: "b", Size: 1},
		{Key: 3, Item: 3, Title: "Odd", Year: 2001, ReleaseID: "c", Size: 1, Container: "../x"},
		{Key: 10, Item: 11, Show: true, Title: "Lost", Year: 2004, Season: 0, Episode: 3, ReleaseID: "d", Size: 1, Container: "avi"},
		{Key: 10, Item: 12, Show: true, Title: "Lost", Year: 2004, Season: 1, Episode: 2, ReleaseID: "e", Size: 1},
	}
	tree := buildReadyTree(entries)
	movies := tree.child("Movies")
	if movies.child("Heat (1995)").child("Heat (1995).mp4") == nil {
		t.Fatal("mp4 container not used as extension")
	}
	if movies.child("Ronin (1998)").child("Ronin (1998).mkv") == nil {
		t.Fatal("empty container did not default to mkv")
	}
	if movies.child("Odd (2001)").child("Odd (2001).mkv") == nil {
		t.Fatal("unsafe container not replaced with mkv")
	}
	show := tree.child("TV").child("Lost")
	if show == nil {
		t.Fatalf("show missing: %+v", tree.child("TV").children)
	}
	if show.child("Season 00").child("Lost - S00E03.avi") == nil {
		t.Fatalf("special not under Season 00: %+v", show.children)
	}
	if show.child("Season 01").child("Lost - S01E02.mkv") == nil {
		t.Fatal("regular episode missing")
	}
}

func TestReadyETagAndDeviceIncludeNZBSHA(t *testing.T) {
	base := ReadyEntry{Key: 101, Item: 101, ReleaseID: "rel-heat", Size: 256}
	if got := readyETag(&base); got != `"rel-heat-256"` {
		t.Fatalf("pin ETag = %s", got)
	}
	a, b := base, base
	a.NZBSHA = "ABCDEF0123456789aaaa"
	b.NZBSHA = "ffffef0123456789bbbb"
	if got := readyETag(&a); got != `"rel-heat-abcdef012345-256"` {
		t.Fatalf("sha ETag = %s", got)
	}
	if readyETag(&a) == readyETag(&b) {
		t.Fatal("different NZB blobs share an ETag")
	}
	weird := base
	weird.NZBSHA = "\"sha with\tjunk\""
	if got := readyETag(&weird); got != `"rel-heat-shawithjunk-256"` {
		t.Fatalf("sanitised ETag = %s", got)
	}
	dev := frontend.Device{ID: "webdav-x"}
	if readyDevice(dev, &base).ID == readyDevice(dev, &a).ID {
		t.Fatal("sha did not change the device id")
	}
	if readyDevice(dev, &a).ID == readyDevice(dev, &b).ID {
		t.Fatal("re-bound blob shares a device id")
	}
	if readyDevice(dev, &a).ID != readyDevice(dev, &a).ID {
		t.Fatal("device id not stable")
	}
}

func shaReady() *fakeReady {
	ready := newFakeReady()
	ready.entries[0].NZBSHA = "aaaaaaaaaaaa1111"
	return ready
}

func TestReadyGraceRecallsOldBindingOnUnbindAndContainerChange(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*fakeReady)
	}{
		{"unbind", func(r *fakeReady) { r.entries = r.entries[1:] }},
		{"container", func(r *fakeReady) {
			r.entries[0] = ReadyEntry{Key: 101, Item: 101, Title: "Heat", Year: 1995, ReleaseID: "rel-heat-2", NZBSHA: "bbbbbbbbbbbb", Container: "mp4", Size: 999, CheckedAt: r.entries[0].CheckedAt}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ready := shaReady()
			clock := &fakeClock{t: time.Date(2026, 12, 9, 7, 0, 0, 0, time.UTC)}
			_, do := readyServerWith(t, Frontend{Ready: ready, Now: clock.now})
			code, _, h := do(http.MethodHead, heatFile, nil)
			oldETag := h.Get("ETag")
			if code != http.StatusOK || oldETag != `"rel-heat-aaaaaaaaaaaa-256"` {
				t.Fatalf("first HEAD %d %q", code, oldETag)
			}
			ready.mu.Lock()
			tc.change(ready)
			ready.mu.Unlock()
			clock.advance(DefaultReadyCacheTTL)

			// The old viewer keeps the old binding: same ETag, size and range.
			code, _, h = do(http.MethodHead, heatFile, map[string]string{"Range": "bytes=0-9", "If-Range": oldETag})
			if code != http.StatusPartialContent || h.Get("ETag") != oldETag || h.Get("Content-Range") != "bytes 0-9/256" {
				t.Fatalf("grace HEAD %d %v", code, h)
			}
			clock.advance(readyGraceWindow)
			if code, _, _ := do(http.MethodHead, heatFile, nil); code != http.StatusNotFound {
				t.Fatalf("after window = %d, want 404", code)
			}
		})
	}
}

func TestReadyInPlaceRebindServesNewETag(t *testing.T) {
	for _, tc := range []struct {
		name, release, sha, want string
	}{
		{"release", "rel-heat-2", "aaaaaaaaaaaa1111", `"rel-heat-2-aaaaaaaaaaaa-256"`},
		{"sha", "rel-heat", "cccccccccccc2222", `"rel-heat-cccccccccccc-256"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ready := shaReady()
			clock := &fakeClock{t: time.Date(2026, 12, 9, 7, 0, 0, 0, time.UTC)}
			_, do := readyServerWith(t, Frontend{Ready: ready, Now: clock.now})
			_, _, h := do(http.MethodHead, heatFile, nil)
			oldETag := h.Get("ETag")
			ready.mu.Lock()
			ready.entries[0].ReleaseID, ready.entries[0].NZBSHA = tc.release, tc.sha
			ready.mu.Unlock()
			clock.advance(DefaultReadyCacheTTL)

			code, _, h := do(http.MethodHead, heatFile, nil)
			if code != http.StatusOK || h.Get("ETag") != tc.want || tc.want == oldETag {
				t.Fatalf("new viewer HEAD %d ETag %q (old %q)", code, h.Get("ETag"), oldETag)
			}
			// The old viewer's If-Range no longer matches: a full 200, never
			// a range stitched from two releases.
			code, _, h = do(http.MethodHead, heatFile, map[string]string{"Range": "bytes=100-149", "If-Range": oldETag})
			if code != http.StatusOK || h.Get("Content-Range") != "" || h.Get("Content-Length") != "256" {
				t.Fatalf("stale If-Range %d %v", code, h)
			}
		})
	}
}
