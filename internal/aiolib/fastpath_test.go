package aiolib

import (
	"context"
	"testing"
)

func TestDecayByReleaseIDMarksDecayedAndEnqueues(t *testing.T) {
	ctx := context.Background()
	s, _ := newTestStore(t)
	row, err := s.UpsertValidatedRelease(ctx, ValidatedRelease{CatalogKey: 5, Season: 2, Episode: 3, ReleaseID: "rel", NZBBlobKey: "k", QualityProfile: "1080p"})
	if err != nil {
		t.Fatal(err)
	}
	lib := &Library{Store: s}

	changed, err := lib.DecayRelease(ctx, "rel")
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if _, err := lib.ReadyRelease(ctx, 5, 2, 3, "1080p"); err != ErrNotFound {
		t.Fatalf("decayed release still ready: %v", err)
	}
	got, _ := s.GetValidatedRelease(ctx, 5, 2, 3, "1080p")
	if got.ID != row.ID || got.Status != ReleaseDecayed {
		t.Fatalf("row %+v", got)
	}
	q, err := s.ListQueue(ctx, QueueQueued)
	if err != nil || len(q) != 1 || q[0].Reason != ReasonDecayReplace || q[0].CatalogKey != 5 || q[0].Season != 2 || q[0].Episode != 3 {
		t.Fatalf("queue %+v err=%v", q, err)
	}

	// Second report and unknown ids are no-ops.
	for _, id := range []string{"rel", "other", ""} {
		if changed, err := lib.DecayRelease(ctx, id); err != nil || changed {
			t.Fatalf("id %q changed=%v err=%v", id, changed, err)
		}
	}
	if q, _ := s.ListQueue(ctx, QueueQueued); len(q) != 1 {
		t.Fatalf("queue grew: %+v", q)
	}
}
