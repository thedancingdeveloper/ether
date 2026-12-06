package resolver

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
)

type fakeValidated struct {
	rows     map[string]aiolib.ValidatedRelease // profile -> ready row
	nzb      []byte
	loadErr  error
	lookups  int
	decayed  []string
	decayErr error
}

func (f *fakeValidated) ReadyRelease(_ context.Context, key int64, season, episode int, profile string) (aiolib.ValidatedRelease, error) {
	f.lookups++
	v, ok := f.rows[profile]
	if !ok || v.CatalogKey != key || v.Season != season || v.Episode != episode || v.Status != aiolib.ReleaseReady {
		return aiolib.ValidatedRelease{}, aiolib.ErrNotFound
	}
	return v, nil
}
func (f *fakeValidated) LoadNZB(context.Context, string) ([]byte, error) { return f.nzb, f.loadErr }
func (f *fakeValidated) DecayRelease(_ context.Context, id, _, _ string) (bool, error) {
	f.decayed = append(f.decayed, id)
	return true, f.decayErr
}

func readyRow() aiolib.ValidatedRelease {
	return aiolib.ValidatedRelease{
		CatalogKey: int64(matrixTitle().Key), ReleaseID: "stored", ReleaseTitle: "The.Signal.1999.1080p", Indexer: "fake",
		QualityProfile: "1080p", SizeBytes: 5 << 30, NZBBlobKey: "k", Status: aiolib.ReleaseReady,
	}
}

