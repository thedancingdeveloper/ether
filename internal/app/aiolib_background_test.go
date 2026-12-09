package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
)

func aiolibBackgroundGetenv(value string, set bool) func(string) string {
	return func(key string) string {
		if key == aiolibBackgroundEnv && set {
			return value
		}
		return ""
	}
}

func TestAIOLibBackgroundDisabledSkipsLoops(t *testing.T) {
	a := setupTestApp(t, true)
	if a.aiolibQueue == nil || a.aiolibRecheck == nil || a.aiolibRSS == nil {
		t.Fatal("aiolib loops not constructed")
	}
	calls := 0
	started := a.startAIOLibBackground(context.Background(), aiolibBackgroundGetenv("0", true), func(func()) { calls++ })
	if calls != 0 || len(started) != 0 {
		t.Fatalf("flag 0 started %d loops (%v), want none", calls, started)
	}

	// The admin API keeps answering without the background loops.
	ctx := context.Background()
	local, err := identity.NewLocal(a.db)
	if err != nil {
		t.Fatal(err)
	}
	ownerID, err := local.CreateOwner(ctx, "owner", "correct-horse-battery-staple")
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	ownerToken, err := grants.Issue(ctx, ownerID, nil, "owner", core.Device{ID: "aiolib-background-test"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:32400/ether/api/library/monitors", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Authorization", "Bearer "+ownerToken)
	w := httptest.NewRecorder()
	a.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/library/monitors = %d, want 200: %s", w.Code, w.Body.String())
	}
}

func TestAIOLibBackgroundEnabledStartsLoops(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		set   bool
	}{
		{"unset", "", false},
		{"one", "1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := setupTestApp(t, true)
			calls := 0
			started := a.startAIOLibBackground(context.Background(), aiolibBackgroundGetenv(tc.value, tc.set), func(func()) { calls++ })
			if want := []string{"queue", "recheck", "rss"}; !reflect.DeepEqual(started, want) || calls != 3 {
				t.Fatalf("started = %v (%d calls), want %v", started, calls, want)
			}
		})
	}
}
