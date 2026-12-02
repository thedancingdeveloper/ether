package playback

import (
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	audioFallbackTTL    = 6 * time.Hour
	audioFallbackMaxLen = 4096
)

type audioFallbackKey struct {
	key       core.RatingKey
	profile   string
	lang      string
	releaseID string
}

// rememberAudioFallback records that playback exhausted available candidates
// looking for wanted audio language `lang` on (key, profile) and fell back to
// `releaseID`. Within audioFallbackTTL, subsequent plays of the same release
// under the same (key, profile, lang) skip repeating the dead-end failover
// probe loop while still re-checking if a different release is resolved or
// profile/language preferences change.
func (m *Manager) rememberAudioFallback(key core.RatingKey, profile, lang, releaseID string) {
	lang = strings.ToLower(strings.TrimSpace(lang))
	if key == 0 || lang == "" || releaseID == "" {
		return
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.audioFallbacks == nil {
		m.audioFallbacks = map[audioFallbackKey]time.Time{}
	}
	if len(m.audioFallbacks) >= audioFallbackMaxLen {
		for k, exp := range m.audioFallbacks {
			if !now.Before(exp) {
				delete(m.audioFallbacks, k)
			}
		}
		if len(m.audioFallbacks) >= audioFallbackMaxLen {
			clear(m.audioFallbacks)
		}
	}
	m.audioFallbacks[audioFallbackKey{
		key:       key,
		profile:   profile,
		lang:      lang,
		releaseID: releaseID,
	}] = now.Add(audioFallbackTTL)
}

func (m *Manager) audioFallbackCached(key core.RatingKey, profile, lang, releaseID string) bool {
	lang = strings.ToLower(strings.TrimSpace(lang))
	if key == 0 || lang == "" || releaseID == "" {
		return false
	}
	now := m.now()
	k := audioFallbackKey{
		key:       key,
		profile:   profile,
		lang:      lang,
		releaseID: releaseID,
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	exp, ok := m.audioFallbacks[k]
	if !ok {
		return false
	}
	if !now.Before(exp) {
		delete(m.audioFallbacks, k)
		return false
	}
	return true
}