func TestValidatedFastPathHitSkipsSearchAndHealth(t *testing.T) {
	idx := &fakeIndexer{releases: movieReleases()}
	var checks atomic.Int64
	svc := New(idx, fakeHealth{checks: &checks}, nil, testCfg(), Options{})
	lib := &fakeValidated{rows: map[string]aiolib.ValidatedRelease{"1080p": readyRow()}, nzb: []byte("stored-nzb")}
	svc.SetValidatedLibrary(lib)

	res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	if err != nil || res.Release.ID != "stored" || string(res.NZB) != "stored-nzb" || !res.HealthVerified {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if n := idx.searches.Load(); n != 0 {
		t.Fatalf("indexer searches = %d, want 0", n)
	}
	if n := checks.Load(); n != 0 {
		t.Fatalf("health checks = %d, want 0", n)
	}
}

func TestValidatedFastPathFallsBack(t *testing.T) {
	decayedRow := readyRow()
	decayedRow.Status = aiolib.ReleaseDecayed
	cases := map[string]*fakeValidated{
		"absent":         {rows: map[string]aiolib.ValidatedRelease{}, nzb: []byte("x")},
		"decayed":        {rows: map[string]aiolib.ValidatedRelease{"1080p": decayedRow}, nzb: []byte("x")},
		"other profile":  {rows: map[string]aiolib.ValidatedRelease{"4K": readyRow()}, nzb: []byte("x")},
		"nzb unreadable": {rows: map[string]aiolib.ValidatedRelease{"1080p": readyRow()}, loadErr: errors.New("gone")},
	}
	for name, lib := range cases {
		t.Run(name, func(t *testing.T) {
			idx := &fakeIndexer{releases: movieReleases()}
			svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
			svc.SetValidatedLibrary(lib)
			res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
			if err != nil || res.Release.ID != "hd" {
				t.Fatalf("want normal resolve to hd, res=%+v err=%v", res, err)
			}
			if idx.searches.Load() == 0 {
				t.Fatal("fallback did not search")
			}
		})
	}
}

func TestValidatedFastPathSkippedForFailoverAndChoice(t *testing.T) {
	for name, req := range map[string]core.ResolveRequest{
		"exclude": {Exclude: []string{"x"}},
		"prefer":  {Prefer: "hd"},
	} {
		t.Run(name, func(t *testing.T) {
			idx := &fakeIndexer{releases: movieReleases()}
			svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
			lib := &fakeValidated{rows: map[string]aiolib.ValidatedRelease{"1080p": readyRow()}, nzb: []byte("x")}
			svc.SetValidatedLibrary(lib)
			req.Title, req.Client = matrixTitle(), webCaps()
			res, err := svc.Resolve(context.Background(), req)
			if err != nil || res.Release.ID == "stored" {
				t.Fatalf("fast path used: res=%+v err=%v", res, err)
			}
			if lib.lookups != 0 {
				t.Fatalf("library consulted %d times", lib.lookups)
			}
		})
	}
}

func TestValidatedFastPathSkipsBlocklistedRelease(t *testing.T) {
	idx := &fakeIndexer{releases: movieReleases()}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	lib := &fakeValidated{rows: map[string]aiolib.ValidatedRelease{"1080p": readyRow()}, nzb: []byte("x")}
	svc.SetValidatedLibrary(lib)
	svc.mu.Lock()
	svc.bad["stored"] = badMark{reason: "test", at: svc.now()}
	svc.mu.Unlock()
	res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	if err != nil || res.Release.ID == "stored" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
}

func TestMarkBadDecaysValidatedRelease(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	lib := &fakeValidated{}
	svc.SetValidatedLibrary(lib)
	if err := svc.MarkBad(context.Background(), "stored", "missing articles"); err != nil {
		t.Fatal(err)
	}
	if len(lib.decayed) != 1 || lib.decayed[0] != "stored" {
		t.Fatalf("decayed = %v", lib.decayed)
	}
}

func TestMarkBadWithoutLibraryIsUnchanged(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	if err := svc.MarkBad(context.Background(), "stored", "x"); err != nil {
		t.Fatal(err)
	}
}

// autoDecision is the broker's negotiation for an ordinary (Auto) playback.
func autoDecision() core.SourceDecision {
	return core.SourceDecision{
		Options: core.DecideOptions{DirectPlay: true, DirectStream: true},
		Decide: func(core.MediaInfo, *core.Resolution) core.Decision {
			return core.Decision{Kind: core.DecisionDirectPlay}
		},
	}
}

// An auto play under a broker decision still ranks and admits through the full
// resolve, but a candidate aiolib already validated skips the live sample.
func TestAutoValidatedReleaseSkipsLiveHealth(t *testing.T) {
	idx := &fakeIndexer{releases: []core.Release{rel("stored", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000)}}
	var checks atomic.Int64
	// The live check would reject the stored release (its NZB contains "stored").
	svc := New(idx, fakeHealth{checks: &checks, unhealthy: map[string]bool{"stored": true}}, nil, testCfg(), Options{})
	lib := &fakeValidated{rows: map[string]aiolib.ValidatedRelease{"1080p": readyRow()}, nzb: []byte("stored-nzb")}
	svc.SetValidatedLibrary(lib)
	ctx := core.WithSourceDecision(context.Background(), autoDecision())
	for i := range 2 {
		res, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
		if err != nil || res.Release.ID != "stored" || !res.HealthVerified {
			t.Fatalf("play %d: res=%+v err=%v", i, res, err)
		}
	}
	if n := checks.Load(); n != 0 {
		t.Fatalf("live health checks = %d, want 0", n)
	}
}

// A candidate the library does not hold as ready still gets the live sample.
func TestAutoNonValidatedCandidateKeepsLiveHealth(t *testing.T) {
	idx := &fakeIndexer{releases: []core.Release{movieReleases()[1]}}
	var checks atomic.Int64
	svc := New(idx, fakeHealth{checks: &checks}, nil, testCfg(), Options{})
	lib := &fakeValidated{rows: map[string]aiolib.ValidatedRelease{"1080p": readyRow()}, nzb: []byte("stored-nzb")}
	svc.SetValidatedLibrary(lib)
	ctx := core.WithSourceDecision(context.Background(), autoDecision())
	res, err := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	if err != nil || res.Release.ID != "hd" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if n := checks.Load(); n == 0 {
		t.Fatal("non-validated candidate skipped the live health check")
	}
}

// A validated release whose stored NZB cannot be read is not trusted: it takes
// the normal live check, which here rejects it.
func TestAutoValidatedReleaseUnreadableNZBKeepsLiveHealth(t *testing.T) {
	idx := &fakeIndexer{releases: []core.Release{rel("stored", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-GRP", 8000)}}
	var checks atomic.Int64
	svc := New(idx, fakeHealth{checks: &checks, unhealthy: map[string]bool{"stored": true}}, nil, testCfg(), Options{})
	lib := &fakeValidated{rows: map[string]aiolib.ValidatedRelease{"1080p": readyRow()}, nzb: []byte("x"), loadErr: errors.New("gone")}
	svc.SetValidatedLibrary(lib)
	ctx := core.WithSourceDecision(context.Background(), autoDecision())
	res, _ := svc.Resolve(ctx, core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	if res != nil && res.Release.ID == "stored" {
		t.Fatalf("served an unhealthy release with an unreadable stored NZB: %+v", res)
	}
	if n := checks.Load(); n == 0 {
		t.Fatal("unreadable stored NZB skipped the live health check")
	}
}
