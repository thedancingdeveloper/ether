package plex

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type stubStoredArtworkCatalog struct {
	frontend.Catalog
	memory      *frontend.Title // held without a row; nil means the key has a row
	cached      *frontend.Title
	cachedErr   error
	get         *frontend.Title
	getErr      error
	getCalls    int
	cachedCalls int
}

func (s *stubStoredArtworkCatalog) MemoryTitle(_ context.Context, _ frontend.RatingKey) (*frontend.Title, bool, error) {
	if s.memory != nil {
		return s.memory, false, nil
	}
	return nil, true, nil
}

func (s *stubStoredArtworkCatalog) CachedGet(_ context.Context, _ frontend.RatingKey) (*frontend.Title, error) {
	s.cachedCalls++
	return s.cached, s.cachedErr
}

func (s *stubStoredArtworkCatalog) Get(_ context.Context, _ frontend.RatingKey) (*frontend.Title, error) {
	s.getCalls++
	return s.get, s.getErr
}

func withPoster() *frontend.Title {
	return &frontend.Title{Key: fightClub.Key, Type: frontend.TypeMovie, Title: "Fight Club", PosterPath: "/pB8BM7pdSp6B6Ih7QZ4DrQ3PmJK.jpg"}
}

func TestRefreshingArtworkCatalogUsesVisibleCachedRowWithArtwork(t *testing.T) {
	stub := &stubStoredArtworkCatalog{cached: withPoster()}
	got, err := (refreshingArtworkCatalog{Catalog: stub}).StoredTitle(context.Background(), fightClub.Key)
	if err != nil || got == nil || got.PosterPath != stub.cached.PosterPath {
		t.Fatalf("StoredTitle = %+v, %v", got, err)
	}
	if stub.cachedCalls != 1 || stub.getCalls != 0 {
		t.Fatalf("cachedCalls=%d getCalls=%d, want 1, 0 (no live refresh)", stub.cachedCalls, stub.getCalls)
	}
}

func TestRefreshingArtworkCatalogFallsBackToGetWithoutArtwork(t *testing.T) {
	bare := &frontend.Title{Key: fightClub.Key, Type: frontend.TypeMovie, Title: "Fight Club"}
	stub := &stubStoredArtworkCatalog{cached: bare, get: withPoster()}
	got, err := (refreshingArtworkCatalog{Catalog: stub}).StoredTitle(context.Background(), fightClub.Key)
	if err != nil || got == nil || got.PosterPath == "" {
		t.Fatalf("StoredTitle = %+v, %v", got, err)
	}
	if stub.cachedCalls != 1 || stub.getCalls != 1 {
		t.Fatalf("cachedCalls=%d getCalls=%d, want 1, 1", stub.cachedCalls, stub.getCalls)
	}
}

// A row the catalogue's gates hide (unreleased, hidden season, adult) is not
// served from the cached read; Get makes the call and refuses it.
func TestRefreshingArtworkCatalogDoesNotAdmitHiddenRows(t *testing.T) {
	stub := &stubStoredArtworkCatalog{cached: withPoster(), cachedErr: frontend.ErrNotFound, getErr: frontend.ErrNotFound}
	got, err := (refreshingArtworkCatalog{Catalog: stub}).StoredTitle(context.Background(), fightClub.Key)
	if !errors.Is(err, frontend.ErrNotFound) || got != nil {
		t.Fatalf("StoredTitle = %+v, %v; want ErrNotFound", got, err)
	}
	if stub.getCalls != 1 {
		t.Fatalf("getCalls = %d, want 1", stub.getCalls)
	}
}

// A search hit with no row is read from memory: neither Get nor the cached
// read may promote it.
func TestRefreshingArtworkCatalogKeepsSearchHitsUnpromoted(t *testing.T) {
	stub := &stubStoredArtworkCatalog{memory: withPoster()}
	got, err := (refreshingArtworkCatalog{Catalog: stub}).StoredTitle(context.Background(), fightClub.Key)
	if err != nil || got == nil {
		t.Fatalf("StoredTitle = %+v, %v", got, err)
	}
	if stub.cachedCalls != 0 || stub.getCalls != 0 {
		t.Fatalf("cachedCalls=%d getCalls=%d, want 0, 0", stub.cachedCalls, stub.getCalls)
	}
}

func TestWithArtworkStampOnlyForIssuedStamp(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	title := fightClub
	issued := f.srv.stampedThumbURL(&title, imageStamp(&title))
	issuedStamp := issued[strings.LastIndexByte(issued, '/')+1:]
	marked := func(ts string) bool {
		ctx := f.srv.withArtworkStamp(context.Background(), title.Key, "thumb", ts)
		v, _ := ctx.Value(stampedArtworkKey{}).(bool)
		return v
	}
	for _, ts := range []string{"", "1", "1-p3", "not-the-stamp", "123"} {
		if marked(ts) {
			t.Errorf("stamp %q was granted 7-day freshness", ts)
		}
	}
	if !marked(issuedStamp) {
		t.Errorf("issued stamp %q was not granted 7-day freshness", issuedStamp)
	}
	if ctx := f.srv.withArtworkStamp(context.Background(), title.Key, "art", issuedStamp); ctx.Value(stampedArtworkKey{}) != nil && issuedStamp != imageStamp(&title) {
		t.Error("a thumb stamp was accepted for another element")
	}
}
