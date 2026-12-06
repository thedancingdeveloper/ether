package resolver

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
)

// fakeValidatedByID adds the exact-release lookup the WebDAV /ready pin uses.
type fakeValidatedByID struct {
	fakeValidated
	byID      map[string]aiolib.ValidatedRelease
	idLookups int
}

func (f *fakeValidatedByID) ReadyReleaseByID(_ context.Context, id string) (aiolib.ValidatedRelease, error) {
	f.idLookups++
	v, ok := f.byID[id]
	if !ok || v.Status != aiolib.ReleaseReady {
		return aiolib.ValidatedRelease{}, aiolib.ErrNotFound
	}
	return v, nil
}

// pinnedRow is a ready release in another profile than the slot's fast-path
// pick: the /ready tree lists it, so playing it must not substitute "stored".
func pinnedRow() aiolib.ValidatedRelease {
	v := readyRow()
	v.ReleaseID, v.QualityProfile, v.SizeBytes, v.NZBBlobKey = "pinned", "", 3<<30, "pk"
	return v
}

func pinnedReq(id string) core.ResolveRequest {
	caps := webCaps()
	caps.PinnedReadyRelease = id
	return core.ResolveRequest{Title: matrixTitle(), Client: caps, Prefer: id, PreferredOnly: true}
}

func TestPinnedReadyReleaseServedByIDWithoutSearch(t *testing.T) {
	idx := &fakeIndexer{releases: movieReleases()}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	lib := &fakeValidatedByID{
		fakeValidated: fakeValidated{rows: map[string]aiolib.ValidatedRelease{"1080p": readyRow()}, nzb: []byte("pinned-nzb")},
		byID:          map[string]aiolib.ValidatedRelease{"pinned": pinnedRow(), "stored": readyRow()},
	}
	svc.SetValidatedLibrary(lib)
	res, err := svc.Resolve(context.Background(), pinnedReq("pinned"))
	if err != nil || res.Release.ID != "pinned" || res.Release.Size != 3<<30 || string(res.NZB) != "pinned-nzb" || !res.HealthVerified {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if n := idx.searches.Load(); n != 0 {
		t.Fatalf("indexer searches = %d, want 0", n)
	}
	if lib.lookups != 0 {
		t.Fatalf("slot lookups = %d, want 0 (pinned id only)", lib.lookups)
	}
}

func TestPinnedReadyReleaseFallsBackWhenNotServable(t *testing.T) {
	otherTitle := pinnedRow()
	otherTitle.CatalogKey++
	otherEpisode := pinnedRow()
	otherEpisode.Episode = 3
	decayed := pinnedRow()
	decayed.Status = aiolib.ReleaseDecayed
	for name, row := range map[string]*aiolib.ValidatedRelease{
		"absent":        nil,
		"decayed":       &decayed,
		"other title":   &otherTitle,
		"other episode": &otherEpisode,
	} {
		t.Run(name, func(t *testing.T) {
			idx := &fakeIndexer{releases: movieReleases()}
			svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
			lib := &fakeValidatedByID{fakeValidated: fakeValidated{nzb: []byte("x")}, byID: map[string]aiolib.ValidatedRelease{}}
			if row != nil {
				lib.byID["pinned"] = *row
			}
			svc.SetValidatedLibrary(lib)
			res, _ := svc.Resolve(context.Background(), pinnedReq("pinned"))
			if res != nil && string(res.NZB) == "x" {
				t.Fatalf("served an unservable pin: %+v", res)
			}
			if lib.idLookups != 1 {
				t.Fatalf("id lookups = %d", lib.idLookups)
			}
		})
	}
}

// An exact pick without the pin keeps its old behaviour: the validated
// library is not consulted at all.
func TestExactPreferWithoutPinSkipsValidatedLibrary(t *testing.T) {
	idx := &fakeIndexer{releases: movieReleases()}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	lib := &fakeValidatedByID{fakeValidated: fakeValidated{nzb: []byte("x")}, byID: map[string]aiolib.ValidatedRelease{"hd": pinnedRow()}}
	svc.SetValidatedLibrary(lib)
	res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), Prefer: "hd", PreferredOnly: true})
	if err != nil || res.Release.ID != "hd" || string(res.NZB) == "x" {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if lib.idLookups != 0 || lib.lookups != 0 {
		t.Fatalf("library consulted: id=%d slot=%d", lib.idLookups, lib.lookups)
	}
}

// A playback request always carries its output negotiation (a source decision
// from the broker). A pinned ready release must still be served from its
// stored NZB, with no live health check, under that negotiation.
func TestPinnedReadyReleaseSkipsHealthUnderSourceDecision(t *testing.T) {
	idx := &fakeIndexer{releases: movieReleases()}
	var checks atomic.Int64
	// The live check would reject the stored payload (its NZB contains "stored").
	svc := New(idx, fakeHealth{checks: &checks, unhealthy: map[string]bool{"stored": true}}, nil, testCfg(), Options{})
	lib := &fakeValidatedByID{
		fakeValidated: fakeValidated{nzb: []byte("stored-nzb")},
		byID:          map[string]aiolib.ValidatedRelease{"stored": readyRow()},
	}
	svc.SetValidatedLibrary(lib)
	ctx := core.WithSourceDecision(context.Background(), core.SourceDecision{
		Options: core.DecideOptions{DirectPlay: true, DirectStream: true},
		Decide: func(core.MediaInfo, *core.Resolution) core.Decision {
			return core.Decision{Kind: core.DecisionDirectPlay}
		},
	})
	res, err := svc.Resolve(ctx, pinnedReq("stored"))
	if err != nil || res.Release.ID != "stored" || string(res.NZB) != "stored-nzb" || !res.HealthVerified {
		t.Fatalf("res=%+v err=%v", res, err)
	}
	if n := checks.Load(); n != 0 {
		t.Fatalf("health checks = %d, want 0", n)
	}
	if n := idx.searches.Load(); n != 0 {
		t.Fatalf("indexer searches = %d, want 0", n)
	}
}

// An unreadable stored NZB still falls back instead of serving the pin.
func TestPinnedReadyReleaseFallsBackWhenNZBUnreadableUnderSourceDecision(t *testing.T) {
	idx := &fakeIndexer{releases: movieReleases()}
	svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
	lib := &fakeValidatedByID{
		fakeValidated: fakeValidated{nzb: []byte("x"), loadErr: errors.New("gone")},
		byID:          map[string]aiolib.ValidatedRelease{"stored": readyRow()},
	}
	svc.SetValidatedLibrary(lib)
	ctx := core.WithSourceDecision(context.Background(), core.SourceDecision{
		Options: core.DecideOptions{DirectPlay: true},
		Decide: func(core.MediaInfo, *core.Resolution) core.Decision {
			return core.Decision{Kind: core.DecisionDirectPlay}
		},
	})
	res, _ := svc.Resolve(ctx, pinnedReq("stored"))
	if res != nil && string(res.NZB) == "x" {
		t.Fatalf("served an unreadable pinned NZB: %+v", res)
	}
}
