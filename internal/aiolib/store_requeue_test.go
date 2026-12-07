package aiolib

import (
	"context"
	"errors"
	"testing"
)

// seedRequeueFixture creates one job in each interesting queue state and
// returns their ids: failed, deferred (queued, not_before in the future),
// runnable (queued, not_before passed), running and done.
func seedRequeueFixture(t *testing.T, s *Store, c *clock) (failed, deferred, runnable, running, done int64) {
	t.Helper()
	ctx := context.Background()
	now := c.t.Unix()
	set := func(key int64, state string, attempts int, notBefore int64, lastErr string) int64 {
		t.Helper()
		it, _, err := s.Enqueue(ctx, key, 1, 1, ReasonInitial, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE validation_queue SET state=?, attempts=?, not_before=?, last_error=?, updated_at=? WHERE id=?`,
			state, attempts, notBefore, lastErr, now-3600, it.ID); err != nil {
			t.Fatal(err)
		}
		return it.ID
	}
	failed = set(1, QueueFailed, 5, now-60, "indexer auth failed")
	deferred = set(2, QueueQueued, 2, now+86400, "daily budget exhausted")
	runnable = set(3, QueueQueued, 1, now-10, "transient")
	running = set(4, QueueRunning, 1, 0, "")
	done = set(5, QueueDone, 1, 0, "")
	return
}

func TestRequeueJobs(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		scope        string
		want         int64
		wantFailed   bool // failed job requeued
		wantDeferred bool // deferred job released
	}{
		{RequeueFailed, 1, true, false},
		{RequeueDeferred, 1, false, true},
		{RequeueAll, 2, true, true},
		{"", 2, true, true},
	} {
		t.Run("scope_"+tc.scope, func(t *testing.T) {
			s, c := newTestStore(t)
			failedID, deferredID, runnableID, runningID, doneID := seedRequeueFixture(t, s, c)
			n, err := s.RequeueJobs(ctx, tc.scope)
			if err != nil {
				t.Fatal(err)
			}
			if n != tc.want {
				t.Fatalf("requeued %d want %d", n, tc.want)
			}
			now := c.t.Unix()

			f, _ := s.GetQueueItem(ctx, failedID)
			if tc.wantFailed {
				if f.State != QueueQueued || f.Attempts != 0 || f.NotBefore != 0 || f.LastError != "" || f.UpdatedAt != now {
					t.Fatalf("failed job not reset: %+v", f)
				}
			} else if f.State != QueueFailed || f.Attempts != 5 || f.LastError == "" {
				t.Fatalf("failed job touched: %+v", f)
			}

			d, _ := s.GetQueueItem(ctx, deferredID)
			if tc.wantDeferred {
				if d.State != QueueQueued || d.NotBefore != 0 || d.LastError != "" || d.UpdatedAt != now || d.Attempts != 2 {
					t.Fatalf("deferred job not released: %+v", d)
				}
			} else if d.NotBefore != now+86400 || d.LastError == "" {
				t.Fatalf("deferred job touched: %+v", d)
			}

			r, _ := s.GetQueueItem(ctx, runnableID)
			if r.LastError != "transient" || r.UpdatedAt == now {
				t.Fatalf("runnable job touched: %+v", r)
			}
			if run, _ := s.GetQueueItem(ctx, runningID); run.State != QueueRunning {
				t.Fatalf("running job touched: %+v", run)
			}
			if dn, _ := s.GetQueueItem(ctx, doneID); dn.State != QueueDone {
				t.Fatalf("done job touched: %+v", dn)
			}
		})
	}
}

func TestRequeueJobsInvalidScope(t *testing.T) {
	s, c := newTestStore(t)
	seedRequeueFixture(t, s, c)
	if _, err := s.RequeueJobs(context.Background(), "everything"); !errors.Is(err, ErrInvalidRequeueScope) {
		t.Fatalf("err = %v, want ErrInvalidRequeueScope", err)
	}
	if n, _ := s.CountDeferredQueued(context.Background()); n != 1 {
		t.Fatalf("invalid scope changed rows: deferred=%d", n)
	}
}

func TestCountDeferredQueued(t *testing.T) {
	ctx := context.Background()
	s, c := newTestStore(t)
	seedRequeueFixture(t, s, c)
	if n, err := s.CountDeferredQueued(ctx); err != nil || n != 1 {
		t.Fatalf("deferred = %d, %v; want 1", n, err)
	}
	if _, err := s.RequeueJobs(ctx, RequeueAll); err != nil {
		t.Fatal(err)
	}
	if n, err := s.CountDeferredQueued(ctx); err != nil || n != 0 {
		t.Fatalf("deferred after requeue = %d, %v; want 0", n, err)
	}
}
