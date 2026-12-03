package resolver

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestCandidateRevisionTracksCachedCandidateSet(t *testing.T) {
	db := store.OpenTest(t)
	s := New(&fakeIndexer{}, nil, db, testCfg(), Options{})
	defer s.Close()
	title := &core.Title{Key: 1, Type: core.TypeMovie, Title: "The Signal", Year: 1999}
	key := searchCacheKey(searchRequestFor(title))
	put := func(expires time.Time, ids ...string) {
		var rels []core.Release
		for _, id := range ids {
			rels = append(rels, core.Release{ID: id})
		}
		s.mu.Lock()
		s.searchCache[key] = searchCacheEntry{results: rels, expires: expires}
		s.mu.Unlock()
	}

	if _, ok := s.CandidateRevision(title); ok {
		t.Fatal("revision without a cached search")
	}
	put(time.Now().Add(time.Hour), "a", "b")
	first, ok := s.CandidateRevision(title)
	if !ok || first == "" {
		t.Fatal("no revision for a cached search")
	}
	if again, _ := s.CandidateRevision(title); again != first {
		t.Fatal("revision changed with the candidate set unchanged")
	}
	put(time.Now().Add(time.Hour), "a", "b", "c")
	if next, _ := s.CandidateRevision(title); next == first {
		t.Fatal("revision did not change when a candidate appeared")
	}
	put(time.Now().Add(-time.Minute), "a", "b")
	if _, ok := s.CandidateRevision(title); ok {
		t.Fatal("revision from an expired search")
	}
}
