package resolver

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ownFileIndexer adds a switchable open failure for the local file.
type ownFileIndexer struct {
	nativeLocalTestIndexer
	broken bool
}

func (i *ownFileIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	if i.broken && localVersionRelease(r) {
		return nil, errors.New("the file cannot be read")
	}
	return i.nativeLocalTestIndexer.FetchNZB(ctx, r)
}

func ownFileFixture(t *testing.T) (*Service, *ownFileIndexer) {
	t.Helper()
	local := withParsed(rel("local:deadbeef", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP.mkv", 4000))
	local.Protocol = "direct"
	local.GUID = "local-file:42"
	local.TitleIDs = matrixTitle().IDs
	local.TitleIDsEchoed = true
	remote := withParsed(rel("remote:1", "The.Signal.1999.1080p.WEB-DL.AAC2.0.H264-GRP", 4500))
	remote.TitleIDs = matrixTitle().IDs
	remote.TitleIDsEchoed = true
	idx := &ownFileIndexer{nativeLocalTestIndexer: nativeLocalTestIndexer{localLib: 7, localRel: local, remote: remote}}
	cfg := testCfg()
	cfg.Resolver.LocalFilesOnly = true
	s := New(idx, fakeHealth{}, nil, cfg, Options{})
	t.Cleanup(func() { _ = s.Close() })
	return s, idx
}

func ownFileRequest() core.ResolveRequest {
	return core.ResolveRequest{Title: matrixTitle(), Client: webCaps(), User: &core.User{ID: 1, IsOwner: true}}
}

func playbackContext(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	t.Cleanup(cancel)
	return core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
}

func TestOwnFileMenusListNoOtherVersion(t *testing.T) {
	s, idx := ownFileFixture(t)
	// A warm search holds a fetched copy of the same title.
	s.storeSearchCache(s.cachedSearchRequest(matrixTitle()), []core.Release{idx.remote})
	req := ownFileRequest()

	check := func(name string, versions []core.ReleaseVariant, err error) {
		t.Helper()
		if err != nil || len(versions) == 0 {
			t.Fatalf("%s = %d versions, err=%v", name, len(versions), err)
		}
		for _, v := range versions {
			if v.Release.ID != idx.localRel.ID {
				t.Errorf("%s offers another version: id=%q release=%q", name, v.ID, v.Release.ID)
			}
		}
	}
	versions, err := s.Variants(t.Context(), req, core.MaxVariants)
	check("Variants", versions, err)
	versions, err = s.VersionSlots(t.Context(), req, core.MaxVariants, true)
	check("VersionSlots", versions, err)
	versions, err = s.VersionSlots(core.WithLocalResponse(t.Context()), req, core.MaxVariants, false)
	check("unlabelled VersionSlots", versions, err)
	versions, err = s.ReleaseChoices(t.Context(), req, false)
	check("ReleaseChoices", versions, err)

	req.Client.Protocol = "plex"
	versions, err = s.Variants(t.Context(), req, core.MaxVariants)
	check("Plex Variants", versions, err)
	versions, err = s.VersionSlots(core.WithLocalResponse(t.Context()), req, core.MaxVariants, true)
	check("Plex VersionSlots", versions, err)
}

func TestOwnFileOnDemandChoicePlaysTheLocalFile(t *testing.T) {
	s, idx := ownFileFixture(t)
	req := ownFileRequest()
	req.Prefer = core.MoreVersionsSelector
	res, err := s.Resolve(playbackContext(t), req)
	if err != nil || res.Release.ID != idx.localRel.ID {
		t.Fatalf("Resolve = %+v, err=%v; want the local file", res, err)
	}
}

func TestOwnFileThatCannotOpenIsNotReplaced(t *testing.T) {
	for _, prefer := range []string{"", core.MoreVersionsSelector, "remote:1"} {
		s, idx := ownFileFixture(t)
		idx.broken = true
		req := ownFileRequest()
		req.Prefer = prefer
		res, err := s.Resolve(playbackContext(t), req)
		if res != nil && res.Release.ID != idx.localRel.ID {
			t.Errorf("Resolve(prefer=%q) switched to %q", prefer, res.Release.ID)
		}
		if res == nil && err == nil {
			t.Errorf("Resolve(prefer=%q) returned neither a source nor an error", prefer)
		}
		if res != nil && slices.ContainsFunc(res.Alternates, otherVersion) {
			t.Errorf("Resolve(prefer=%q) kept a fetched failover source", prefer)
		}
	}
}

func TestOwnFileBeatsAnOwnerPin(t *testing.T) {
	s, idx := ownFileFixture(t)
	s.con.pins[matrixTitle().Key] = Pin{TitleKey: matrixTitle().Key, Release: idx.remote}
	req := ownFileRequest()
	res, err := s.Resolve(playbackContext(t), req)
	if err != nil || res.Release.ID != idx.localRel.ID {
		t.Fatalf("Resolve = %+v, err=%v; want the local file", res, err)
	}
	versions, err := s.Variants(t.Context(), req, core.MaxVariants)
	if err != nil || len(versions) == 0 || slices.ContainsFunc(versions, func(v core.ReleaseVariant) bool { return otherVersion(v.Release) }) {
		t.Fatalf("Variants = %+v, err=%v; want only the local file", versions, err)
	}
}

func TestOwnFileDoesNotRestrictAViewerWithoutTheLibrary(t *testing.T) {
	s, idx := ownFileFixture(t)
	req := ownFileRequest()
	req.User = &core.User{ID: 2, AllowedLibraries: []core.LibraryID{1}}
	res, err := s.Resolve(playbackContext(t), req)
	if err != nil || res.Release.ID != idx.remote.ID {
		t.Fatalf("Resolve = %+v, err=%v; want the fetched release", res, err)
	}
}

// Off, the default, keeps the streaming choice beside a local file.
func TestLocalFilesOnlyOffKeepsTheStreamingChoice(t *testing.T) {
	s, idx := ownFileFixture(t)
	s.rcfg.LocalFilesOnly = false
	s.storeSearchCache(s.cachedSearchRequest(matrixTitle()), []core.Release{idx.remote})
	versions, err := s.Variants(t.Context(), ownFileRequest(), core.MaxVariants)
	if err != nil || !slices.ContainsFunc(versions, func(v core.ReleaseVariant) bool { return otherVersion(v.Release) }) {
		t.Fatalf("Variants = %+v, err=%v; want a streaming choice", versions, err)
	}
}

// Menus and reads that do not go through the menu projection apply the same
// limit.
func TestOwnFileReadsOutsideTheMenuNameNoOtherVersion(t *testing.T) {
	svc, idx := ownFileFixture(t)
	local := idx.localRel
	ctx := t.Context()
	req := ownFileRequest()
	if files := svc.OwnFiles(ctx, req); len(files) != 1 || files[0].ID != local.ID {
		t.Fatalf("own files = %+v", files)
	}
	other := idx.remote
	if !svc.passedOver(ctx, req, other) || svc.passedOver(ctx, req, local) {
		t.Fatal("the limit does not separate the local file from another source")
	}
	svc.con.pins[req.Title.Key] = Pin{TitleKey: req.Title.Key, Release: other}
	if id := svc.PinnedReleaseID(req); id != "" {
		t.Fatalf("pinned %s", id)
	}
	svc.con.pins[req.Title.Key] = Pin{TitleKey: req.Title.Key, Release: other, Fallback: true}
	if id, ok := svc.PreferredRelease(req); ok {
		t.Fatalf("preferred %s", id)
	}
	for _, v := range svc.TitlePageCopies(ctx, req, false) {
		if v.Release.ID != local.ID {
			t.Fatalf("title page lists %s", v.Release.ID)
		}
	}
}
