package playback

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestAudioFallbackCache(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := &Manager{
		now: func() time.Time { return now },
	}

	const (
		key       = core.RatingKey(1000000001595223)
		profile   = "4K|abc"
		releaseID = "3bf71c733706ef88413a18bcd9e33b2bdbcd3598"
	)
	scope := audioFallbackScope{langs: "fr,de", revision: "rev-1", eligibility: "caps-1"}

	if m.audioFallbackCached(key, profile, scope, releaseID) {
		t.Fatal("expected cache miss before rememberAudioFallback")
	}

	m.rememberAudioFallback(key, profile, scope, releaseID)

	if !m.audioFallbackCached(key, profile, scope, releaseID) {
		t.Fatal("expected cache hit for matching key")
	}
	with := func(f func(*audioFallbackScope)) audioFallbackScope { sc := scope; f(&sc); return sc }
	for name, hit := range map[string]bool{
		"release":     m.audioFallbackCached(key, profile, scope, "other-release"),
		"profile":     m.audioFallbackCached(key, "1080p|def", scope, releaseID),
		"language":    m.audioFallbackCached(key, profile, with(func(s *audioFallbackScope) { s.langs = "fr" }), releaseID),
		"revision":    m.audioFallbackCached(key, profile, with(func(s *audioFallbackScope) { s.revision = "rev-2" }), releaseID),
		"eligibility": m.audioFallbackCached(key, profile, with(func(s *audioFallbackScope) { s.eligibility = "caps-2" }), releaseID),
		"title":       m.audioFallbackCached(key+1, profile, scope, releaseID),
	} {
		if hit {
			t.Fatalf("expected cache miss for different %s", name)
		}
	}
	for name, sc := range map[string]audioFallbackScope{
		"revision":    with(func(s *audioFallbackScope) { s.revision = "" }),
		"eligibility": with(func(s *audioFallbackScope) { s.eligibility = "" }),
	} {
		m.rememberAudioFallback(key, profile, sc, releaseID)
		if m.audioFallbackCached(key, profile, sc, releaseID) {
			t.Fatalf("a verdict without a %s must not be cached", name)
		}
	}

	// Expire after audioFallbackTTL.
	now = now.Add(audioFallbackTTL + time.Second)
	if m.audioFallbackCached(key, profile, scope, releaseID) {
		t.Fatal("expected cache miss after TTL expiry")
	}
}

func TestAudioFallbackCacheStaysBounded(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := &Manager{now: func() time.Time { return now }}
	scope := audioFallbackScope{langs: "fr", revision: "rev", eligibility: "caps"}
	for i := range audioFallbackMaxLen + 10 {
		m.rememberAudioFallback(core.RatingKey(i+1), "p", scope, "rel")
		if n := len(m.audioFallbacks); n > audioFallbackMaxLen {
			t.Fatalf("cache grew to %d entries, want at most %d", n, audioFallbackMaxLen)
		}
	}
}

// revisionResolver adds the optional per-title candidate revision to the fake
// resolver: a digest of the candidate IDs, as the real resolver derives from
// its cached search.
type revisionResolver struct {
	*fakeResolver
	mu       sync.Mutex
	disabled bool
	// bumpOnExhaust publishes a new candidate set the moment a resolve
	// reports the candidates exhausted: a refresh landing mid-play.
	bumpOnExhaust bool
	bumped        bool
}

func (r *revisionResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	res, err := r.fakeResolver.Resolve(ctx, req)
	if err != nil && errors.Is(err, core.ErrNotAvailable) {
		r.mu.Lock()
		r.bumped = r.bumped || r.bumpOnExhaust
		r.mu.Unlock()
	}
	return res, err
}

func (r *revisionResolver) CandidateRevision(*core.Title) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.disabled {
		return "", false
	}
	r.fakeResolver.mu.Lock()
	defer r.fakeResolver.mu.Unlock()
	var ids []string
	for _, c := range r.fakeResolver.candidates {
		ids = append(ids, c.ID)
	}
	rev := strings.Join(ids, ",")
	if r.bumped {
		rev += "+refresh"
	}
	return rev, true
}

