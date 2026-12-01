package adapters_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/resolver"
)

const seasonShowIMDB = "tt0903747"

// seasonSource is a fake source plugin: it answers a season lookup (the
// season hint without an episode hint) with every release of season 1, and
// an episode lookup with that episode's releases.
type seasonSource struct {
	mu    sync.Mutex
	calls []string // path?season=&episode=
	group string   // release group, so two sources' names differ
	// failErr, when set, is the season lookup's answer.
	failErr error
	// extra streams are added to the season answer.
	extra []map[string]any
	// entered, when set, hears each season lookup; release, when set,
	// holds it open until closed.
	entered chan string
	release chan struct{}
}

func lazyStream(id, name string) map[string]any {
	return map[string]any{"name": "Fixture", "ether": map[string]any{"id": id, "releaseName": name, "size": int64(2_000_000_000), "lazy": true}}
}

func nzbStream(name string) map[string]any {
	return map[string]any{"name": "Fixture", "title": name + "\n💾 9 GB", "nzbUrl": "https://nzb.example/" + name + ".nzb"}
}

func (f *seasonSource) handle(_ context.Context, req plugins.Request) (plugins.Response, error) {
	season, episode := req.Query["season"], req.Query["episode"]
	f.mu.Lock()
	f.calls = append(f.calls, req.Path+"?season="+season+"&episode="+episode)
	entered, release := f.entered, f.release
	f.mu.Unlock()
	if !strings.HasPrefix(req.Path, "/stream/series/") {
		return plugins.Response{Status: 404}, nil
	}
	g := f.group
	var streams []map[string]any
	switch {
	case episode == "" && season == "1":
		if entered != nil {
			entered <- req.Path
		}
		if release != nil {
			<-release
		}
		if f.failErr != nil {
			return plugins.Response{}, f.failErr
		}
		streams = []map[string]any{
			lazyStream(g+"s1e1", "Boundary.Bay.S01E01.1080p.WEB-DL.DDP5.1.H.264-"+g),
			lazyStream(g+"s1e2e3", "Boundary.Bay.S01E02-E03.1080p.WEB-DL.DDP5.1.H.264-"+g),
			lazyStream(g+"s2e1", "Boundary.Bay.S02E01.1080p.WEB-DL.DDP5.1.H.264-"+g),
			lazyStream(g+"other", "Harbour.Lights.S01E01.1080p.WEB-DL.DDP5.1.H.264-"+g),
			nzbStream("Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-" + g),
			nzbStream("Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-" + g),
		}
		streams = append(streams, f.extra...)
	case episode != "":
		streams = []map[string]any{lazyStream(g+"ep"+episode, "Boundary.Bay.S01E0"+episode+".720p.WEB-DL.DDP5.1.H.264-"+g)}
		if episode == "2" {
			streams = append(streams, nzbStream("Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-"+g))
		}
	}
	body, _ := json.Marshal(map[string]any{"streams": streams})
	return plugins.Response{Status: 200, Body: body}, nil
}

func (f *seasonSource) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (e *streamTestEnv) installSeasonSource(id, name string, season bool, fake *seasonSource) plugins.Record {
	return e.installSeasonSourceWith(id, name, season, "", fake)
}

