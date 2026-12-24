package playback

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const ownID = "local:1"

var ownRelease = core.Release{ID: ownID, GUID: "local-file:1", Protocol: "direct", Name: "local.mkv", Size: 10000}

// ownFileResolver limits the title to its local file, as the resolver does.
type ownFileResolver struct {
	*fakeResolver
	files []core.Release
}

func (r ownFileResolver) OwnFiles(context.Context, core.ResolveRequest) []core.Release {
	return r.files
}

func (r ownFileResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	if len(r.files) > 0 {
		req.Exclude = append(slices.Clone(req.Exclude), "old")
	}
	return r.fakeResolver.Resolve(ctx, req)
}

// ownFileHarness has a remembered streamed release from before the title was
// limited to its local file. restricted false leaves the title unlimited.
func ownFileHarness(t *testing.T, restricted bool) *harness {
	t.Helper()
	h := newHarness(t, []*fakeRelease{mkv(ownID, 10000, time.Minute), mkv("old", 20000, time.Minute)}, nil,
		func(h *harness, _ *Options) {
			h.resolver.candidates = []core.Release{ownRelease, {ID: "old", Name: "Release.old"}}
			r := ownFileResolver{fakeResolver: h.resolver}
			if restricted {
				r.files = []core.Release{ownRelease}
			}
			h.testResolver = r
		})
	old := &core.Resolution{Title: movieKey, Release: core.Release{ID: "old", Name: "Release.old"}, NZB: []byte("nzb-old")}
	if err := h.m.Remember(t.Context(), owner, movieKey, defaultCaps("c1"), old); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestUnlimitedTitleReusesTheRememberedRelease(t *testing.T) {
	h := ownFileHarness(t, false)
	h.state.set(owner.ID, movieKey, 20*time.Second)
	ps := h.prepare(owner, movieKey, "c1")
	if ps.Resolution.Release.ID != "old" {
		t.Fatalf("release = %s, want the remembered one", ps.Resolution.Release.ID)
	}
}

func TestOwnFileIgnoresTheRememberedRelease(t *testing.T) {
	for name, offset := range map[string]time.Duration{"in progress": 20 * time.Second, "from the start": 0} {
		t.Run(name, func(t *testing.T) {
			h := ownFileHarness(t, true)
			h.state.set(owner.ID, movieKey, offset)
			ps := h.prepare(owner, movieKey, "c1")
			if ps.Resolution.Release.ID != ownID || slices.Contains(h.engine.opens, "old") {
				t.Fatalf("release = %s, opens = %v", ps.Resolution.Release.ID, h.engine.opens)
			}
		})
	}
}

func TestOwnFileThatFailsToOpenIsNotReplacedByTheRememberedRelease(t *testing.T) {
	for name, offset := range map[string]time.Duration{"in progress": 20 * time.Second, "from the start": 0} {
		t.Run(name, func(t *testing.T) {
			h := ownFileHarness(t, true)
			h.state.set(owner.ID, movieKey, offset)
			h.engine.releases[ownID].OpenErr = errors.New("disk unavailable")
			ps, err := h.m.Prepare(t.Context(), owner, movieKey, defaultCaps("c1"))
			if err == nil {
				t.Fatalf("prepared %s, want the open failure", ps.Resolution.Release.ID)
			}
			if slices.Contains(h.engine.opens, "old") {
				t.Fatalf("opens = %v", h.engine.opens)
			}
		})
	}
}

func TestOwnFileReplacesAnExplicitChoiceOfAnotherSource(t *testing.T) {
	for _, prefer := range []string{"old", core.MoreVersionsSelector} {
		for _, exact := range []bool{true, false} {
			h := ownFileHarness(t, true)
			ps, err := h.m.PrepareSurface(t.Context(), owner, movieKey, defaultCaps("c1"), prefer, exact)
			if err != nil {
				t.Fatalf("prefer %q exact %v: %v", prefer, exact, err)
			}
			if ps.Resolution.Release.ID != ownID || slices.Contains(h.engine.opens, "old") {
				t.Fatalf("prefer %q exact %v: release = %s, opens = %v", prefer, exact, ps.Resolution.Release.ID, h.engine.opens)
			}
		}
	}
}

func TestOwnFileSourceKeepsNoOtherFallback(t *testing.T) {
	h := ownFileHarness(t, true)
	s := &session{title: h.catalog.titles[movieKey], user: *owner, caps: defaultCaps("c1")}
	other := core.Release{ID: "old"}
	got := h.m.ownSource(t.Context(), s, &core.Resolution{Release: ownRelease, Alternates: []core.Release{other}})
	if got == nil || len(got.Alternates) != 0 {
		t.Fatalf("source = %+v", got)
	}
	if got := h.m.ownSource(t.Context(), s, &core.Resolution{Release: other}); got != nil {
		t.Fatalf("kept %s", got.Release.ID)
	}
}
