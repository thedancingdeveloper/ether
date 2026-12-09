package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/webdav"
)

// fakeVault is a scripted nzbvault ready endpoint.
type fakeVault struct {
	mu       sync.Mutex
	items    []readyBinding
	seq      int64
	changes  []readyChange
	gone     bool
	down     bool
	etag     string
	fullHits int
	notMod   int
	delta    int
	auth     string
}

func (f *fakeVault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = r.Header.Get("Authorization")
	if f.down {
		http.Error(w, "down", http.StatusInternalServerError)
		return
	}
	w.Header().Set("X-Ready-Seq", strconv.FormatInt(f.seq, 10))
	switch r.URL.Path {
	case "/api/v1/ready":
		f.fullHits++
		if r.URL.Query().Get("limit") != "2000" {
			http.Error(w, "limit", http.StatusBadRequest)
			return
		}
		if f.etag != "" && r.Header.Get("If-None-Match") == f.etag {
			f.notMod++
			w.WriteHeader(http.StatusNotModified)
			return
		}
		// Two pages: the first item alone, then the rest.
		cursor := r.URL.Query().Get("cursor")
		var page readyPage
		if cursor == "" && len(f.items) > 1 {
			page = readyPage{Items: f.items[:1], NextCursor: f.items[0].Slot}
		} else if cursor == "" {
			page = readyPage{Items: f.items}
		} else {
			page = readyPage{Items: f.items[1:]}
		}
		if f.etag != "" {
			w.Header().Set("ETag", f.etag)
		}
		_ = json.NewEncoder(w).Encode(page)
	case "/api/v1/ready/changes":
		f.delta++
		if f.gone {
			w.WriteHeader(http.StatusGone)
			return
		}
		since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
		var out []readyChange
		for _, c := range f.changes {
			if c.Seq > since {
				out = append(out, c)
			}
		}
		_ = json.NewEncoder(w).Encode(readyChangesPage{Changes: out, Seq: f.seq})
	default:
		http.NotFound(w, r)
	}
}

func movieBinding(tmdb int64, rel string, size int64) readyBinding {
	return readyBinding{Slot: "movie:tmdb:" + strconv.FormatInt(tmdb, 10), Type: "movie", TMDBID: tmdb, ReleaseID: rel, NZBSHA: "sha-" + rel, Container: "mkv", Size: size, SlotSince: 1765280000, BindingRev: 1}
}

func localTitles(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
	out := map[core.RatingKey]core.Title{}
	for _, k := range keys {
		switch k {
		case core.MovieKey(603):
			out[k] = core.Title{Key: k, Type: core.TypeMovie, Title: "The Matrix", Year: 1999}
		case core.MovieKey(604):
			out[k] = core.Title{Key: k, Type: core.TypeMovie, Title: "The Matrix Reloaded", Year: 2003}
		case core.MovieKey(605):
			out[k] = core.Title{Key: k, Type: core.TypeMovie, Title: "Revolutions", Year: 2003}
		case core.EpisodeKey(4607, 0, 3):
			out[k] = core.Title{Key: k, Type: core.TypeEpisode, ShowKey: core.ShowKey(4607), ShowTitle: "Lost", ShowYear: 2004, Season: 0, Episode: 3}
		}
	}
	return out, nil
}

func newTestVault(t *testing.T, url, dir string, rt http.RoundTripper) *nzbvaultReady {
	t.Helper()
	n := newNzbvaultReady(readySourceConfig{Source: readySourceNzbvault, URL: url, Token: "tok-secret"}, dir, rt, quietLog())
	n.Titles = localTitles
	return n
}

func entryReleases(t *testing.T, lib webdav.ReadyLibrary) map[core.RatingKey]webdav.ReadyEntry {
	t.Helper()
	es, err := lib.ReadyEntries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out := map[core.RatingKey]webdav.ReadyEntry{}
	for _, e := range es {
		out[e.Item] = e
	}
	return out
}

type failingTransport struct{ calls atomic.Int64 }

func (f *failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls.Add(1)
	return nil, errors.New("outbound call during listing")
}

