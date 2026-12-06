package catalog

import (
	"context"
	"errors"
	"github.com/braedonsaunders/ether/internal/core"
	"testing"
)

func TestOwnerTagsAndMetadataFlags(t *testing.T) {
	c := largeCatalogue(t, 3)
	ctx := context.Background()
	key := core.MovieKey(2)
	query := core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, Tags: []string{"Friday"}}, Limit: 10}
	page, err := c.Browse(ctx, query)
	if err != nil || page.Total != 0 {
		t.Fatalf("empty tags: %+v %v", page, err)
	}
	if err := c.SetTitleTags(ctx, key, []string{" Friday ", "friday", "Favourites"}); err != nil {
		t.Fatal(err)
	}
	page, err = c.Browse(ctx, query)
	if err != nil || page.Total != 1 || page.Items[0].Key != key {
		t.Fatalf("tag generation invalidation: %+v %v", page, err)
	}
	tags, err := c.TitleTags(ctx, key)
	if err != nil || len(tags) != 2 {
		t.Fatalf("tags %v %v", tags, err)
	}
	if err := c.SetTitleTags(ctx, core.MovieKey(999), []string{"tag"}); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown title: %v", err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_keywords(key,keyword) VALUES(?,'anime')`, int64(key)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.db.ExecContext(ctx, `INSERT INTO catalog_genres(key,genre) VALUES(?,'Kids')`, int64(key)); err != nil {
		t.Fatal(err)
	}
	// Kids must combine with the selected genre, rather than widening its OR list.
	for _, tt := range []struct {
		filter core.Filter
		total  int
	}{
		{core.Filter{Anime: true}, 1}, {core.Filter{Kids: true}, 1},
		{core.Filter{Kids: true, Genres: []string{"Thriller"}}, 0},
	} {
		tt.filter.Type = core.TypeMovie
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: tt.filter, Limit: 10})
		if err != nil || page.Total != tt.total {
			t.Fatalf("flag %+v: %+v %v", tt.filter, page, err)
		}
	}
}

func TestTitleTagsBatch(t *testing.T) {
	c := largeCatalogue(t, 4)
	ctx := context.Background()
	k1 := core.MovieKey(1)
	k2 := core.MovieKey(2)
	k3 := core.MovieKey(3)
	if err := c.SetTitleTags(ctx, k1, []string{"zeta", "alpha"}); err != nil {
		t.Fatal(err)
	}
	if err := c.SetTitleTags(ctx, k3, []string{"beta"}); err != nil {
		t.Fatal(err)
	}
	empty, err := c.TitleTagsBatch(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty batch: %v %v", empty, err)
	}
	got, err := c.TitleTagsBatch(ctx, []core.RatingKey{k1, k2, k3})
	if err != nil {
		t.Fatal(err)
	}
	if len(got[k1]) != 2 || got[k1][0] != "alpha" || got[k1][1] != "zeta" {
		t.Fatalf("k1 tags = %v, want [alpha zeta]", got[k1])
	}
	if len(got[k2]) != 0 {
		t.Fatalf("k2 tags = %v, want empty", got[k2])
	}
	if len(got[k3]) != 1 || got[k3][0] != "beta" {
		t.Fatalf("k3 tags = %v, want [beta]", got[k3])
	}
}