func (e *streamTestEnv) installSeasonSourceWith(id, name string, season bool, folders string, fake *seasonSource) plugins.Record {
	e.t.Helper()
	e.mu.Lock()
	e.rts[id] = &fakePluginRuntime{handler: fake.handle}
	e.mu.Unlock()
	src := map[string]any{"class": "indexer"}
	perms := map[string]any{}
	if folders != "" {
		perms["folders"] = folders
	}
	if season {
		src["season"] = true
	}
	raw, err := json.Marshal(map[string]any{
		"id": id, "version": "1.0.0", "name": name,
		"ether": map[string]any{
			"protocol": 1, "kind": "source", "summary": "Provides streams for titles",
			"capabilities": []string{"stream_source"},
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"permissions":  perms,
			"contributes":  map[string]any{"source": src},
		},
	})
	if err != nil {
		e.t.Fatal(err)
	}
	prev, err := e.mgr.PreviewInstall(context.Background(), plugins.Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// plugin")}})
	if err != nil {
		e.t.Fatal(err)
	}
	rec, err := e.mgr.Install(context.Background(), prev, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		e.t.Fatal(err)
	}
	return rec
}

func seasonEpisodes() (*core.Title, []core.Title) {
	show := core.ShowKey(1396)
	season := &core.Title{Key: core.SeasonKey(1396, 1), Type: core.TypeSeason, ShowKey: show, ShowTitle: "Boundary Bay", Title: "Season 1", Season: 1}
	var eps []core.Title
	for n := 1; n <= 3; n++ {
		eps = append(eps, core.Title{
			Key: core.EpisodeKey(1396, 1, n), Type: core.TypeEpisode, Title: "Episode", Season: 1, Episode: n,
			ShowKey: show, ShowTitle: "Boundary Bay", ShowYear: 2020, ShowIDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396},
			Released: time.Date(2020, 3, n, 0, 0, 0, 0, time.UTC), Runtime: 48 * time.Minute,
		})
	}
	return season, eps
}

func releaseNames(rels []core.Release) []string {
	var names []string
	for _, r := range rels {
		names = append(names, r.Name)
	}
	slices.Sort(names)
	return names
}

// rowNames lists each episode row's accepted release names, by episode.
func rowNames(out *resolver.ConsoleSeasonSearch) map[int][]string {
	rows := map[int][]string{}
	for _, ep := range out.Episodes {
		for _, cr := range ep.Releases {
			if !cr.Rejected {
				rows[ep.Episode] = append(rows[ep.Episode], cr.Release.Name)
			}
		}
		slices.Sort(rows[ep.Episode])
	}
	return rows
}