// fallbackFixture builds a title whose every candidate lacks the viewer's
// language, so playback exhausts them and falls back to the first.
func fallbackFixture(t *testing.T, withLate bool, opts ...harnessOpt) (*harness, *revisionResolver) {
	t.Helper()
	names := []string{"a", "b"}
	if withLate {
		names = append(names, "late")
	}
	var fakes []*fakeRelease
	for _, id := range names {
		fr := mkv(id, 10_000, time.Minute)
		fr.AudioLanguages = []string{"eng"}
		fakes = append(fakes, fr)
	}
	h := newHarness(t, fakes, names, opts...)
	h.catalog.titles[movieKey].Language = "en"
	var cands []core.Release
	for _, id := range names[:2] {
		name := fmt.Sprintf("[%s] The Signal 1999 [English].mkv", id)
		cands = append(cands, core.Release{ID: id, Name: name, Info: releaseparse.Parse(name)})
	}
	h.resolver.candidates = cands
	rr := &revisionResolver{fakeResolver: h.resolver}
	h.m.deps.Resolver = rr
	return h, rr
}

// countSearches counts releases rejected for audio. A cache hit accepts the
// fallback without rejecting it, so it adds none.
func countSearches(h *harness) *atomic.Int32 {
	var n atomic.Int32
	h.m.deps.Timeline = func(ev TimelineEvent) {
		if ev.Kind == "candidate" && strings.HasPrefix(ev.Message, "Skipped candidate") {
			n.Add(1)
		}
	}
	return &n
}

func playFallback(t *testing.T, h *harness, langs ...string) string {
	t.Helper()
	viewer := &core.User{ID: 2, AudioLanguages: langs}
	ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), viewer, movieKey, defaultCaps("language-search"), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if ps.AudioFallback == nil {
		t.Fatalf("played %s without the audio fallback", ps.Resolution.Release.ID)
	}
	id := ps.Resolution.Release.ID
	h.m.Stop(ps.ID)
	return id
}

func cachedFallbacks(m *Manager) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.audioFallbacks)
}

func TestAudioFallbackRepeatedPlayHitsCache(t *testing.T) {
	h, _ := fallbackFixture(t, false)
	searches := countSearches(h)
	if got := playFallback(t, h, "fr"); got != "a" {
		t.Fatalf("first play selected %s, want a", got)
	}
	if n := cachedFallbacks(h.m); n != 1 {
		t.Fatalf("first play cached %d verdicts, want 1", n)
	}
	first := searches.Load()
	if first == 0 {
		t.Fatal("first play rejected nothing; the fixture did not exercise the search")
	}
	if got := playFallback(t, h, "fr"); got != "a" {
		t.Fatalf("replay selected %s, want a", got)
	}
	if again := searches.Load() - first; again != 0 {
		t.Fatalf("replay searched %d releases, want 0 (cache hit)", again)
	}
	if n := cachedFallbacks(h.m); n != 1 {
		t.Fatalf("replay left %d verdicts, want the same 1", n)
	}
}

func TestAudioFallbackInvalidatedByNewMatchingRelease(t *testing.T) {
	h, rr := fallbackFixture(t, true)
	searches := countSearches(h)
	playFallback(t, h, "fr")
	if n := cachedFallbacks(h.m); n != 1 {
		t.Fatalf("cached %d verdicts, want 1", n)
	}
	// A new release appears in the title's candidate set after the first play.
	name := "[late] The Signal 1999 [French].mkv"
	rr.fakeResolver.mu.Lock()
	rr.fakeResolver.candidates = append(rr.fakeResolver.candidates, core.Release{ID: "late", Name: name, Info: releaseparse.Parse(name)})
	rr.fakeResolver.mu.Unlock()
	before := searches.Load()
	playFallback(t, h, "fr")
	if again := searches.Load() - before; again == 0 {
		t.Fatal("replay after a new candidate reused the cached verdict")
	}
	if n := cachedFallbacks(h.m); n != 2 {
		t.Fatalf("cached %d verdicts, want the old and the new candidate set", n)
	}
}

