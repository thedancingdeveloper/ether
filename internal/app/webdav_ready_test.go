package app

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// A RAR pin's NZB total is not the streamed length; the ready tree must not
// list it until playback has recorded the plan size, and then must advertise
// the plan size.
func TestReadyPinsRequirePlanSize(t *testing.T) {
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	pin := resolver.Pin{
		TitleKey:   core.MovieKey(949),
		Release:    core.Release{ID: "rel-rar", Size: 8_500_000_000},
		PinnedAt:   at,
		LastStatus: resolver.PinHealthy,
	}
	if got := readyPins([]resolver.Pin{pin}); len(got) != 0 {
		t.Fatalf("unplayed pin listed: %+v", got)
	}
	pin.Release.PlanSize = 8_000_000_000
	got := readyPins([]resolver.Pin{pin})
	if len(got) != 1 || got[0].Size != 8_000_000_000 || got[0].ReleaseID != "rel-rar" || !got[0].CheckedAt.Equal(at) {
		t.Fatalf("played pin = %+v, want plan size 8000000000", got)
	}
	unhealthy, fallback := pin, pin
	unhealthy.LastStatus = resolver.PinUnhealthy
	fallback.Fallback = true
	if got := readyPins([]resolver.Pin{unhealthy, fallback}); len(got) != 0 {
		t.Fatalf("unhealthy or fallback pin listed: %+v", got)
	}
}
