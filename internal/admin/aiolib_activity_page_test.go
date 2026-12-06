package admin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/admin"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestAIOLibActivityQueueIsBoundedAndPaginated(t *testing.T) {
	h := newAIOLibHarness(t)
	ctx := context.Background()
	const total = 230
	for i := 1; i <= total; i++ {
		if _, _, err := h.store.Enqueue(ctx, int64(10000+i), 0, 0, aiolib.ReasonManual, 0); err != nil {
			t.Fatal(err)
		}
	}
	// Move some rows out of queued: 3 stay running, 20 fail, 7 finish.
	for i := 0; i < 30; i++ {
		job, err := h.store.ClaimNextPrioritized(ctx)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case i < 20:
			if err := h.store.Fail(ctx, job.ID, "boom", 0, 1); err != nil {
				t.Fatal(err)
			}
		case i < 27:
			if err := h.store.Ack(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
		}
	}

	type resp struct {
		Queue []struct {
			ID    int64  `json:"id"`
			State string `json:"state"`
		} `json:"queue"`
		QueueCounts  map[string]int `json:"queue_counts"`
		QueueTotal   int            `json:"queue_total"`
		QueueLimit   int            `json:"queue_limit"`
		QueueOffset  int            `json:"queue_offset"`
		QueueHasMore bool           `json:"queue_has_more"`
	}
	get := func(query string) resp {
		t.Helper()
		rec := h.do(http.MethodGet, "/api/library/activity"+query, "")
		if rec.Code != http.StatusOK {
			t.Fatalf("GET activity%s: %d %s", query, rec.Code, rec.Body)
		}
		var out resp
		decode(t, rec, &out)
		return out
	}

	def := get("")
	if len(def.Queue) != 100 || def.QueueLimit != 100 || def.QueueOffset != 0 || def.QueueTotal != total || !def.QueueHasMore {
		t.Fatalf("default page: len=%d limit=%d offset=%d total=%d more=%v", len(def.Queue), def.QueueLimit, def.QueueOffset, def.QueueTotal, def.QueueHasMore)
	}
	want := map[string]int{aiolib.QueueRunning: 3, aiolib.QueueFailed: 20, aiolib.QueueDone: 7, aiolib.QueueQueued: total - 30}
	for k, v := range want {
		if def.QueueCounts[k] != v {
			t.Fatalf("count %s = %d, want %d (%+v)", k, def.QueueCounts[k], v, def.QueueCounts)
		}
	}
	if def.Queue[0].State != aiolib.QueueRunning || def.Queue[3].State != aiolib.QueueQueued {
		t.Fatalf("unexpected ordering: %+v", def.Queue[:5])
	}

	seen := map[int64]bool{}
	for off := 0; ; off += 100 {
		p := get("?limit=100&offset=" + strconv.Itoa(off))
		for _, it := range p.Queue {
			if seen[it.ID] {
				t.Fatalf("duplicate id %d at offset %d", it.ID, off)
			}
			seen[it.ID] = true
		}
		if !p.QueueHasMore {
			break
		}
	}
	if len(seen) != total {
		t.Fatalf("paged %d rows, want %d", len(seen), total)
	}

	f := get("?state=failed&limit=5")
	if len(f.Queue) != 5 || f.QueueTotal != 20 || !f.QueueHasMore {
		t.Fatalf("failed page: len=%d total=%d more=%v", len(f.Queue), f.QueueTotal, f.QueueHasMore)
	}
	if capped := get("?limit=9999"); capped.QueueLimit != 500 || len(capped.Queue) != total || capped.QueueHasMore {
		t.Fatalf("cap: limit=%d len=%d more=%v", capped.QueueLimit, len(capped.Queue), capped.QueueHasMore)
	}
	for _, bad := range []string{"?limit=0", "?limit=x", "?offset=-1"} {
		if rec := h.do(http.MethodGet, "/api/library/activity"+bad, ""); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: got %d want 400", bad, rec.Code)
		}
	}
}

type fakeActivityCatalogHelper struct {
	admin.CatalogHelper
	titles map[core.RatingKey]*core.Title
}

func (f fakeActivityCatalogHelper) TitleDetail(_ context.Context, k core.RatingKey) (*core.Title, error) {
	return f.titles[k], nil
}

func (f fakeActivityCatalogHelper) StoredTitles(_ context.Context, keys []core.RatingKey) map[core.RatingKey]*core.Title {
	out := make(map[core.RatingKey]*core.Title, len(keys))
	for _, k := range keys {
		if t := f.titles[k]; t != nil {
			out[k] = t
		}
	}
	return out
}

func TestAIOLibActivityResolvesStoredTitles(t *testing.T) {
	ctx := context.Background()
	clk := newAIOLibClock()
	aioStore, err := aiolib.NewStore(store.OpenTest(t), clk.now)
	if err != nil {
		t.Fatal(err)
	}
	cfgStore := newStore(t, func(c *config.Config) {
		seededConfig(c)
		c.SetupComplete = true
	})
	movieKey := int64(1000000000000603)
	showKey := int64(2000000000001421)
	handler := admin.NewHandler(admin.Deps{
		Config:       cfgStore,
		IsOwnerToken: func(_ context.Context, tok string) bool { return tok == "owner-tok" },
		AIOLibrary:   &admin.AIOLibraryDeps{Store: aioStore, Now: clk.now},
		CatalogHelper: fakeActivityCatalogHelper{
			titles: map[core.RatingKey]*core.Title{
				core.RatingKey(movieKey): {Key: core.RatingKey(movieKey), Title: "The Matrix", Year: 1999},
				core.RatingKey(showKey):  {Key: core.RatingKey(showKey), Title: "Modern Family", Year: 2009},
			},
		},
	})

	if _, _, err := aioStore.Enqueue(ctx, movieKey, 0, 0, aiolib.ReasonInitial, 0); err != nil {
		t.Fatal(err)
	}
	if _, _, err := aioStore.Enqueue(ctx, showKey, 3, 17, aiolib.ReasonDecayReplace, 0); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/library/activity?limit=10", nil)
	req.Header.Set("Authorization", "Bearer owner-tok")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	var got struct {
		Queue []struct {
			CatalogKey int64  `json:"catalog_key"`
			Title      string `json:"title"`
			Year       int    `json:"year"`
		} `json:"queue"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	byKey := map[int64]struct{ title string; year int }{}
	for _, q := range got.Queue {
		byKey[q.CatalogKey] = struct{ title string; year int }{q.Title, q.Year}
	}
	if byKey[movieKey].title != "The Matrix" || byKey[movieKey].year != 1999 {
		t.Fatalf("movie = %+v, want The Matrix (1999)", byKey[movieKey])
	}
	if byKey[showKey].title != "Modern Family" || byKey[showKey].year != 2009 {
		t.Fatalf("show = %+v, want Modern Family (2009)", byKey[showKey])
	}
}
