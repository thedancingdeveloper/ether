package aiolib

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestArrSyncSchedulerPeriodicSync(t *testing.T) {
	st, _ := newTestStore(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "radarr-test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/api/v3/movie" {
			hits.Add(1)
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"id": 1, "title": "The Matrix", "year": 1999, "tmdbId": 603, "monitored": true},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var woke atomic.Int32

	sched, err := NewArrSyncScheduler(ArrSyncDeps{
		Store: st,
		Sources: func() []ArrSyncSourceConfig {
			return []ArrSyncSourceConfig{
				{
					ID:             "radarr-main",
					Type:           ArrTypeRadarr,
					URL:            srv.URL,
					APIKey:         "radarr-test-key",
					Enabled:        true,
					Interval:       30 * time.Minute,
					QualityProfile: "1080p",
					QueueSearch:    true,
				},
				{
					ID:      "sonarr-disabled",
					Type:    ArrTypeSonarr,
					URL:     srv.URL,
					APIKey:  "sonarr-test-key",
					Enabled: false,
				},
			}
		},
		HTTPClient: srv.Client(),
		WakeWorker: func() { woke.Add(1) },
	}, ArrSyncOptions{
		Now:          func() time.Time { return now },
		TickInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewArrSyncScheduler() error = %v", err)
	}

	// First SyncDue should sync radarr-main and skip sonarr-disabled.
	if n := sched.SyncDue(context.Background()); n != 1 {
		t.Fatalf("first SyncDue() = %d, want 1", n)
	}
	if hits.Load() != 1 {
		t.Fatalf("radarr hits = %d, want 1", hits.Load())
	}
	if woke.Load() != 1 {
		t.Fatalf("WakeWorker calls = %d, want 1", woke.Load())
	}

	// Second SyncDue before interval elapses should not re-sync.
	now = now.Add(10 * time.Minute)
	if n := sched.SyncDue(context.Background()); n != 0 {
		t.Fatalf("second SyncDue() before interval = %d, want 0", n)
	}

	// After interval elapses, SyncDue should sync again.
	now = now.Add(25 * time.Minute)
	if n := sched.SyncDue(context.Background()); n != 1 {
		t.Fatalf("third SyncDue() after interval = %d, want 1", n)
	}
	if hits.Load() != 2 {
		t.Fatalf("radarr hits after interval = %d, want 2", hits.Load())
	}

	status := sched.Status()
	stRadarr, ok := status["radarr-main"]
	if !ok {
		t.Fatalf("missing status for radarr-main: %+v", status)
	}
	if stRadarr.LastError != "" || stRadarr.LastImported != 1 || stRadarr.LastSuccessAt == nil {
		t.Fatalf("unexpected radarr-main status: %+v", stRadarr)
	}
}