func TestReadyMirrorListingMakesNoOutboundCalls(t *testing.T) {
	dir := t.TempDir()
	snap := readyMirrorFileJSON{Seq: 7, Bindings: []readyBinding{movieBinding(603, "r1", 100), movieBinding(999, "r9", 50)}}
	b, _ := json.Marshal(snap)
	if err := os.WriteFile(filepath.Join(dir, readyMirrorFile), b, 0o600); err != nil {
		t.Fatal(err)
	}
	rt := &failingTransport{}
	n := newTestVault(t, "http://nzbvault.invalid", dir, rt)
	got := entryReleases(t, n)
	if len(got) != 1 || got[core.MovieKey(603)].ReleaseID != "r1" || got[core.MovieKey(603)].NZBSHA != "sha-r1" {
		t.Fatalf("entries = %+v", got)
	}
	if n.Unmapped() != 1 {
		t.Fatalf("unmapped = %d, want 1 (title not cached)", n.Unmapped())
	}
	if _, err := n.ReadyGroups(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rt.calls.Load() != 0 {
		t.Fatalf("listing made %d outbound calls", rt.calls.Load())
	}
}

func TestReadyMirrorFullSyncNotModifiedDeltaAndGone(t *testing.T) {
	fv := &fakeVault{items: []readyBinding{movieBinding(603, "r1", 100), movieBinding(604, "r2", 200)}, seq: 10, etag: `"p1"`}
	srv := httptest.NewServer(fv)
	defer srv.Close()
	dir := t.TempDir()
	n := newTestVault(t, srv.URL, dir, nil)
	ctx := context.Background()

	if err := n.Sync(ctx, false); err != nil { // no seq yet: falls back to full
		t.Fatal(err)
	}
	if got := entryReleases(t, n); len(got) != 2 || n.state.Load().seq != 10 {
		t.Fatalf("after full: %+v seq=%d", got, n.state.Load().seq)
	}
	if fv.auth != "Bearer tok-secret" {
		t.Fatalf("auth header = %q", fv.auth)
	}

	// Unchanged pages answer 304 and keep the cached page items.
	if err := n.Sync(ctx, true); err != nil {
		t.Fatal(err)
	}
	if fv.notMod == 0 {
		t.Fatal("full resync did not send If-None-Match")
	}
	if got := entryReleases(t, n); len(got) != 2 {
		t.Fatalf("304 lost entries: %+v", got)
	}

	// Delta: re-bind 603, unbind 604, bind 605.
	rebound := movieBinding(603, "r1b", 150)
	rebound.Container = "mp4"
	added := movieBinding(605, "r3", 300)
	fv.mu.Lock()
	fv.seq = 13
	fv.changes = []readyChange{
		{Seq: 11, Action: "bind", Slot: rebound.Slot, Binding: &rebound, Reason: "unavailable"},
		{Seq: 12, Action: "unbind", Slot: "movie:tmdb:604", Reason: "deleted"},
		{Seq: 13, Action: "bind", Slot: added.Slot, Binding: &added, Reason: "verdict"},
	}
	fv.mu.Unlock()
	if err := n.Sync(ctx, false); err != nil {
		t.Fatal(err)
	}
	got := entryReleases(t, n)
	if len(got) != 2 || got[core.MovieKey(603)].ReleaseID != "r1b" || got[core.MovieKey(603)].Container != "mp4" || got[core.MovieKey(605)].Size != 300 {
		t.Fatalf("after delta: %+v", got)
	}
	if _, ok := got[core.MovieKey(604)]; ok {
		t.Fatal("unbound slot still listed")
	}
	if n.state.Load().seq != 13 {
		t.Fatalf("seq = %d, want 13", n.state.Load().seq)
	}
	if b, ok := n.LookupByKey(core.MovieKey(605)); !ok || b.ReleaseID != "r3" {
		t.Fatalf("LookupByKey = %+v %v", b, ok)
	}

	// 410 Gone falls back to a full resync, which restores nzbvault's view.
	fv.mu.Lock()
	fv.gone = true
	fv.etag = `"p2"`
	fv.items = []readyBinding{movieBinding(604, "r2", 200)}
	fv.seq = 40
	fullBefore := fv.fullHits
	fv.mu.Unlock()
	if err := n.Sync(ctx, false); err != nil {
		t.Fatal(err)
	}
	if fv.fullHits == fullBefore {
		t.Fatal("410 did not trigger a full resync")
	}
	got = entryReleases(t, n)
	if len(got) != 1 || got[core.MovieKey(604)].ReleaseID != "r2" || n.state.Load().seq != 40 {
		t.Fatalf("after 410 resync: %+v seq=%d", got, n.state.Load().seq)
	}
}

func TestReadyMirrorSurvivesOutageAndRestart(t *testing.T) {
	fv := &fakeVault{items: []readyBinding{movieBinding(603, "r1", 100)}, seq: 5}
	srv := httptest.NewServer(fv)
	dir := t.TempDir()
	n := newTestVault(t, srv.URL, dir, nil)
	ctx := context.Background()
	if err := n.Sync(ctx, true); err != nil {
		t.Fatal(err)
	}
	fv.mu.Lock()
	fv.down = true
	fv.mu.Unlock()
	if err := n.Sync(ctx, false); err == nil {
		t.Fatal("delta against a 500 reported success")
	}
	if err := n.Sync(ctx, true); err == nil {
		t.Fatal("full sync against a 500 reported success")
	}
	if got := entryReleases(t, n); len(got) != 1 {
		t.Fatalf("outage cleared the mirror: %+v", got)
	}
	srv.Close() // unreachable
	if err := n.Sync(ctx, true); err == nil {
		t.Fatal("sync against an unreachable host reported success")
	}
	if got := entryReleases(t, n); len(got) != 1 {
		t.Fatalf("unreachable host cleared the mirror: %+v", got)
	}

	// Restart: a fresh mirror lists from the persisted snapshot at once.
	restarted := newTestVault(t, "http://nzbvault.invalid", dir, &failingTransport{})
	got := entryReleases(t, restarted)
	if len(got) != 1 || got[core.MovieKey(603)].ReleaseID != "r1" || restarted.state.Load().seq != 5 {
		t.Fatalf("restart lost the mirror: %+v seq=%d", got, restarted.state.Load().seq)
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, readyMirrorFile+".tmp-*")); len(matches) != 0 {
		t.Fatalf("temp files left behind: %v", matches)
	}
}

