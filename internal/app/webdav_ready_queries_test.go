package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/webdav"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/store"
)

// A PROPFIND of /webdav/ready reads library membership once per library, not
// once per pinned title per library: with thousands of pins and several
// bounded libraries it stays under a small, fixed number of queries, and the
// groups list the same members as before.
func TestWebDAVReadyPropfindBatchesMembership(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenPath(ctx, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	libs, err := libraries.New(ctx, db, libraries.Options{})
	if err != nil {
		t.Fatal(err)
	}

	const pins = 2000
	if _, err := libs.CreateCollection(ctx, "Evens", 41, core.TypeMovie, core.Presentations{}); err != nil {
		t.Fatal(err)
	}
	if _, err := libs.CreateCollection(ctx, "Thirds", 42, core.TypeMovie, core.Presentations{}); err != nil {
		t.Fatal(err)
	}
	if _, err := libs.Create(ctx, "Crime", core.TypeMovie, nil, "", core.Presentations{}, libraries.WithCatalogueSources([]string{"mdblist:9"})); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= pins; i++ {
		key := int64(core.MovieKey(int64(i)))
		if i%2 == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(41,?,?,1)`, i, key); err != nil {
				t.Fatal(err)
			}
		}
		if i%3 == 0 {
			// Unshared members of a collection are not part of the library.
			if _, err := tx.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key,shared) VALUES(42,?,?,?)`, i, key, i%2); err != nil {
				t.Fatal(err)
			}
		}
		if i%5 == 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, core.CatalogueSourceStorageKey("mdblist:9"), key); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	a := &App{libraries: libs}
	ready := a.webdavPinnedReady()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ready.Pins = func() []webdav.ReadyPin {
		out := make([]webdav.ReadyPin, 0, pins)
		for i := 1; i <= pins; i++ {
			out = append(out, webdav.ReadyPin{Item: core.MovieKey(int64(i)), ReleaseID: fmt.Sprintf("rel-%d", i), Size: 100, CheckedAt: at})
		}
		return out
	}
	ready.Titles = func(_ context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error) {
		out := make(map[core.RatingKey]core.Title, len(keys))
		for _, k := range keys {
			out[k] = core.Title{Key: k, Type: core.TypeMovie, Title: fmt.Sprintf("Film %d", int64(k-core.MovieKey(0))), Year: 2000}
		}
		return out, nil
	}

	identity := frontendtest.Identity{ResolveFunc: func(_ context.Context, token string) (*frontend.Viewer, error) {
		if token == "grant" {
			return &frontend.Viewer{ID: 7, IsOwner: true}, nil
		}
		return nil, errors.New("bad grant")
	}}
	sessions := frontendtest.Sessions{OpenFunc: func(context.Context, frontend.OpenRequest) (frontend.Session, error) {
		t.Fatal("ready listing opened a playback session")
		return frontend.Session{}, nil
	}}
	inst, err := webdav.Frontend{Ready: ready, ReadyCacheTTL: -1}.Mount(ctx, frontend.Host{Identity: identity, Experience: frontendtest.Experience{}, Sessions: sessions})
	if err != nil {
		t.Fatal(err)
	}
	var stats *store.QueryStats
	handler := inst.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, s := store.WithQueryStats(r.Context())
		stats = s
		handler.ServeHTTP(w, r.WithContext(ctx))
	}))
	t.Cleanup(srv.Close)
	propfind := func(path string) string {
		t.Helper()
		req, err := http.NewRequest("PROPFIND", srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.SetBasicAuth("7", "grant")
		req.Header.Set("Depth", "1")
		res, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, _ := io.ReadAll(res.Body)
		if res.StatusCode != http.StatusMultiStatus {
			t.Fatalf("PROPFIND %s = %d %s", path, res.StatusCode, body)
		}
		if q := stats.Queries(); q >= 50 {
			t.Fatalf("PROPFIND %s ran %d queries, want under 50", path, q)
		}
		return string(body)
	}

	root := propfind("/webdav/ready/")
	for _, name := range []string{"Evens", "Thirds", "Crime", "Movies"} {
		if !strings.Contains(root, "/webdav/ready/"+name+"/") {
			t.Fatalf("root listing lacks %s: %s", name, root)
		}
	}
	cases := []struct {
		dir  string
		want func(i int) bool
	}{
		{"Evens", func(i int) bool { return i%2 == 0 }},
		{"Thirds", func(i int) bool { return i%3 == 0 && i%2 == 1 }},
		{"Crime", func(i int) bool { return i%5 == 0 }},
	}
	for _, c := range cases {
		body := propfind("/webdav/ready/" + c.dir + "/")
		for i := 1; i <= pins; i++ {
			href := fmt.Sprintf("/webdav/ready/%s/Film%%20%d%%20%%282000%%29/", c.dir, i)
			if got := strings.Contains(body, href); got != c.want(i) {
				t.Fatalf("%s listing of film %d = %v, want %v", c.dir, i, got, c.want(i))
			}
		}
	}
}
