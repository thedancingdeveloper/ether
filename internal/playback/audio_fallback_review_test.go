package playback

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
)

type reviewAudioIndexer struct {
	releases *[]core.Release
}

func (i reviewAudioIndexer) Name() string { return "review" }
func (i reviewAudioIndexer) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	return slices.Clone(*i.releases), nil
}
func (i reviewAudioIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	return []byte("nzb-" + r.ID), nil
}

type reviewAudioHealth struct{}

func (reviewAudioHealth) Check(context.Context, []byte) (bool, error) { return true, nil }

func TestAudioFallbackPreparedReplayRefreshesCandidatePool(t *testing.T) {
	t.Run("expired indexer pool", func(t *testing.T) { testPreparedReplayRefreshesCandidatePool(t, false) })
	t.Run("new feed release", func(t *testing.T) { testPreparedReplayRefreshesCandidatePool(t, true) })
}

func testPreparedReplayRefreshesCandidatePool(t *testing.T, fromFeed bool) {
	t.Helper()
	h, _ := fallbackFixture(t, true)
	h.engine.releases["late"].AudioLanguages = []string{"fra"}
	var releases []core.Release
	for _, id := range []string{"a", "b"} {
		name := "The.Signal.1999.ENGLISH.1080p.BluRay.x264-" + id
		releases = append(releases, core.Release{ID: id, Name: name, Size: 400 << 20, Info: releaseparse.Parse(name)})
	}
	h.cfg.Resolver.SearchCacheTTL = config.Duration(time.Minute)
	var feed []core.Release
	r := resolver.New(reviewAudioIndexer{releases: &releases}, reviewAudioHealth{}, nil, h.cfg, resolver.Options{
		Now: h.clock.Now,
		Discovered: func(context.Context, *core.Title) []core.Release {
			return slices.Clone(feed)
		},
	})
	t.Cleanup(func() { _ = r.Close() })
	h.m.deps.Resolver = r
	if _, err := r.Resolve(t.Context(), core.ResolveRequest{Title: h.catalog.titles[movieKey], Client: defaultCaps("language-search")}); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(30 * time.Second)
	playFallback(t, h, "fr")
	if cachedFallbacks(h.m) != 1 {
		t.Fatalf("expected real resolver to allow a verdict, got %d", cachedFallbacks(h.m))
	}
	name := "The.Signal.1999.FRENCH.1080p.BluRay.x264-FEED"
	late := core.Release{ID: "late", Name: name, Size: 400 << 20, Info: releaseparse.Parse(name)}
	if fromFeed {
		feed = []core.Release{late}
	} else {
		releases = append(releases, late)
		h.clock.Advance(31 * time.Second)
	}
	play := func() string {
		t.Helper()
		ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), &core.User{ID: 2, AudioLanguages: []string{"fr"}}, movieKey, defaultCaps("language-search"), "", false)
		if err != nil {
			t.Fatal(err)
		}
		h.m.Stop(ps.ID)
		return ps.Resolution.Release.ID
	}
	if got := play(); got != "late" {
		t.Fatalf("prepared replay with cached verdict = %s, want late", got)
	}
}
