package plex

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type stubStoredArtworkCatalog struct {
	frontend.Catalog
	storedTitle *frontend.Title
	getCalls    int
	storedCalls int
}

func (s *stubStoredArtworkCatalog) MemoryTitle(_ context.Context, _ frontend.RatingKey) (*frontend.Title, bool, error) {
	return nil, true, nil
}

func (s *stubStoredArtworkCatalog) StoredTitle(_ context.Context, _ frontend.RatingKey) (*frontend.Title, error) {
	s.storedCalls++
	return s.storedTitle, nil
}

func (s *stubStoredArtworkCatalog) Get(_ context.Context, _ frontend.RatingKey) (*frontend.Title, error) {
	s.getCalls++
	return s.storedTitle, nil
}

func TestRefreshingArtworkCatalogPrefersStoredTitleWhenArtworkPresent(t *testing.T) {
	stub := &stubStoredArtworkCatalog{
		storedTitle: &frontend.Title{
			Key:        fightClub.Key,
			Type:       frontend.TypeMovie,
			Title:      "Fight Club",
			PosterPath: "/pB8BM7pdSp6B6Ih7QZ4DrQ3PmJK.jpg",
		},
	}
	cat := refreshingArtworkCatalog{Catalog: stub}
	got, err := cat.StoredTitle(context.Background(), fightClub.Key)
	if err != nil {
		t.Fatalf("StoredTitle: %v", err)
	}
	if got == nil || got.PosterPath != stub.storedTitle.PosterPath {
		t.Fatalf("unexpected title: %+v", got)
	}
	if stub.storedCalls != 1 {
		t.Fatalf("storedCalls = %d, want 1", stub.storedCalls)
	}
	if stub.getCalls != 0 {
		t.Fatalf("getCalls = %d, want 0 (poster lookup must not trigger live catalog.Get)", stub.getCalls)
	}
}

func TestRefreshingArtworkCatalogFallsBackToGetWhenStoredHasNoArtwork(t *testing.T) {
	stub := &stubStoredArtworkCatalog{
		storedTitle: &frontend.Title{
			Key:   fightClub.Key,
			Type:  frontend.TypeMovie,
			Title: "Fight Club",
		},
	}
	cat := refreshingArtworkCatalog{Catalog: stub}
	if _, err := cat.StoredTitle(context.Background(), fightClub.Key); err != nil {
		t.Fatalf("StoredTitle: %v", err)
	}
	if stub.storedCalls != 1 || stub.getCalls != 1 {
		t.Fatalf("storedCalls=%d getCalls=%d, want 1, 1", stub.storedCalls, stub.getCalls)
	}
}
