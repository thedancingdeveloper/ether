package resolver

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func revRel(id, name string) core.Release {
	r := rel(id, name, 8000)
	r.Info = releaseparse.Parse(r.Name)
	return r
}

// A release that arrives through the feed joins the ranked pool without
// touching the cached indexer results, so the revision must move with it.
func TestCandidateRevisionIncludesFeedReleases(t *testing.T) {
	idx := &fakeIndexer{releases: []core.Release{revRel("idx", "The.Signal.1999.1080p.BluRay.x264-GRP")}}
	var mu sync.Mutex
	var feed []core.Release
	s := New(idx, fakeHealth{unhealthy: map[string]bool{"feed-fr": true}}, nil, testCfg(), Options{Discovered: func(context.Context, *core.Title) []core.Release {
		mu.Lock()
		defer mu.Unlock()
		return append([]core.Release(nil), feed...)
	}})
	defer s.Close()
	title := matrixTitle()
	if _, ok := s.CandidateRevision(title); ok {
		t.Fatal("revision before any resolve ranked a pool")
	}
	resolve := func() {
		t.Helper()
		if _, err := s.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: webCaps()}); err != nil {
			t.Fatal(err)
		}
	}
	resolve()
	first, ok := s.CandidateRevision(title)
	if !ok {
		t.Fatal("no revision after a complete resolve")
	}
	mu.Lock()
	feed = []core.Release{revRel("feed-fr", "The.Signal.1999.FRENCH.1080p.BluRay.x264-GRP")}
	mu.Unlock()
	resolve()
	next, ok := s.CandidateRevision(title)
	if !ok || next == first {
		t.Fatalf("a new feed release did not change the revision (%q -> %q)", first, next)
	}
}

// A resolve that answers from the feed without ranking the whole pool leaves
// no revision behind, rather than an older one.
func TestCandidateRevisionDroppedByFeedAnswer(t *testing.T) {
	idx := &fakeIndexer{releases: []core.Release{revRel("idx", "The.Signal.1999.1080p.BluRay.x264-GRP")}}
	var feed []core.Release
	s := New(idx, fakeHealth{}, nil, testCfg(), Options{Discovered: func(context.Context, *core.Title) []core.Release { return feed }})
	defer s.Close()
	title := matrixTitle()
	if _, err := s.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: webCaps()}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.CandidateRevision(title); !ok {
		t.Fatal("no revision after a complete resolve")
	}
	feed = []core.Release{revRel("feed", "The.Signal.1999.FRENCH.1080p.BluRay.x264-GRP")}
	if _, err := s.Resolve(t.Context(), core.ResolveRequest{Title: title, Client: webCaps()}); err != nil {
		t.Fatal(err)
	}
	if rev, ok := s.CandidateRevision(title); ok {
		t.Fatalf("a feed-answered resolve left a stale revision %q", rev)
	}
}

// A resolve that hit a gap (a failed search) leaves no revision, and one with
// exclusions, which skips the feed and library, does not overwrite a full one.
func TestCandidateRevisionSkippedWhenPoolPartial(t *testing.T) {
	idx := &fakeIndexer{releases: []core.Release{revRel("a", "The.Signal.1999.1080p.BluRay.x264-GRP"), revRel("b", "The.Signal.1999.720p.BluRay.x264-GRP")}}
	s := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	title := matrixTitle()
	ctx, cov := core.WithSearchCoverage(t.Context())
	_ = cov
	if _, err := s.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps(), Exclude: []string{"a"}}); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.CandidateRevision(title); ok {
		t.Fatal("a resolve with exclusions recorded a revision")
	}
}

// failingRescueIndexer finds nothing and fails its rescue search outright.
type failingRescueIndexer struct{ fakeIndexer }

func (f *failingRescueIndexer) SearchRescue(context.Context, core.SearchRequest) ([]core.Release, error) {
	return nil, errors.New("indexer unreachable")
}

// A rescue that fails ends in ErrNotAvailable, but the search did not finish:
// the playback-wide coverage must record the gap, and no revision is left.
func TestFailedRescueMarksSearchIncomplete(t *testing.T) {
	s := New(&failingRescueIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	defer s.Close()
	title := matrixTitle()
	ctx, cov := core.WithSearchCoverage(t.Context())
	_, err := s.Resolve(ctx, core.ResolveRequest{Title: title, Client: webCaps()})
	if !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("resolve error = %v, want not available", err)
	}
	if !cov.Incomplete() {
		t.Fatal("a failed rescue left the search looking complete")
	}
	if _, ok := s.CandidateRevision(title); ok {
		t.Fatal("a partial search left a revision")
	}
}
