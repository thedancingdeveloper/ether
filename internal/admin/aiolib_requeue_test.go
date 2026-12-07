package admin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/aiolib"
)

// seedRequeueJobs adds one failed job (key 1) and one deferred job (key 2).
func seedRequeueJobs(t *testing.T, h *aiolibHarness) (failedID, deferredID int64) {
	t.Helper()
	ctx := context.Background()
	f, _, err := h.store.Enqueue(ctx, 1, 0, 0, aiolib.ReasonInitial, 0)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := h.store.ClaimNext(ctx)
	if err != nil || claimed.ID != f.ID {
		t.Fatalf("claim: %+v %v", claimed, err)
	}
	if err := h.store.Fail(ctx, f.ID, "indexer auth failed", 0, 1); err != nil {
		t.Fatal(err)
	}
	d, _, err := h.store.Enqueue(ctx, 2, 0, 0, aiolib.ReasonInitial, h.clock.now().Unix()+86400)
	if err != nil {
		t.Fatal(err)
	}
	return f.ID, d.ID
}

func decodeRequeued(t *testing.T, body []byte) int64 {
	t.Helper()
	var out struct {
		Requeued *int64 `json:"requeued"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Requeued == nil {
		t.Fatalf("bad requeue response %s: %v", body, err)
	}
	return *out.Requeued
}

func TestAIOLibRequeueQueue(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		body         string
		want         int64
		wantFailed   bool
		wantDeferred bool
	}{
		{"failed", `{"scope":"failed"}`, 1, true, false},
		{"deferred", `{"scope":"deferred"}`, 1, false, true},
		{"all", `{"scope":"all"}`, 2, true, true},
		{"empty_body_defaults_to_all", ``, 2, true, true},
		{"empty_scope_defaults_to_all", `{}`, 2, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newAIOLibHarness(t)
			failedID, deferredID := seedRequeueJobs(t, h)
			rec := h.do(http.MethodPost, "/api/library/queue/requeue", tc.body)
			if rec.Code != http.StatusOK {
				t.Fatalf("got %d want 200 (%s)", rec.Code, rec.Body)
			}
			if got := decodeRequeued(t, rec.Body.Bytes()); got != tc.want {
				t.Fatalf("requeued %d want %d", got, tc.want)
			}
			f, _ := h.store.GetQueueItem(ctx, failedID)
			if tc.wantFailed != (f.State == aiolib.QueueQueued && f.Attempts == 0 && f.LastError == "") {
				t.Fatalf("failed job state %+v (want requeued=%v)", f, tc.wantFailed)
			}
			d, _ := h.store.GetQueueItem(ctx, deferredID)
			if tc.wantDeferred != (d.NotBefore == 0) {
				t.Fatalf("deferred job state %+v (want released=%v)", d, tc.wantDeferred)
			}
		})
	}
}

func TestAIOLibRequeueQueueInvalidScope(t *testing.T) {
	h := newAIOLibHarness(t)
	seedRequeueJobs(t, h)
	for _, body := range []string{`{"scope":"everything"}`, `{"scope":1}`, `{"bogus":true}`, `not json`} {
		rec := h.do(http.MethodPost, "/api/library/queue/requeue", body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %q: got %d want 400 (%s)", body, rec.Code, rec.Body)
		}
	}
	counts, err := h.store.QueueStateCounts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if counts[aiolib.QueueFailed] != 1 {
		t.Fatalf("invalid request changed rows: %+v", counts)
	}
}

func TestAIOLibRequeueQueueWakesWorker(t *testing.T) {
	// With a worker wired, a requeue must not block or fail when waking it.
	h := newAIOLibHarness(t, &stubIndexer{name: "ix", dailyCap: 100})
	seedRequeueJobs(t, h)
	rec := h.do(http.MethodPost, "/api/library/queue/requeue", `{"scope":"all"}`)
	if rec.Code != http.StatusOK || decodeRequeued(t, rec.Body.Bytes()) != 2 {
		t.Fatalf("got %d (%s)", rec.Code, rec.Body)
	}
	// Nothing left to requeue: count is zero.
	rec = h.do(http.MethodPost, "/api/library/queue/requeue", `{"scope":"all"}`)
	if rec.Code != http.StatusOK || decodeRequeued(t, rec.Body.Bytes()) != 0 {
		t.Fatalf("second requeue: got %d (%s)", rec.Code, rec.Body)
	}
}

func TestAIOLibActivityReportsDeferred(t *testing.T) {
	h := newAIOLibHarness(t)
	seedRequeueJobs(t, h)
	rec := h.do(http.MethodGet, "/api/library/activity", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d (%s)", rec.Code, rec.Body)
	}
	var out struct {
		QueueDeferred int `json:"queue_deferred"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.QueueDeferred != 1 {
		t.Fatalf("queue_deferred = %d want 1", out.QueueDeferred)
	}
}
