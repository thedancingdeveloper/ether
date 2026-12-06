package sessions

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/handles/capability"
	"github.com/braedonsaunders/ether/internal/store"
)

// deliveryTestPublish reserves a token and publishes one grant, returning the
// publish error unchanged so callers can inspect it.
func deliveryTestPublish(t *testing.T, db *sql.DB, viewer, item int64, device string, at time.Time) error {
	t.Helper()
	token, err := reserveDeliveryToken(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	_, err = publishDeliveryAuthority(context.Background(), db, deliveryAuthority{ViewerID: viewer, ItemID: item, Surface: "silo", DeviceID: device,
		SessionID: "s", Generation: 1, ReleaseID: "r", Revision: "v", Token: token}, at)
	return err
}

// A viewer whose quota is full of expired grants must still publish. A
// neighbour viewer in the same shard holds the oldest expired grants, so the
// bounded retirement drains those and never reaches this viewer's rows. Before
// LiveAfterMillis, admission counted all 256 expired rows and the retirement
// was rolled back with the failed publish, so the viewer stayed saturated.
func TestDeliveryAuthorityExpiredGrantsDoNotExhaustViewer(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	t0 := time.UnixMilli(1_800_000_000_000)
	const viewer = 8
	neighbour := viewer + capability.HeaderShardCount
	for item := int64(1); item <= 32; item++ {
		if err := deliveryTestPublish(t, db, neighbour, item, "tv", t0.Add(-time.Hour)); err != nil {
			t.Fatalf("neighbour publish %d: %v", item, err)
		}
	}
	for item := int64(1); item <= 256; item++ {
		if err := deliveryTestPublish(t, db, viewer, item, "tv", t0); err != nil {
			t.Fatalf("viewer publish %d: %v", item, err)
		}
	}
	if err := deliveryTestPublish(t, db, viewer, 1000, "phone", t0.Add(3*time.Hour)); err != nil {
		t.Fatalf("publish for viewer with 256 expired grants: %v", err)
	}
	if _, ok, err := lookupDeliveryAuthority(ctx, db, viewer, 1000, "silo", "phone"); err != nil || !ok {
		t.Fatalf("new grant not stored: ok=%v err=%v", ok, err)
	}
	var left int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM capability_headers WHERE namespace=? AND viewer_id=?`, deliveryNamespace, neighbour).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("expired neighbour grants left after publish: %d, want 0 (retirement should commit)", left)
	}
}

// Live grants still bound a viewer: a publish over the live quota fails with
// the delivery domain named, and its own row is not stored.
func TestDeliveryAuthorityLiveGrantsStillBoundViewer(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	t0 := time.UnixMilli(1_800_000_000_000)
	const viewer = 8
	for item := int64(1); item <= 256; item++ {
		if err := deliveryTestPublish(t, db, viewer, item, "tv", t0); err != nil {
			t.Fatalf("viewer publish %d: %v", item, err)
		}
	}
	err := deliveryTestPublish(t, db, viewer, 1000, "phone", t0.Add(time.Hour))
	var capacity *capability.CapacityError
	if !errors.As(err, &capacity) {
		t.Fatalf("publish over live quota: err=%v, want CapacityError", err)
	}
	if !strings.Contains(err.Error(), "delivery capacity reached (viewer)") {
		t.Fatalf("error %q does not name the delivery domain", err.Error())
	}
	if _, ok, err := lookupDeliveryAuthority(ctx, db, viewer, 1000, "silo", "phone"); err != nil || ok {
		t.Fatalf("refused grant was stored: ok=%v err=%v", ok, err)
	}
}
