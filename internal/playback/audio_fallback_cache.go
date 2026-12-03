package playback

import (
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	audioFallbackTTL    = 6 * time.Hour
	audioFallbackMaxLen = 4096
)

// candidateRevisioner is an optional Resolver capability: a cheap per-title
// digest of the candidate set the resolver currently holds.
type candidateRevisioner interface {
	CandidateRevision(*core.Title) (string, bool)
}

type audioFallbackKey struct {
	key       core.RatingKey
	profile   string
	langs     string // every language the viewer's audio search accepts
	releaseID string
	revision  string // candidate set the search ran against
}

// audioFallbackScope returns the cache key's language and revision parts for
// a session, or ok=false when nothing sound can be keyed (no languages, or the
// resolver has no candidate revision for the title). It reads only in-memory
// state: no library or indexer lookup.
func (m *Manager) audioFallbackScope(s *session, wanted []string) (langs, revision string, ok bool) {
	rv, can := m.deps.Resolver.(candidateRevisioner)
	if !can || s == nil || s.title == nil {
		return "", "", false
	}
	revision, ok = rv.CandidateRevision(s.title)
	if !ok || revision == "" {
		return "", "", false
	}
	all := slices.Clone(wanted)
	all = append(all, m.effectiveResolveUser(m.ctx, s.user).AudioLanguages...)
	for i := range all {
		all[i] = strings.ToLower(strings.TrimSpace(all[i]))
	}
	all = slices.DeleteFunc(all, func(l string) bool { return l == "" })
	if len(all) == 0 {
		return "", "", false
	}
	// Order is preference order; adding or reordering a language must miss.
	return strings.Join(all, ","), revision, true
}

// rememberAudioFallback records that a completed search for the audio
// languages `langs` on (key, profile) found nothing better than `releaseID`
// among the candidate set `revision`. Within audioFallbackTTL, replaying the
// same release skips the dead-end failover probe loop, while a changed
// candidate set, language list, profile or release misses and searches again.
func (m *Manager) rememberAudioFallback(key core.RatingKey, profile, langs, revision, releaseID string) {
	if key == 0 || langs == "" || revision == "" || releaseID == "" {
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
		langs:     langs,
		releaseID: releaseID,
		revision:  revision,
	}] = now.Add(audioFallbackTTL)
}

func (m *Manager) audioFallbackCached(key core.RatingKey, profile, langs, revision, releaseID string) bool {
	if key == 0 || langs == "" || revision == "" || releaseID == "" {
		return false
	}
	now := m.now()
	k := audioFallbackKey{
		key:       key,
		profile:   profile,
		langs:     langs,
		releaseID: releaseID,
		revision:  revision,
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
