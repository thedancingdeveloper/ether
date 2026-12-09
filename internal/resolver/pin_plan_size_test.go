package resolver

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestNotePinnedPlanSizePersists(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	cfg := testCfg()
	svc := New(&fakeIndexer{}, fakeHealth{}, db, cfg, Options{})
	defer svc.Close()
	key := core.MovieKey(949)
	// A caller-supplied plan size is never trusted at pin time.
	rel := core.Release{ID: "rel-rar", Name: "Heat.1995.1080p", Size: 8_500_000_000, PlanSize: 1}
	if _, err := svc.Pin(ctx, key, "Heat", rel, ""); err != nil {
		t.Fatal(err)
	}
	if p, _ := svc.PinFor(key); p.Release.PlanSize != 0 {
		t.Fatalf("pin plan size = %d, want 0", p.Release.PlanSize)
	}
	svc.NotePinnedPlanSize(ctx, key, "rel-other", 7_000_000_000) // not the pinned release
	svc.NotePinnedPlanSize(ctx, key, "rel-rar", 8_000_000_000)
	if p, _ := svc.PinFor(key); p.Release.PlanSize != 8_000_000_000 || p.Release.Size != 8_500_000_000 {
		t.Fatalf("pin release = %+v", p.Release)
	}
	svc2 := New(&fakeIndexer{}, fakeHealth{}, db, cfg, Options{})
	defer svc2.Close()
	if p, ok := svc2.PinFor(key); !ok || p.Release.PlanSize != 8_000_000_000 {
		t.Fatalf("reloaded pin = %+v ok=%v", p.Release, ok)
	}
}
