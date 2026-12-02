package playback

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestResumePreservesHealthVerified(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rs, err := newResumeStore(db, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { rs.close(ctx) })

	verified := resumeRecord{
		userID:         7,
		key:            42,
		release:        core.Release{ID: "rel-verified", Name: "Apex.2026.2160p"},
		profile:        "4K",
		size:           1024,
		duration:       time.Hour,
		healthVerified: true,
		updatedAt:      time.Unix(100, 0),
	}
	nzb := []byte("<nzb>verified</nzb>")
	if err := rs.put(ctx, verified, nzb, nil); err != nil {
		t.Fatal(err)
	}
	got, err := rs.get(ctx, verified.userID, verified.key)
	if err != nil || got == nil {
		t.Fatalf("get verified: rec=%v err=%v", got, err)
	}
	if !got.healthVerified {
		t.Fatalf("expected persisted resume record to preserve healthVerified=true")
	}
	if !got.point(nzb).HealthVerified {
		t.Fatalf("expected ResumePoint to preserve HealthVerified=true")
	}

	rs.noteLive(verified, nzb)
	rs.freshMu.Lock()
	live := rs.live[resumeKey{verified.userID, verified.key}]
	rs.freshMu.Unlock()
	if live.res == nil || !live.res.HealthVerified {
		t.Fatalf("expected live resume resolution to preserve HealthVerified=true, got %+v", live.res)
	}

	unverified := resumeRecord{
		userID:         7,
		key:            43,
		release:        core.Release{ID: "rel-unverified", Name: "Unverified.2026"},
		profile:        "4K",
		healthVerified: false,
		updatedAt:      time.Unix(101, 0),
	}
	if err := rs.put(ctx, unverified, []byte("<nzb>unverified</nzb>"), nil); err != nil {
		t.Fatal(err)
	}
	gotUnv, err := rs.get(ctx, unverified.userID, unverified.key)
	if err != nil || gotUnv == nil {
		t.Fatalf("get unverified: rec=%v err=%v", gotUnv, err)
	}
	if gotUnv.healthVerified {
		t.Fatalf("expected unverified resume record to stay healthVerified=false")
	}
}
