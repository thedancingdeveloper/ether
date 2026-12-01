package plex

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"time"
)

func TestTimelineProgressDoesNotBlockOnOwnerLock(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()

	unlock, err := f.srv.lockPlaybackOwner(context.Background(), ownerUser.ID, "client-1")
	if err != nil {
		t.Fatalf("lockPlaybackOwner: %v", err)
	}
	defer unlock()

	for _, state := range []string{"playing", "paused", "buffering"} {
		done := make(chan int, 1)
		go func() {
			rec := f.get(t, "/:/timeline?ratingKey=1000000000000550&key=/library/metadata/1000000000000550&state="+state+"&time=120000&duration=8340000")
			done <- rec.Code
		}()
		select {
		case code := <-done:
			if code != http.StatusOK {
				t.Fatalf("state=%s: status %d, want 200", state, code)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("state=%s timeline blocked on owner lock", state)
		}
	}
}

func TestTimelineStoppedWaitsForOwnerLock(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()

	unlock, err := f.srv.lockPlaybackOwner(context.Background(), ownerUser.ID, "client-1")
	if err != nil {
		t.Fatalf("lockPlaybackOwner: %v", err)
	}

	done := make(chan int, 1)
	go func() {
		rec := f.get(t, "/:/timeline?ratingKey=1000000000000550&key=/library/metadata/1000000000000550&state=stopped&time=120000&duration=8340000")
		done <- rec.Code
	}()

	select {
	case code := <-done:
		unlock()
		t.Fatalf("stopped timeline returned early (%d) while owner lock was held", code)
	case <-time.After(50 * time.Millisecond):
	}

	unlock()
	select {
	case code := <-done:
		if code != http.StatusOK {
			t.Fatalf("stopped timeline: status %d, want 200", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stopped timeline did not finish after owner lock was released")
	}
}

func TestPlayRequestSettingsDiff(t *testing.T) {
	a := playRequest{key: 42, sessionID: "s1", protocol: "hls", audioSel: 1, subtitles: "auto"}
	b := a
	if diff := a.settingsDiff(b); len(diff) != 0 {
		t.Fatalf("identical settings diff = %v, want empty", diff)
	}
	b.sessionID = "s2"
	b.audioSel = 2
	diff := a.settingsDiff(b)
	if !slices.Contains(diff, "sessionID") || !slices.Contains(diff, "audioSel") || len(diff) != 2 {
		t.Fatalf("settingsDiff = %v, want [sessionID audioSel]", diff)
	}
}
