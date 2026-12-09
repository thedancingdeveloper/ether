package admin_test

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/wantedexport"
)

const exportToken = "export-scoped-token"

type fakeWanted struct {
	items   []wantedexport.Item
	catalog []wantedexport.Item
}

func (f *fakeWanted) LibraryItems(_ context.Context, media string) ([]wantedexport.Item, error) {
	return f.items, nil
}

func (f *fakeWanted) Catalogue(_ context.Context, media, cursor string, limit int) ([]wantedexport.Item, string, error) {
	if cursor == "bad" {
		return nil, "", wantedexport.ErrBadCursor
	}
	return f.catalog, "", nil
}

func (f *fakeWanted) Episodes(_ context.Context, tvdb, tmdb int64) (*wantedexport.Series, error) {
	if tvdb != 302 {
		return nil, nil
	}
	return &wantedexport.Series{TVDBID: 302, TMDBID: 202, Episodes: []wantedexport.Episode{{Season: 1, Episode: 1, AirDate: "2024-03-01", Title: "One"}}}, nil
}

func wantedHandler(t *testing.T) http.Handler {
	t.Helper()
	store := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true })
	items := make([]wantedexport.Item, 5)
	for i := range items {
		items[i] = wantedexport.Item{Kind: "movie", TMDBID: int64(i + 1), Title: "T" + strconv.Itoa(i+1), Tier: "curated", Rank: i + 1}
	}
	return admin.NewHandler(admin.Deps{
		Config: store, IsOwnerToken: storedOwner(store),
		WantedExport:      &fakeWanted{items: items, catalog: items[:2]},
		WantedExportToken: exportToken,
	})
}

func wantedReq(method, target, bearer string) *http.Request {
	r := req(method, target, "")
	if bearer != "" {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	return r
}

func TestWantedExportAuth(t *testing.T) {
	h := wantedHandler(t)
	for _, tc := range []struct {
		name, method, path, token string
		want                      int
	}{
		{"no token", http.MethodGet, "/api/admin/wanted/export", "", http.StatusUnauthorized},
		{"wrong token", http.MethodGet, "/api/admin/wanted/export", "nope", http.StatusUnauthorized},
		{"scoped token", http.MethodGet, "/api/admin/wanted/export", exportToken, http.StatusOK},
		{"scoped token episodes", http.MethodGet, "/api/admin/wanted/export/episodes?tvdb_id=302", exportToken, http.StatusOK},
		{"owner token", http.MethodGet, "/ether/api/admin/wanted/export?source=catalogue", ownerToken, http.StatusOK},
		{"scoped token elsewhere", http.MethodGet, "/api/config", exportToken, http.StatusUnauthorized},
		{"scoped token unknown api", http.MethodGet, "/api/admin/wanted/other", exportToken, http.StatusUnauthorized},
		{"post", http.MethodPost, "/api/admin/wanted/export", exportToken, http.StatusMethodNotAllowed},
		{"delete episodes", http.MethodDelete, "/api/admin/wanted/export/episodes", ownerToken, http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := serve(h, wantedReq(tc.method, tc.path, tc.token))
			if rec.Code != tc.want {
				t.Fatalf("%s %s = %d %s, want %d", tc.method, tc.path, rec.Code, rec.Body, tc.want)
			}
		})
	}
}

func TestWantedExportScopedTokenUnsetRefuses(t *testing.T) {
	store := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true })
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), WantedExport: &fakeWanted{}})
	if rec := serve(h, wantedReq(http.MethodGet, "/api/admin/wanted/export", exportToken)); rec.Code != http.StatusUnauthorized {
		t.Fatalf("code = %d, want 401", rec.Code)
	}
}

func TestWantedExportLibrariesPaging(t *testing.T) {
	h := wantedHandler(t)
	var titles []string
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("cursor does not end")
		}
		rec := serve(h, wantedReq(http.MethodGet, "/api/admin/wanted/export?source=libraries&limit=2&cursor="+cursor, exportToken))
		if rec.Code != http.StatusOK {
			t.Fatalf("code = %d %s", rec.Code, rec.Body)
		}
		var page struct {
			Items      []wantedexport.Item `json:"items"`
			NextCursor string              `json:"next_cursor"`
		}
		decode(t, rec, &page)
		if len(page.Items) > 2 {
			t.Fatalf("page of %d", len(page.Items))
		}
		for _, it := range page.Items {
			titles = append(titles, it.Title)
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	if len(titles) != 5 || titles[0] != "T1" || titles[4] != "T5" {
		t.Fatalf("titles = %v", titles)
	}
}

func TestWantedExportValidation(t *testing.T) {
	h := wantedHandler(t)
	for _, target := range []string{
		"/api/admin/wanted/export?source=everything",
		"/api/admin/wanted/export?media=music",
		"/api/admin/wanted/export?order=rating",
		"/api/admin/wanted/export?limit=-1",
		"/api/admin/wanted/export?cursor=%25%25",
		"/api/admin/wanted/export?source=catalogue&cursor=bad",
		"/api/admin/wanted/export/episodes",
		"/api/admin/wanted/export/episodes?tvdb_id=abc",
	} {
		if rec := serve(h, wantedReq(http.MethodGet, target, exportToken)); rec.Code != http.StatusBadRequest {
			t.Errorf("%s = %d %s, want 400", target, rec.Code, rec.Body)
		}
	}
	if rec := serve(h, wantedReq(http.MethodGet, "/api/admin/wanted/export/episodes?tmdb_id=1", exportToken)); rec.Code != http.StatusNotFound {
		t.Errorf("unknown series = %d, want 404", rec.Code)
	}
	rec := serve(h, wantedReq(http.MethodGet, "/api/admin/wanted/export/episodes?tvdb_id=302", exportToken))
	var s wantedexport.Series
	decode(t, rec, &s)
	if s.TVDBID != 302 || len(s.Episodes) != 1 || s.Episodes[0].AirDate != "2024-03-01" {
		t.Errorf("series = %+v", s)
	}
}
