package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

func aiolibManifestJSON(level string) []byte {
	etherBlock := map[string]any{
		"protocol":     1,
		"kind":         "extension",
		"summary":      "Feeds lists into AIO Library",
		"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
		"capabilities": []string{},
	}
	if level != "" {
		etherBlock["permissions"] = map[string]any{"aiolib": level}
	}
	raw, _ := json.Marshal(map[string]any{
		"id": "community.example.aiolibfeed", "version": "1.0.0", "name": "Feed", "ether": etherBlock,
	})
	return raw
}

// fakeAIOLib is an in-memory AIOLibBackend.
type fakeAIOLib struct {
	mu        sync.Mutex
	libs      []AIOLibLibrary
	monitors  map[int64]*AIOLibMonitor
	attached  map[int64]map[int64]bool // collection -> keys
	enqueued  int
	listCalls int
}

func newFakeAIOLib() *fakeAIOLib {
	return &fakeAIOLib{monitors: map[int64]*AIOLibMonitor{}, attached: map[int64]map[int64]bool{}}
}

func (f *fakeAIOLib) ListLibraries(context.Context) ([]AIOLibLibrary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	return slices.Clone(f.libs), nil
}

func (f *fakeAIOLib) EnsureLibrary(_ context.Context, req AIOLibEnsureRequest) (AIOLibEnsureResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range f.libs {
		if (req.LibraryID > 0 && l.ID == req.LibraryID) || (req.LibraryID == 0 && l.MediaType == req.MediaType && strings.EqualFold(l.Name, req.Name)) {
			return AIOLibEnsureResult{LibraryID: l.ID, CollectionID: l.CollectionID, Name: l.Name, MediaType: l.MediaType}, nil
		}
	}
	if req.LibraryID > 0 {
		return AIOLibEnsureResult{}, ErrNotFound
	}
	id := int64(len(f.libs) + 10)
	l := AIOLibLibrary{ID: id, Name: req.Name, MediaType: req.MediaType, CollectionID: id * 100}
	f.libs = append(f.libs, l)
	return AIOLibEnsureResult{LibraryID: l.ID, CollectionID: l.CollectionID, Name: l.Name, MediaType: l.MediaType, Created: true}, nil
}

func (f *fakeAIOLib) ListMonitors(context.Context) ([]AIOLibMonitor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []AIOLibMonitor
	for _, m := range f.monitors {
		out = append(out, *m)
	}
	return out, nil
}

func (f *fakeAIOLib) UpsertMonitor(_ context.Context, req AIOLibMonitorUpsertRequest) (AIOLibMonitorUpsertResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := req.TMDBID
	m, ok := f.monitors[key]
	if !ok {
		m = &AIOLibMonitor{CatalogKey: key, MediaType: req.MediaType, TMDBID: req.TMDBID}
		f.monitors[key] = m
	}
	m.Title = req.Title
	m.Tags, _ = NormalizeAIOLibTags(append(m.Tags, req.Tags...))
	if req.Enqueue == nil || *req.Enqueue {
		f.enqueued++
	}
	return AIOLibMonitorUpsertResult{Monitor: *m, Created: !ok}, nil
}