func TestSeasonSourceAnswersTheDrawerOnce(t *testing.T) {
	env := newStreamTestEnv(t)
	ctx := t.Context()
	flagged := &seasonSource{group: "SEA"}
	plain := &seasonSource{group: "EPI"}
	env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	env.installSeasonSource("community.example.episodes", "Episode Source", false, plain)

	observed := map[int][]string{}
	env.mu.Lock()
	env.observe = func(ep *core.Title, rs []core.Release) {
		observed[ep.Episode] = releaseNames(rs)
	}
	env.mu.Unlock()
	season, eps := seasonEpisodes()
	out, err := env.res.SeasonReleases(ctx, season, eps, resolver.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	env.mu.Lock()
	env.observe = nil
	env.mu.Unlock()

	// The flagged source is asked once, for the season: no episode calls,
	// and the pack lookup shares that one call.
	if got := flagged.asked(); len(got) != 1 || got[0] != "/stream/series/"+seasonShowIMDB+":1:1.json?season=1&episode=" {
		t.Fatalf("season source calls = %v, want one season lookup", got)
	}
	// A source without the flag is asked per episode, plus the pack lookup.
	plainCalls := plain.asked()
	slices.Sort(plainCalls)
	wantPlain := []string{
		"/stream/series/" + seasonShowIMDB + ":1:1.json?season=1&episode=",
		"/stream/series/" + seasonShowIMDB + ":1:1.json?season=1&episode=1",
		"/stream/series/" + seasonShowIMDB + ":1:2.json?season=1&episode=2",
		"/stream/series/" + seasonShowIMDB + ":1:3.json?season=1&episode=3",
	}
	if !slices.Equal(plainCalls, wantPlain) {
		t.Fatalf("episode source calls = %v, want %v", plainCalls, wantPlain)
	}

	// Each episode release from the season answer lands on the episodes its
	// name names: the range on E02 and E03, nothing from season 2 or from
	// another show.
	rows := rowNames(out)
	packs := []string{"Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-EPI", "Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-SEA"}
	want := map[int][]string{
		1: append(slices.Clone(packs), "Boundary.Bay.S01E01.1080p.WEB-DL.DDP5.1.H.264-SEA", "Boundary.Bay.S01E01.720p.WEB-DL.DDP5.1.H.264-EPI"),
		2: append(slices.Clone(packs), "Boundary.Bay.S01E02-E03.1080p.WEB-DL.DDP5.1.H.264-SEA", "Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-EPI", "Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-SEA", "Boundary.Bay.S01E02.720p.WEB-DL.DDP5.1.H.264-EPI"),
		3: append(slices.Clone(packs), "Boundary.Bay.S01E02-E03.1080p.WEB-DL.DDP5.1.H.264-SEA", "Boundary.Bay.S01E03.720p.WEB-DL.DDP5.1.H.264-EPI"),
	}
	for n, names := range want {
		slices.Sort(names)
		if !slices.Equal(rows[n], names) {
			t.Fatalf("E%02d releases = %q, want %q", n, rows[n], names)
		}
	}
	// What the drawer records for Play holds no release placed from the
	// season answer; packs and the other source's episode releases stay.
	for n := 1; n <= 3; n++ {
		var want []string
		for _, name := range rows[n] {
			if !strings.HasSuffix(name, "-SEA") || strings.Contains(name, ".S01.") {
				want = append(want, name)
			}
		}
		if got := observed[n]; !slices.Equal(got, want) {
			t.Fatalf("E%02d recorded %q, want %q", n, got, want)
		}
	}
	// Both sources' packs are found and cover every episode.
	if len(out.Packs) != 2 {
		t.Fatalf("packs = %+v, want one per source", out.Packs)
	}
	for _, p := range out.Packs {
		if len(p.EpisodeReleases) != 3 {
			t.Fatalf("pack %s covers %v, want all three episodes", p.Name, p.EpisodeReleases)
		}
	}

	// Outside the drawer the season answer is not reused: a search for one
	// episode asks the flagged source for that episode only.
	ep2 := eps[1]
	one, err := env.res.SearchReleases(ctx, &ep2, resolver.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := flagged.asked(); len(got) != 2 || got[1] != "/stream/series/"+seasonShowIMDB+":1:2.json?season=1&episode=2" {
		t.Fatalf("season source calls after an episode search = %v", got)
	}
	// The same release gets the same id from the season answer as from the
	// episode's own lookup, so a pin made in the drawer is what Play finds.
	const uhd = "Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-SEA"
	ids := map[string]string{}
	for _, cr := range out.Episodes[1].Releases {
		ids["drawer"+cr.Release.Name] = cr.Release.ID
	}
	for _, cr := range one.Releases {
		ids["episode"+cr.Release.Name] = cr.Release.ID
	}
	if ids["drawer"+uhd] == "" || ids["drawer"+uhd] != ids["episode"+uhd] {
		t.Fatalf("release ids differ: drawer %q, episode lookup %q", ids["drawer"+uhd], ids["episode"+uhd])
	}

	// A second drawer open makes one season call again, not one per episode.
	if _, err := env.res.SeasonReleases(ctx, season, eps, resolver.SearchOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := flagged.asked(); len(got) != 3 || got[2] != "/stream/series/"+seasonShowIMDB+":1:1.json?season=1&episode=" {
		t.Fatalf("season source calls after a second open = %v", got)
	}
}

// A Play for an episode the drawer is filling makes its own episode lookup
// and never waits for the drawer's season call. The fake runtime has no
// hosted instance pool: a hosted plugin limited to one instance still
// serves the two calls one at a time.
func TestSeasonSourcePlayDoesNotWaitForTheSeasonLookup(t *testing.T) {
	env := newStreamTestEnv(t)
	ctx := t.Context()
	flagged := &seasonSource{group: "SEA", entered: make(chan string, 1), release: make(chan struct{})}
	env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	req := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1, Episode: 2}

	var once sync.Once
	letGo := func() { once.Do(func() { close(flagged.release) }) }
	t.Cleanup(letGo)
	drawerDone := make(chan []core.Release, 1)
	go func() {
		rels, _ := env.debIdx.Search(core.WithSeasonLookup(ctx), req)
		drawerDone <- rels
	}()
	select {
	case <-flagged.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the drawer's season lookup never reached the plugin")
	}

	playCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rels, err := env.debIdx.Search(playCtx, req)
	if err != nil {
		t.Fatalf("play search waited for the season lookup: %v", err)
	}
	if got := releaseNames(rels); !slices.Equal(got, []string{"Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-SEA", "Boundary.Bay.S01E02.720p.WEB-DL.DDP5.1.H.264-SEA"}) {
		t.Fatalf("play releases = %q, want the episode lookup's answer", got)
	}
	letGo()
	if got := releaseNames(<-drawerDone); !slices.Equal(got, []string{"Boundary.Bay.S01E02-E03.1080p.WEB-DL.DDP5.1.H.264-SEA", "Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-SEA"}) {
		t.Fatalf("drawer releases = %q, want the season answer's E02 releases", got)
	}
	if got := flagged.asked(); len(got) != 2 || got[1] != "/stream/series/"+seasonShowIMDB+":1:2.json?season=1&episode=2" {
		t.Fatalf("calls = %v, want the season lookup then Play's episode lookup", got)
	}
}

// A failed or timed-out season lookup is one call, charged and counted as
// a failure once, and fails that source's searches in this drawer without
// failing the rows other sources answer. Ether does not fall back to asking
// per episode, and the source is not paused for Play.
func TestSeasonSourceFailedSeasonLookupIsOneCall(t *testing.T) {
	env := newStreamTestEnv(t)
	ctx := t.Context()
	flagged := &seasonSource{group: "SEA", failErr: context.DeadlineExceeded}
	plain := &seasonSource{group: "EPI"}
	rec := env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	env.installSeasonSource("community.example.episodes", "Episode Source", false, plain)

	season, eps := seasonEpisodes()
	out, err := env.res.SeasonReleases(ctx, season, eps, resolver.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := flagged.asked(); len(got) != 1 {
		t.Fatalf("season source calls = %v, want the one season lookup", got)
	}
	for _, st := range env.sources.Stats(ctx) {
		if st.PluginID == rec.ID && st.Searches != 1 {
			t.Fatalf("season source charged %d searches, want 1", st.Searches)
		}
	}
	for _, ep := range out.Episodes {
		for _, cr := range ep.Releases {
			if cr.Release.Indexer == "Season Source" {
				t.Fatalf("E%02d has %s from the failed source", ep.Episode, cr.Release.Name)
			}
		}
		if len(ep.Releases) == 0 {
			t.Fatalf("E%02d lost the other source's releases", ep.Episode)
		}
	}
	// The failure counted once: four searches read it, and three counted
	// failures would pause the source.
	flagged.mu.Lock()
	flagged.failErr = nil
	flagged.mu.Unlock()
	req := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1, Episode: 2}
	rels, err := env.debIdx.Search(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got := flagged.asked(); len(got) != 2 || !slices.Contains(releaseNames(rels), "Boundary.Bay.S01E02.720p.WEB-DL.DDP5.1.H.264-SEA") {
		t.Fatalf("play after a failed season lookup: calls %v, releases %q", got, releaseNames(rels))
	}
}

// Two drawers open at once each make their own season lookup and never take
// each other's rows, so no drawer caches season rows as an episode's answer.
func TestSeasonSourceDrawersDoNotShareRows(t *testing.T) {
	env := newStreamTestEnv(t)
	ctx := t.Context()
	flagged := &seasonSource{group: "SEA", entered: make(chan string, 4), release: make(chan struct{})}
	env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	var once sync.Once
	letGo := func() { once.Do(func() { close(flagged.release) }) }
	t.Cleanup(letGo)

	season, eps := seasonEpisodes()
	done := make(chan error, 2)
	open := func() {
		_, err := env.res.SeasonReleases(ctx, season, eps, resolver.SearchOptions{})
		done <- err
	}
	go open()
	waitSeason := func(which string) {
		select {
		case <-flagged.entered:
		case <-time.After(10 * time.Second):
			t.Fatalf("the %s drawer made no season lookup of its own", which)
		}
	}
	waitSeason("first")
	go open()
	waitSeason("second")
	letGo()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	// Neither drawer left E02 cached: a search for it asks the source.
	ep2 := eps[1]
	if _, err := env.res.SearchReleases(ctx, &ep2, resolver.SearchOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := flagged.asked(); len(got) != 3 || got[2] != "/stream/series/"+seasonShowIMDB+":1:2.json?season=1&episode=2" {
		t.Fatalf("calls = %v, want two season lookups then the episode's own", got)
	}
}

// A season answer's stream that plays a file lands on the file's episode
// only, and a file named for another show lands nowhere.
func TestSeasonSourceFileDecidesTheEpisode(t *testing.T) {
	env := newStreamTestEnv(t)
	ctx := t.Context()
	dir := t.TempDir()
	for _, name := range []string{"Boundary.Bay.S01E02.mkv", "Harbour.Lights.S01E02.mkv", "Harbour.Lights.S01E03.mkv", "Boundary.Bay.S01E03.720p.mkv", "S01E03.mkv"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("video"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const rangeName = "Boundary.Bay.S01E02-E03.2160p.BluRay.REMUX.HEVC-SEA"
	flagged := &seasonSource{group: "SEA", extra: []map[string]any{
		// A range name on a stream that plays the E02 file.
		{"name": "Folder", "ether": map[string]any{"id": "f-e02", "releaseName": rangeName, "file": filepath.Join(dir, "Boundary.Bay.S01E02.mkv")}},
		// Another show's file.
		{"name": "Folder", "ether": map[string]any{"id": "f-other", "file": filepath.Join(dir, "Harbour.Lights.S01E02.mkv")}},
		// Another show's file under this show's release name, and this
		// show's file under another show's release name.
		{"name": "Folder", "ether": map[string]any{"id": "f-masked", "releaseName": "Boundary.Bay.S01E03.1080p.WEB-DL.DDP5.1.H.264-SEA", "file": filepath.Join(dir, "Harbour.Lights.S01E03.mkv")}},
		{"name": "Folder", "ether": map[string]any{"id": "f-reverse", "releaseName": "Harbour.Lights.S01E03.1080p.WEB-DL.DDP5.1.H.264-SEA", "file": filepath.Join(dir, "Boundary.Bay.S01E03.720p.mkv")}},
		// A file named by its episode only names no show.
		{"name": "Folder", "ether": map[string]any{"id": "f-bare", "file": filepath.Join(dir, "S01E03.mkv")}},
		// A range name on a link whose file is E03.
		{"name": "Link", "url": "https://cdn.example/bb-e03.mkv", "behaviorHints": map[string]any{"filename": "Boundary.Bay.S01E03.720p.WEB-DL.mkv"}, "ether": map[string]any{"id": "u-e03", "releaseName": "Boundary.Bay.S01E02-E03.720p.WEB-DL.DDP5.1.H.264-LNK", "size": int64(2_000_000_000)}},
	}}
	rec := env.installSeasonSourceWith("community.example.seasons", "Season Source", true, "read", flagged)
	if err := env.mgr.SetGrants(ctx, rec.ID, plugins.Grants{Folders: []string{dir}}); err != nil {
		t.Fatal(err)
	}

	season, eps := seasonEpisodes()
	out, err := env.res.SeasonReleases(ctx, season, eps, resolver.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	where := map[string][]int{}
	for _, ep := range out.Episodes {
		for _, cr := range ep.Releases {
			if !cr.Rejected {
				where[cr.Release.GUID] = append(where[cr.Release.GUID], ep.Episode)
			}
		}
	}
	var fileE02, bare string
	for g := range where {
		switch {
		case strings.HasSuffix(g, "/Boundary.Bay.S01E02.mkv"):
			fileE02 = g
		case strings.HasSuffix(g, "/S01E03.mkv"):
			bare = g
		case strings.HasSuffix(g, "/Harbour.Lights.S01E02.mkv"), strings.HasSuffix(g, "/Harbour.Lights.S01E03.mkv"), strings.HasSuffix(g, "/Boundary.Bay.S01E03.720p.mkv"):
			t.Fatalf("%s names another show in its release or file name, yet lands on %v", g, where[g])
		}
	}
	if bare == "" || !slices.Equal(where[bare], []int{3}) {
		t.Fatalf("the plainly named S01E03.mkv lands on %v, want E03; rows %v", where[bare], where)
	}
	if fileE02 == "" || !slices.Equal(where[fileE02], []int{2}) {
		t.Fatalf("the E02 file named as a range lands on %v (guid %q), want E02 only; rows %v", where[fileE02], fileE02, where)
	}
	link := ""
	for _, ep := range out.Episodes {
		for _, cr := range ep.Releases {
			if strings.HasSuffix(cr.Release.Name, "-LNK") {
				link = cr.Release.GUID
			}
		}
	}
	if link == "" || !slices.Equal(where[link], []int{3}) {
		t.Fatalf("the E03 link named as a range lands on %v, want E03 only; rows %v", where[link], where)
	}
}

type seasonCatalog map[core.RatingKey][]core.Title

func (c seasonCatalog) Get(_ context.Context, key core.RatingKey) (*core.Title, error) {
	for _, ts := range c {
		for i := range ts {
			if ts[i].Key == key {
				return &ts[i], nil
			}
		}
	}
	return nil, core.ErrNotFound
}

func (c seasonCatalog) Children(_ context.Context, key core.RatingKey) ([]core.Title, error) {
	return slices.Clone(c[key]), nil
}

// When a flagged source is the only one and its season lookup times out,
// the console reports the timeout as it does for timed-out episode lookups,
// and the one failure is counted once.
func TestSeasonSourceTimeoutReadsAsATimeout(t *testing.T) {
	env := newStreamTestEnv(t)
	flagged := &seasonSource{group: "SEA", failErr: context.DeadlineExceeded}
	env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	season, eps := seasonEpisodes()
	show := core.Title{Key: season.ShowKey, Type: core.TypeShow, Title: "Boundary Bay", Year: 2020, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}}
	cat := seasonCatalog{0: {show, *season}, season.Key: eps}
	req := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1, Episode: 2}

	// A search reading another's timed-out call reads as that timeout.
	lookup := core.WithSeasonLookup(t.Context())
	packReq := req
	packReq.Episode = 0
	_, ownErr := env.debIdx.Search(lookup, packReq)
	_, readErr := env.debIdx.Search(lookup, req)
	if !errors.Is(readErr, context.DeadlineExceeded) || ownErr == nil || readErr.Error() != ownErr.Error() {
		t.Fatalf("shared timeout reads %v, the call's own error is %v", readErr, ownErr)
	}

	rec := httptest.NewRecorder()
	env.res.ConsoleHandler(resolver.ConsoleDeps{Catalog: cat}).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/season?key="+season.Key.String(), nil))
	var body struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusGatewayTimeout || body.Error.Code != "timeout" || body.Error.Message != "the indexers or providers did not answer in time" {
		t.Fatalf("drawer answered %d %+v, want the console's timeout", rec.Code, body.Error)
	}
	if got := flagged.asked(); len(got) != 2 {
		t.Fatalf("calls = %v, want one season lookup each time", got)
	}
	// Counted once each time (two failures; three would pause the source):
	// the next Play still reaches it.
	flagged.mu.Lock()
	flagged.failErr = nil
	flagged.mu.Unlock()
	if _, err := env.debIdx.Search(t.Context(), req); err != nil || len(flagged.asked()) != 3 {
		t.Fatalf("play after the timeout: %v, calls %v", err, flagged.asked())
	}
}
