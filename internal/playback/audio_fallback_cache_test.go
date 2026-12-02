package playback

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestAudioFallbackCache(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := &Manager{
		deps: Deps{
			Now: func() time.Time { return now },
		},
	}

	const (
		key       = core.RatingKey(1000000001595223)
		profile   = "4K|abc"
		releaseID = "3bf71c733706ef88413a18bcd9e33b2bdbcd3598"
	)

	if m.audioFallbackCached(key, profile, "en", releaseID) {
		t.Fatal("expected cache miss before rememberAudioFallback")
	}

	m.rememberAudioFallback(key, profile, "EN", releaseID)

	if !m.audioFallbackCached(key, profile, "en", releaseID) {
		t.Fatal("expected cache hit for matching (key, profile, lang, releaseID)")
	}
	if m.audioFallbackCached(key, profile, "en", "other-release") {
		t.Fatal("expected cache miss when a different release is resolved")
	}
	if m.audioFallbackCached(key, "1080p|def", "en", releaseID) {
		t.Fatal("expected cache miss for different profile")
	}
	if m.audioFallbackCached(key, profile, "fr", releaseID) {
		t.Fatal("expected cache miss for different wanted language")
	}

	// Expire after audioFallbackTTL.
	now = now.Add(audioFallbackTTL + time.Second)
	if m.audioFallbackCached(key, profile, "en", releaseID) {
		t.Fatal("expected cache miss after TTL expiry")
	}
}
