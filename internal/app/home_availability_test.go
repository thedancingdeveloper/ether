package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/personalize"
)

func TestNewlyAvailableHomeRowsAcrossProtocols(t *testing.T) {
	a := setupTestAppOwner(t)
	ctx := t.Context()
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	released := now.AddDate(-2, 0, 0)
	show := core.ShowKey(80701)
	movie := core.Title{Key: core.MovieKey(80702), Type: core.TypeMovie, Title: "Verified movie", Released: released}
	episode := core.Title{Key: core.EpisodeKey(80701, 1, 1), Type: core.TypeEpisode, ShowKey: show, Season: 1, Episode: 1, Title: "Verified episode", Released: released}
	excluded := core.Title{Key: core.MovieKey(80703), Type: core.TypeMovie, Title: "Excluded verified movie", Released: released}
	for _, title := range []core.Title{{Key: show, Type: core.TypeShow, Title: "Verified show", Released: released}, movie, episode, excluded} {
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	// Read-only Home must reuse current verification evidence. Seed the same
	// policy stamp the availability monitor records, without probing a source.
	cfg := a.cfg.Read()
	policy, err := json.Marshal([]any{"source-suitability-v2", cfg.Quality, cfg.Resolver, cfg.Usenet.WithoutStreamParallelism(), cfg.Debrid, cfg.Indexers})
	if err != nil {
		t.Fatal(err)
	}
	stamp := fmt.Sprintf("%x", sha256.Sum256(policy))
	for index, title := range []core.Title{movie, episode, excluded} {
		at := now.Add(time.Duration(index-5) * time.Minute).Unix()
		if _, err := a.db.ExecContext(ctx, `INSERT INTO availability_releases
			(id,rating_key,source_id,generation,payload,title,name,protocol,first_seen,last_seen,first_verified,verified_at,policy,state)
			VALUES(?,?,'fixture','','{}',?,?,'usenet',?,?,?,?,?,'verified')`,
			title.Key.String(), title.Key, title.Title, title.Title, at, at, at, at, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.notInterested.Set(ctx, viewer, excluded.Key, true); err != nil {
		t.Fatal(err)
	}
	want := []string{"Ready to watch on TV", "Ready to watch in Movies"}
	if _, err := a.personalize.SavePage(ctx, core.RowPage{Key: core.PageHome, Mode: core.PageCurated, Rows: []core.Row{
		{Name: want[0], Source: core.RowSource{Kind: personalize.KindNewlyAvailEpisodes}, Placement: core.RowPlacement{Mode: core.PlacementShow}},
		{Name: want[1], Source: core.RowSource{Kind: personalize.KindNewlyAvailMovies}, Placement: core.RowPlacement{Mode: core.PlacementShow}},
	}}); err != nil {
		t.Fatal(err)
	}
	type wireItem struct {
		Name  string
		Title string
		ID    string
	}
	type wireRow struct {
		wireItem
		Items    []struct{ Title wireItem }
		Metadata []wireItem
	}
	read := func(handler http.Handler, path string, out any) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil).WithContext(ctx)
		r.Header.Set("Accept", "application/json")
		r.Header.Set("X-Plex-Token", "test-owner")
		r.Header.Set("Authorization", "Bearer fixture")
		r.Header.Set("X-Emby-Token", "fixture")
		r.Header.Set("X-Emby-Device-Id", "newly-available-fixture")
		r.Header.Set("X-Vela-Device-Id", "newly-available-fixture")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	check := func(names, items []string) {
		t.Helper()
		if !slices.Equal(names, want) || !slices.Equal(items, []string{episode.Title, movie.Title}) {
			t.Fatalf("rows=%v items=%v", names, items)
		}
	}
	identity := frontendtest.Identity{
		ResolveFunc: func(context.Context, string) (*core.User, error) { return viewer, nil },
		ResolveDeviceFunc: func(context.Context, string, core.Device) (*core.User, time.Time, error) {
			return viewer, time.Time{}, nil
		},
	}
	mount := func(protocol core.Protocol, adapter frontend.Frontend) http.Handler {
		t.Helper()
		exp, err := a.newSurfaceExperience(protocol)
		if err != nil {
			t.Fatal(err)
		}
		inst, err := adapter.Mount(ctx, frontend.Host{Identity: identity, Sessions: frontendtest.Sessions{}, Experience: exp})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inst.Close(context.Background()) })
		return inst.Handler()
	}

	t.Run("Designer", func(t *testing.T) {
		w := doAdminAPI(t, a, http.MethodPost, "/api/pages/home/preview", fmt.Sprintf(`{"viewer":%d,"device":"tv"}`, viewer.ID))
		var body struct {
			Rows []struct {
				Title string
				Items []wireItem
			}
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
			t.Fatalf("preview: %d %s", w.Code, w.Body.String())
		}
		var names, items []string
		for _, row := range body.Rows {
			names = append(names, row.Title)
			for _, item := range row.Items {
				items = append(items, item.Title)
			}
		}
		check(names, items)
	})
	t.Run("Vela", func(t *testing.T) {
		handler := mount("vela", vela.Frontend{DB: a.db, ReplayKey: make([]byte, 32)})
		var body struct{ Rows []wireRow }
		read(handler, "/vela/v0/bootstrap", &body)
		var names, items []string
		for _, row := range body.Rows {
			names = append(names, row.Name)
			for _, item := range row.Items {
				items = append(items, item.Title.Name)
			}
		}
		check(names, items)
	})
	for _, tc := range []struct {
		protocol core.Protocol
		adapter  frontend.Frontend
	}{
		{"jellyfin", mediabrowser.Jellyfin{MachineID: "availability-test"}},
		{"emby", mediabrowser.Emby{MachineID: "availability-test"}},
	} {
		t.Run(string(tc.protocol), func(t *testing.T) {
			handler := mount(tc.protocol, tc.adapter)
			var body struct{ Items []wireItem }
			read(handler, "/UserViews", &body)
			if len(body.Items) < len(want) {
				t.Fatalf("views: %+v", body.Items)
			}
			var names, latestItems, browsedItems []string
			for _, row := range body.Items[:len(want)] {
				names = append(names, row.Name)
				var latest []wireItem
				read(handler, "/Items/Latest?ParentId="+row.ID, &latest)
				for _, item := range latest {
					latestItems = append(latestItems, item.Name)
				}
				var browse struct{ Items []wireItem }
				read(handler, "/Items?ParentId="+row.ID, &browse)
				for _, item := range browse.Items {
					browsedItems = append(browsedItems, item.Name)
				}
			}
			check(names, latestItems)
			check(names, browsedItems)
		})
	}
	t.Run("Plex folder without a prior visit", func(t *testing.T) {
		var body struct{ MediaContainer struct{ Metadata []wireItem } }
		read(a.Handler(), "/hubs/items?identifier=availability.episodes&contentDirectoryID=2", &body)
		if got := body.MediaContainer.Metadata; len(got) != 1 || got[0].Title != episode.Title {
			t.Fatalf("episode shelf items: %+v", got)
		}
	})
	for _, path := range []string{"/hubs", "/hubs/promoted", "/hubs/promoted?contentDirectoryID=1,2"} {
		t.Run("Plex"+path, func(t *testing.T) {
			var body struct{ MediaContainer struct{ Hub []wireRow } }
			read(a.Handler(), path, &body)
			var names, items []string
			for _, row := range body.MediaContainer.Hub {
				if slices.Contains(want, row.Title) {
					names = append(names, row.Title)
					for _, item := range row.Metadata {
						items = append(items, item.Title)
					}
				}
			}
			check(names, items)
		})
	}
}