func installAIOLibPlugin(t *testing.T, env *testEnv, level string, files map[string][]byte) Record {
	t.Helper()
	ctx := context.Background()
	if files == nil {
		files = map[string][]byte{"dist/plugin.js": []byte(`globalThis.handle = function(){ return { status: 200, body: "{}" }; };`)}
	}
	prev, err := env.m.PreviewInstall(ctx, Source{Kind: "studio", Manifest: aiolibManifestJSON(level), Files: files})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := env.m.Install(ctx, prev, InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestAIOLibPermissionManifestSheetAndDiff(t *testing.T) {
	bad, err := ParseManifest(aiolibManifestJSON("admin"))
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "ether.permissions.aiolib") {
		t.Fatalf("expected validation error for permissions.aiolib=admin, got %v", err)
	}
	parse := func(level string) Manifest {
		t.Helper()
		m, err := ParseManifest(aiolibManifestJSON(level))
		if err != nil || m.Validate() != nil {
			t.Fatalf("permissions.aiolib=%q failed: %v %v", level, err, m.Validate())
		}
		return m
	}
	none, read, write := parse(""), parse("read"), parse("write")
	if lines, _, _ := PermissionSheet(none); slices.Contains(lines, AIOLibReadPermissionLine) || slices.Contains(lines, AIOLibWritePermissionLine) {
		t.Fatalf("default aiolib permission must not appear on the sheet: %v", lines)
	}
	if lines, _, _ := PermissionSheet(read); !slices.Contains(lines, AIOLibReadPermissionLine) || slices.Contains(lines, AIOLibWritePermissionLine) {
		t.Fatalf("read sheet = %v", lines)
	}
	if lines, _, _ := PermissionSheet(write); !slices.Contains(lines, AIOLibWritePermissionLine) {
		t.Fatalf("write sheet = %v", lines)
	}
	if d := PermissionDiff(none, read); len(d) != 1 || d[0] != AIOLibReadPermissionLine {
		t.Fatalf("diff none->read = %v", d)
	}
	if d := PermissionDiff(read, write); len(d) != 1 || d[0] != AIOLibWritePermissionLine {
		t.Fatalf("diff read->write = %v", d)
	}
	if d := PermissionDiff(write, read); len(d) != 0 {
		t.Fatalf("diff write->read must not report a new permission: %v", d)
	}
	if d := PermissionDiff(write, write); len(d) != 0 {
		t.Fatalf("diff write->write = %v", d)
	}
}

func TestHostAIOLibPermissionGating(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	fake := newFakeAIOLib()
	env.m.SetAIOLibBackend(fake)

	call := func(h Host, name string) error {
		ah := h.(aiolibHost)
		switch name {
		case "libraries.list":
			_, err := ah.LibrariesList(ctx)
			return err
		case "aiolib.monitors.list":
			_, err := ah.AIOLibMonitorsList(ctx)
			return err
		case "libraries.ensure":
			_, err := ah.LibrariesEnsure(ctx, AIOLibEnsureRequest{Name: "Feed", MediaType: "movie"})
			return err
		default:
			_, err := ah.AIOLibMonitorsUpsert(ctx, AIOLibMonitorUpsertRequest{MediaType: "movie", TMDBID: 603})
			return err
		}
	}
	reads := []string{"libraries.list", "aiolib.monitors.list"}
	writes := []string{"libraries.ensure", "aiolib.monitors.upsert"}

	// An omitted or "none" permission denies everything.
	for _, level := range []string{"", "none"} {
		rec := installAIOLibPlugin(t, env, level, nil)
		h := env.m.HostFor(rec.ID)
		for _, name := range append(slices.Clone(reads), writes...) {
			if err := call(h, name); !errors.Is(err, ErrPermissionDenied) {
				t.Fatalf("level %q %s: got %v, want ErrPermissionDenied", level, name, err)
			}
		}
		_ = env.m.Remove(ctx, rec.ID, false)
	}

	// read lists but cannot write.
	rec := installAIOLibPlugin(t, env, "read", nil)
	h := env.m.HostFor(rec.ID)
	for _, name := range reads {
		if err := call(h, name); err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
	}
	for _, name := range writes {
		if err := call(h, name); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("read %s: got %v, want ErrPermissionDenied", name, err)
		}
	}
	if len(fake.libs) != 0 || len(fake.monitors) != 0 {
		t.Fatalf("a denied write reached the backend: libs=%v monitors=%v", fake.libs, fake.monitors)
	}
	_ = env.m.Remove(ctx, rec.ID, false)

	// write allows all four; a live revoke takes effect on the next call.
	rec = installAIOLibPlugin(t, env, "write", nil)
	h = env.m.HostFor(rec.ID)
	for _, name := range append(slices.Clone(reads), writes...) {
		if err := call(h, name); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	if err := env.m.SetGrants(ctx, rec.ID, Grants{Revoked: []string{"aiolib"}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range append(slices.Clone(reads), writes...) {
		if err := call(h, name); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("revoked %s: got %v, want ErrPermissionDenied", name, err)
		}
	}
	if err := env.m.SetGrants(ctx, rec.ID, Grants{}); err != nil {
		t.Fatal(err)
	}

	// Viewer and client request paths are refused; jobs are allowed.
	ah := h.(aiolibHost)
	for _, path := range []string{"/ether/v1/kinds/recordings/resolve", "/catalog/movie/top.json", "/ether/view/page", "/ether/configure"} {
		if _, err := ah.LibrariesList(withCallPath(ctx, path)); !errors.Is(err, ErrPermissionDenied) {
			t.Fatalf("path %q: got %v, want ErrPermissionDenied", path, err)
		}
	}
	if _, err := ah.LibrariesList(withCallPath(ctx, "/ether/job/sync")); err != nil {
		t.Fatalf("job path: %v", err)
	}

	// No backend wired: unavailable, not a panic.
	env.m.SetAIOLibBackend(nil)
	if _, err := ah.LibrariesList(ctx); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("nil backend: got %v, want ErrUnavailable", err)
	}
}

func TestHostAIOLibValidationAndIdempotency(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	fake := newFakeAIOLib()
	env.m.SetAIOLibBackend(fake)
	rec := installAIOLibPlugin(t, env, "write", nil)
	ah := env.m.HostFor(rec.ID).(aiolibHost)

	badEnsure := []AIOLibEnsureRequest{
		{}, {Name: "Feed"}, {Name: "Feed", MediaType: "music"}, {LibraryID: -1}, {Name: strings.Repeat("x", MaxAIOLibNameLen+1), MediaType: "movie"},
	}
	for _, req := range badEnsure {
		_, err := ah.LibrariesEnsure(ctx, req)
		var f *wasm.Fault
		if !errors.As(err, &f) || f.Code != string(wasm.StatusInvalidInput) {
			t.Fatalf("ensure %+v: got %v, want invalid_input", req, err)
		}
	}
	tooMany := make([]string, MaxAIOLibTags+1)
	for i := range tooMany {
		tooMany[i] = string(rune('a'+i%26)) + string(rune('a'+i/26))
	}
	badUpsert := []AIOLibMonitorUpsertRequest{
		{}, {MediaType: "movie"}, {MediaType: "anime", TMDBID: 1}, {MediaType: "movie", TMDBID: 1, Year: -1},
		{MediaType: "movie", TMDBID: 1, Tags: tooMany},
		{MediaType: "movie", TMDBID: 1, Tags: []string{strings.Repeat("t", MaxAIOLibTagLen+1)}},
	}
	for _, req := range badUpsert {
		_, err := ah.AIOLibMonitorsUpsert(ctx, req)
		var f *wasm.Fault
		if !errors.As(err, &f) || f.Code != string(wasm.StatusInvalidInput) {
			t.Fatalf("upsert %+v: got %v, want invalid_input", req, err)
		}
	}
	if len(fake.libs) != 0 || len(fake.monitors) != 0 {
		t.Fatal("an invalid request reached the backend")
	}

	first, err := ah.LibrariesEnsure(ctx, AIOLibEnsureRequest{Name: " Trending ", MediaType: "Movie"})
	if err != nil || !first.Created || first.Name != "Trending" || first.MediaType != "movie" {
		t.Fatalf("first ensure = %+v, %v", first, err)
	}
	second, err := ah.LibrariesEnsure(ctx, AIOLibEnsureRequest{Name: "trending", MediaType: "movie"})
	if err != nil || second.Created || second.LibraryID != first.LibraryID || second.CollectionID != first.CollectionID {
		t.Fatalf("second ensure = %+v, %v", second, err)
	}
	byID, err := ah.LibrariesEnsure(ctx, AIOLibEnsureRequest{LibraryID: first.LibraryID})
	if err != nil || byID.Created || byID.LibraryID != first.LibraryID {
		t.Fatalf("ensure by id = %+v, %v", byID, err)
	}
	if len(fake.libs) != 1 {
		t.Fatalf("idempotent ensure created %d libraries", len(fake.libs))
	}

	// Tags are normalised and merged, never clobbered; enqueue defaults to true.
	if _, err := ah.AIOLibMonitorsUpsert(ctx, AIOLibMonitorUpsertRequest{MediaType: "movie", TMDBID: 603, Title: "The Matrix", Tags: []string{"Feed-A", "feed-a", " "}}); err != nil {
		t.Fatal(err)
	}
	off := false
	res, err := ah.AIOLibMonitorsUpsert(ctx, AIOLibMonitorUpsertRequest{MediaType: "movie", TMDBID: 603, Tags: []string{"feed-b"}, Enqueue: &off})
	if err != nil || res.Created || !slices.Equal(res.Monitor.Tags, []string{"feed-a", "feed-b"}) {
		t.Fatalf("merged upsert = %+v, %v", res, err)
	}
	if fake.enqueued != 1 {
		t.Fatalf("enqueue count = %d, want 1 (default on, explicit false off)", fake.enqueued)
	}
	mons, err := ah.AIOLibMonitorsList(ctx)
	if err != nil || len(mons) != 1 || mons[0].TMDBID != 603 {
		t.Fatalf("monitors list = %+v, %v", mons, err)
	}
}

func TestHostedWasmAIOLibCalls(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	eng := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = eng.Close() })
	env.m.RegisterRuntime("hosted", HostedRuntimeFactory(eng))
	fake := newFakeAIOLib()
	env.m.SetAIOLibBackend(fake)

	js := `globalThis.handle = function(req) {
  try {
    const lib = ether.libraries.ensure({ name: "Feed", media_type: "movie" });
    const mon = ether.aiolib.monitors.upsert({ media_type: "movie", tmdb_id: 603, title: "The Matrix", tags: ["feed-a"], library_id: lib.library_id });
    const libs = ether.libraries.list();
    const mons = ether.aiolib.monitors.list();
    return { status: 200, body: { lib: lib, created: mon.created, libs: libs.length, mons: mons.length } };
  } catch (err) {
    return { status: 403, body: { code: err.code || "err", message: String(err) } };
  }
};`
	rec := installAIOLibPlugin(t, env, "write", map[string][]byte{"dist/plugin.js": []byte(js)})
	resp, err := env.m.Call(ctx, rec.ID, Request{Method: "POST", Path: "/ether/job/sync"})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Lib     AIOLibEnsureResult `json:"lib"`
		Created bool               `json:"created"`
		Libs    int                `json:"libs"`
		Mons    int                `json:"mons"`
	}
	if err := json.Unmarshal(resp.Body, &got); err != nil || resp.Status != 200 {
		t.Fatalf("status=%d body=%s err=%v", resp.Status, resp.Body, err)
	}
	if !got.Lib.Created || got.Lib.Name != "Feed" || !got.Created || got.Libs != 1 || got.Mons != 1 {
		t.Fatalf("hosted result = %+v", got)
	}

	// The same script under a read-only grant is forbidden inside the sandbox.
	_ = env.m.Remove(ctx, rec.ID, false)
	roRec := installAIOLibPlugin(t, env, "read", map[string][]byte{"dist/plugin.js": []byte(js)})
	resp, err = env.m.Call(ctx, roRec.ID, Request{Method: "POST", Path: "/ether/job/sync"})
	if err != nil {
		t.Fatal(err)
	}
	var eb struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(resp.Body, &eb)
	if resp.Status != 403 || eb.Code != "forbidden" {
		t.Fatalf("read-only ensure: status=%d body=%s, want 403 forbidden", resp.Status, resp.Body)
	}
}