func TestReadyMirrorEvict(t *testing.T) {
	dir := t.TempDir()
	n := newTestVault(t, "http://nzbvault.invalid", dir, &failingTransport{})
	n.state.Store(newReadyMirrorState(3, map[string]readyBinding{
		"movie:tmdb:603": movieBinding(603, "r1", 100),
		"movie:tmdb:604": movieBinding(604, "r2", 200),
	}))
	if got := n.Evict("r1", "other-sha"); got != 0 {
		t.Fatalf("evicted on sha mismatch: %d", got)
	}
	if got := n.Evict("r1", "sha-r1"); got != 1 {
		t.Fatalf("evicted %d, want 1", got)
	}
	if _, ok := n.LookupByKey(core.MovieKey(603)); ok {
		t.Fatal("evicted binding still found")
	}
	restarted := newTestVault(t, "http://nzbvault.invalid", dir, &failingTransport{})
	if _, ok := restarted.Lookup("movie:tmdb:603"); ok {
		t.Fatal("eviction not persisted")
	}
}

func TestReadyCompositePinOverridesNzbvault(t *testing.T) {
	n := newTestVault(t, "http://nzbvault.invalid", t.TempDir(), &failingTransport{})
	n.state.Store(newReadyMirrorState(3, map[string]readyBinding{
		"movie:tmdb:603": movieBinding(603, "vault-603", 100),
		"movie:tmdb:604": movieBinding(604, "vault-604", 200),
	}))
	pins := webdav.PinnedReady{
		Pins: func() []webdav.ReadyPin {
			return []webdav.ReadyPin{{Item: core.MovieKey(603), ReleaseID: "pin-603", Size: 999, CheckedAt: time.Unix(1, 0)}}
		},
		Titles: localTitles,
	}
	got := entryReleases(t, compositeReady{vault: n, pins: pins})
	if len(got) != 2 || got[core.MovieKey(603)].ReleaseID != "pin-603" || got[core.MovieKey(603)].Size != 999 || got[core.MovieKey(604)].ReleaseID != "vault-604" {
		t.Fatalf("composite = %+v", got)
	}
}

func TestReadyMirrorSpecialsAndContainer(t *testing.T) {
	n := newTestVault(t, "http://nzbvault.invalid", t.TempDir(), &failingTransport{})
	special := readyBinding{Slot: "tv:tvdb:73739:s00e03", Type: "tv", TMDBID: 4607, TVDBID: 73739, Season: 0, Episode: 3, ReleaseID: "rs", Container: "mp4", Size: 10}
	n.state.Store(newReadyMirrorState(1, map[string]readyBinding{special.Slot: special}))
	got := entryReleases(t, n)
	e, ok := got[core.EpisodeKey(4607, 0, 3)]
	if !ok || !e.Show || e.Season != 0 || e.Episode != 3 || e.Title != "Lost" || e.Container != "mp4" {
		t.Fatalf("special = %+v", got)
	}
}

func TestReadySourceFromEnv(t *testing.T) {
	t.Setenv("ETHER_READY_SOURCE", "")
	t.Setenv("ETHER_NZBVAULT_URL", "")
	t.Setenv("ETHER_NZBVAULT_READY_TOKEN", "")
	if c, err := readySourceFromEnv(); err != nil || c.Source != readySourcePins {
		t.Fatalf("default = %+v %v", c, err)
	}
	t.Setenv("ETHER_READY_SOURCE", "both")
	if _, err := readySourceFromEnv(); err == nil {
		t.Fatal("both without URL accepted")
	}
	tok := filepath.Join(t.TempDir(), "tok")
	if err := os.WriteFile(tok, []byte("file-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ETHER_NZBVAULT_URL", "http://nzbvault:8080/")
	t.Setenv("ETHER_NZBVAULT_READY_TOKEN_FILE", tok)
	c, err := readySourceFromEnv()
	if err != nil || c.Token != "file-token" || c.URL != "http://nzbvault:8080" {
		t.Fatalf("file token config = %+v %v", c.URL, err)
	}
	t.Setenv("ETHER_READY_SOURCE", "bogus")
	if _, err := readySourceFromEnv(); err == nil {
		t.Fatal("bogus source accepted")
	}
}
