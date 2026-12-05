package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestPluginAIOLibEnsureMarksOnlyCreatedLibrariesReadOnly(t *testing.T) {
	a := setupTestAppOwner(t)
	ctx := context.Background()
	b := newPluginAIOLib(a)

	// A manual library the owner made before any plugin ran.
	manual := newManualCollectionLibrary(t, a, b, "Manual Picks")

	created, err := b.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{
		Name: "Plugin Picks", MediaType: "movie", PluginID: "feed-library-sync", PluginName: "Feed Library Sync",
	})
	if err != nil || !created.Created {
		t.Fatalf("ensure = %+v, %v", created, err)
	}
	info, managed, err := a.libraries.PluginManaged(ctx, core.LibraryID(created.LibraryID))
	if err != nil || !managed || info.Label() != "Feed Library Sync" || info.PluginID != "feed-library-sync" {
		t.Fatalf("created library managed = %+v %v %v", info, managed, err)
	}

	// Reusing a library, by name or id, never marks it.
	if _, err := b.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{LibraryID: int64(manual.ID), PluginID: "other"}); err != nil {
		t.Fatal(err)
	}
	if _, managed, _ := a.libraries.PluginManaged(ctx, manual.ID); managed {
		t.Fatal("reusing a manual library by id marked it read-only")
	}
	again, err := b.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{Name: "Plugin Picks", MediaType: "movie", PluginID: "other", PluginName: "Other"})
	if err != nil || again.Created || again.LibraryID != created.LibraryID {
		t.Fatalf("re-ensure = %+v, %v", again, err)
	}
	if info, _, _ := a.libraries.PluginManaged(ctx, core.LibraryID(created.LibraryID)); info.PluginID != "feed-library-sync" {
		t.Fatalf("first plugin record was overwritten: %+v", info)
	}
}

func TestLibrariesConsoleRefusesStructuralEditsOnPluginLibrary(t *testing.T) {
	a := setupTestAppOwner(t)
	ctx := context.Background()
	b := newPluginAIOLib(a)
	c := &librariesConsole{app: a}
	h := c.handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	manual := newManualCollectionLibrary(t, a, b, "Manual Picks")
	pl, err := b.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{
		Name: "Plugin Picks", MediaType: "movie", PluginID: "feed-library-sync", PluginName: "Feed Library Sync",
	})
	if err != nil {
		t.Fatal(err)
	}
	id := "/" + itoa64(pl.LibraryID)

	// The listing exposes readOnly and managedBy.
	w := call("POST", "/list", "")
	if w.Code != http.StatusOK {
		t.Fatalf("list %d %s", w.Code, w.Body)
	}
	var list struct {
		Libraries []libraryDTO `json:"libraries"`
	}
	raw := w.Body.Bytes()
	if err := json.Unmarshal(raw, &list); err != nil || len(list.Libraries) == 0 {
		var flat []libraryDTO
		if err2 := json.Unmarshal(raw, &flat); err2 != nil {
			t.Fatalf("decode list: %v / %v: %s", err, err2, w.Body)
		}
		list.Libraries = flat
	}
	var sawPlugin, sawManual bool
	for _, l := range list.Libraries {
		switch int64(l.ID) {
		case pl.LibraryID:
			sawPlugin = true
			if !l.ReadOnly || l.ManagedBy != "Feed Library Sync" {
				t.Fatalf("plugin library dto: readOnly=%v managedBy=%q", l.ReadOnly, l.ManagedBy)
			}
		case int64(manual.ID):
			sawManual = true
			if l.ReadOnly || l.ManagedBy != "" {
				t.Fatalf("manual library dto marked read-only: %+v", l)
			}
		}
	}
	if !sawPlugin || !sawManual {
		t.Fatalf("list missing libraries (plugin=%v manual=%v)", sawPlugin, sawManual)
	}

	// Structural edits and delete are refused with a clear message.
	for _, body := range []string{
		`{"name":"Renamed"}`,
		`{"rules":[],"visibilityDefault":"show"}`,
		`{"sources":["tmdb"]}`,
		`{"collectionId":1}`,
	} {
		w := call("PATCH", id, body)
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "managed by a plugin and is read-only") {
			t.Fatalf("PATCH %s = %d %s, want 403", body, w.Code, w.Body)
		}
	}
	if w := call("DELETE", id, ""); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "read-only") {
		t.Fatalf("DELETE = %d %s, want 403", w.Code, w.Body)
	}
	got, err := a.libraries.Get(ctx, core.LibraryID(pl.LibraryID))
	if err != nil || got.Name != "Plugin Picks" {
		t.Fatalf("library changed despite refusal: %+v %v", got, err)
	}

	// Ordering and browsing still work.
	if w := call("PATCH", id, `{"sort":7}`); w.Code != http.StatusOK {
		t.Fatalf("sort PATCH = %d %s", w.Code, w.Body)
	}
	if w := call("POST", id, ""); w.Code != http.StatusOK {
		t.Fatalf("get = %d %s", w.Code, w.Body)
	}

	// A manual library is still renamable and deletable.
	mid := "/" + itoa64(int64(manual.ID))
	if w := call("PATCH", mid, `{"name":"Manual Renamed"}`); w.Code != http.StatusOK {
		t.Fatalf("manual rename = %d %s", w.Code, w.Body)
	}
	if w := call("DELETE", mid, ""); w.Code != http.StatusNoContent {
		t.Fatalf("manual delete = %d %s", w.Code, w.Body)
	}
}

func TestPluginAIOLibUpsertStillFillsReadOnlyLibrary(t *testing.T) {
	a := setupTestAppOwner(t)
	ctx := context.Background()
	b := newPluginAIOLib(a)
	lib, err := b.EnsureLibrary(ctx, plugins.AIOLibEnsureRequest{Name: "Plugin Picks", MediaType: "movie", PluginID: "p", PluginName: "P"})
	if err != nil {
		t.Fatal(err)
	}
	if _, managed, _ := a.libraries.PluginManaged(ctx, core.LibraryID(lib.LibraryID)); !managed {
		t.Fatal("library not read-only")
	}
	off := false
	res, err := b.UpsertMonitor(ctx, plugins.AIOLibMonitorUpsertRequest{
		MediaType: "movie", TMDBID: 603, Title: "The Matrix", LibraryID: lib.LibraryID, Enqueue: &off,
	})
	if err != nil || !res.Attached {
		t.Fatalf("upsert into read-only library = %+v, %v", res, err)
	}
	want := []int64{int64(core.MovieKey(603))}
	if got := collectionMemberKeys(t, a, lib.CollectionID); !slices.Equal(got, want) {
		t.Fatalf("members = %v, want %v", got, want)
	}
}

func itoa64(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// newManualCollectionLibrary makes a collection-backed library the way an
// owner would, outside libraries.ensure.
func newManualCollectionLibrary(t *testing.T, a *App, b *pluginAIOLib, name string) core.Library {
	t.Helper()
	ctx := context.Background()
	owner, err := a.users.Owner(ctx)
	if err != nil || owner == nil {
		t.Fatal("no owner", err)
	}
	collID, err := b.importCollection(ctx, 0, owner.ID, name, nil)
	if err != nil {
		t.Fatal(err)
	}
	lib, err := a.libraries.CreateCollection(ctx, name, collID, core.TypeMovie, arrLibraryPresentations(core.TypeMovie))
	if err != nil {
		t.Fatal(err)
	}
	return lib
}
