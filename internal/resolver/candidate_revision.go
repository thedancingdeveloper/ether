package resolver

import (
	"crypto/sha256"
	"encoding/hex"

	"github.com/braedonsaunders/ether/internal/core"
)

// CandidateRevision names the candidate set currently cached for a title: a
// digest of the ranked release IDs from its in-memory search result. It
// changes when a release appears, disappears or re-ranks, so a verdict keyed on
// it goes stale with the set. It never searches or reads the library; ok is
// false when no live search result is cached, and callers must then not reuse
// a verdict.
func (s *Service) CandidateRevision(t *core.Title) (string, bool) {
	if t == nil {
		return "", false
	}
	key := searchCacheKey(searchRequestFor(t))
	s.mu.RLock()
	e, found := s.searchCache[key]
	s.mu.RUnlock()
	if !found || e.forgotten || len(e.results) == 0 || !s.now().Before(e.expires) {
		return "", false
	}
	h := sha256.New()
	for _, r := range e.results {
		h.Write([]byte(r.ID))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:16]), true
}