func TestAudioFallbackInvalidatedByAddedPreferredLanguage(t *testing.T) {
	h, _ := fallbackFixture(t, false)
	searches := countSearches(h)
	playFallback(t, h, "fr")
	before := searches.Load()
	// French stays first; adding a second preference must search again.
	playFallback(t, h, "fr", "de")
	if again := searches.Load() - before; again == 0 {
		t.Fatal("replay with a second language reused the cached verdict")
	}
	if n := cachedFallbacks(h.m); n != 2 {
		t.Fatalf("cached %d verdicts, want one per language list", n)
	}
}

func TestAudioFallbackNotCachedWithoutCandidateRevision(t *testing.T) {
	h, rr := fallbackFixture(t, false)
	rr.disabled = true
	playFallback(t, h, "fr")
	if n := cachedFallbacks(h.m); n != 0 {
		t.Fatalf("cached %d verdicts without a candidate revision", n)
	}
}

func TestAudioFallbackNotCachedWhenSearchIncomplete(t *testing.T) {
	t.Run("transient open error", func(t *testing.T) {
		h, _ := fallbackFixture(t, false)
		h.engine.releases["b"].OpenErr = errors.New("connection reset by peer")
		playFallback(t, h, "fr")
		if n := cachedFallbacks(h.m); n != 0 {
			t.Fatalf("cached %d verdicts after a transient open error", n)
		}
	})
	t.Run("attempt budget", func(t *testing.T) {
		h, _ := fallbackFixture(t, false)
		h.m.opts.MaxAttempts = 1
		playFallback(t, h, "fr")
		if n := cachedFallbacks(h.m); n != 0 {
			t.Fatalf("cached %d verdicts after the attempt budget ended the search", n)
		}
	})
	t.Run("permanent open error still settles", func(t *testing.T) {
		h, _ := fallbackFixture(t, false)
		h.engine.releases["b"].OpenErr = core.ErrArticleMissing
		playFallback(t, h, "fr")
		if n := cachedFallbacks(h.m); n != 1 {
			t.Fatalf("cached %d verdicts, want 1: a missing-article release is a final answer", n)
		}
	})
}

func TestAudioFallbackNotCachedWhenCandidatesRefreshDuringPlay(t *testing.T) {
	h, rr := fallbackFixture(t, false)
	rr.bumpOnExhaust = true
	playFallback(t, h, "fr")
	if n := cachedFallbacks(h.m); n != 0 {
		t.Fatalf("cached %d verdicts stamped with a candidate set the search never saw", n)
	}
}

func TestAudioFallbackNotCachedAfterTransientAlternateFetchFailure(t *testing.T) {
	h, _ := fallbackFixture(t, false)
	h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
		if r.ID == "b" {
			return nil, errors.New("read tcp: connection reset by peer")
		}
		return []byte("nzb-" + r.ID), nil
	}
	playFallback(t, h, "fr")
	if n := cachedFallbacks(h.m); n != 0 {
		t.Fatalf("cached %d verdicts for a search that lost an alternate to a transient fetch failure", n)
	}
}

func TestAudioFallbackNotReusedByMoreCapableClient(t *testing.T) {
	h, _ := fallbackFixture(t, false)
	// One profile for every client, so only the client limits differ.
	profile := config.DefaultQuality().Profiles[0]
	h.m.deps.SelectProfile = func(core.ClientCaps, *core.User, string) core.QualityProfile { return profile }
	searches := countSearches(h)
	play := func(maxHeight int) {
		t.Helper()
		caps := defaultCaps("language-search")
		caps.MaxHeight = maxHeight
		ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), &core.User{ID: 2, AudioLanguages: []string{"fr"}}, movieKey, caps, "", false)
		if err != nil {
			t.Fatal(err)
		}
		h.m.Stop(ps.ID)
	}
	play(720)
	if n := cachedFallbacks(h.m); n != 1 {
		t.Fatalf("cached %d verdicts, want 1", n)
	}
	before := searches.Load()
	play(720)
	if searches.Load() != before {
		t.Fatal("the same client did not reuse its verdict")
	}
	play(2160)
	if searches.Load() == before {
		t.Fatal("a more capable client reused a stricter client's fallback")
	}
	if n := cachedFallbacks(h.m); n != 2 {
		t.Fatalf("cached %d verdicts, want one per client limit", n)
	}
}
