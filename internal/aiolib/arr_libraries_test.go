package aiolib

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestStoreArrSourceLibrariesCRUD(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := NewStore(db, func() time.Time { return time.Unix(1700000000, 0) })
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	if _, err := st.GetArrSourceLibrary(ctx, "radarr-main"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetArrSourceLibrary missing: got err=%v, want ErrNotFound", err)
	}

	if err := st.UpsertArrSourceLibrary(ctx, "radarr-main", 10, 3); err != nil {
		t.Fatalf("UpsertArrSourceLibrary: %v", err)
	}
	got, err := st.GetArrSourceLibrary(ctx, "radarr-main")
	if err != nil {
		t.Fatalf("GetArrSourceLibrary: %v", err)
	}
	if got.CollectionID != 10 || got.LibraryID != 3 || got.SourceID != "radarr-main" {
		t.Fatalf("got %+v, want collection=10 library=3", got)
	}

	if err := st.UpsertArrSourceLibrary(ctx, "radarr-main", 11, 4); err != nil {
		t.Fatalf("UpsertArrSourceLibrary update: %v", err)
	}
	if err := st.UpsertArrSourceLibrary(ctx, "sonarr-main", 12, 5); err != nil {
		t.Fatalf("UpsertArrSourceLibrary second: %v", err)
	}

	all, err := st.ListArrSourceLibraries(ctx)
	if err != nil {
		t.Fatalf("ListArrSourceLibraries: %v", err)
	}
	if len(all) != 2 || all[0].SourceID != "radarr-main" || all[0].LibraryID != 4 || all[1].SourceID != "sonarr-main" {
		t.Fatalf("ListArrSourceLibraries = %+v", all)
	}
}

func TestArrSyncSchedulerInvokesOnReconcileAndOnSynced(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	st, err := NewStore(db, func() time.Time { return time.Unix(1700000000, 0) })
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/movie" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[{"title":"The Signal","year":1999,"tmdbId":603,"monitored":true}]`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	var reconciled int
	var syncedSource string
	var syncedCount int

	sched, err := NewArrSyncScheduler(ArrSyncDeps{
		Store: st,
		Sources: func() []ArrSyncSourceConfig {
			return []ArrSyncSourceConfig{{
				ID:      "radarr-4k",
				Type:    ArrTypeRadarr,
				Name:    "Radarr 4K",
				URL:     srv.URL,
				APIKey:  "test-key",
				Enabled: true,
			}}
		},
		HTTPClient: srv.Client(),
		OnReconcile: func(_ context.Context, sources []ArrSyncSourceConfig) {
			reconciled += len(sources)
		},
		OnSynced: func(_ context.Context, src ArrSyncSourceConfig, res ArrImportResult) {
			syncedSource = ArrSyncKey(src)
			syncedCount = len(res.Items)
		},
	}, ArrSyncOptions{})
	if err != nil {
		t.Fatalf("NewArrSyncScheduler: %v", err)
	}

	if n := sched.SyncDue(ctx); n != 1 {
		t.Fatalf("SyncDue = %d, want 1", n)
	}
	if reconciled != 1 {
		t.Fatalf("reconciled = %d, want 1", reconciled)
	}
	if syncedSource != "radarr-4k" || syncedCount != 1 {
		t.Fatalf("syncedSource=%q syncedCount=%d, want radarr-4k / 1", syncedSource, syncedCount)
	}
}
