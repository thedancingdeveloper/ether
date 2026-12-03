package adapters

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/archive"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/plugins/clientlaunch"
)

func materializedKey(item core.ItemRef, release clientlaunch.ReleaseSpec) string {
	identity, _ := json.Marshal(release)
	sum := sha256.Sum256(append([]byte(item.String()+"\x00"), identity...))
	return fmt.Sprintf("client-release:%x", sum)
}

// CachedLaunchRelease looks up only the existing library blob. It performs
// no source search, grabs or upstream opens.
func (r *KindResolver) CachedLaunchRelease(library string, item core.ItemRef, release clientlaunch.ReleaseSpec) (blobcache.Ref, bool) {
	if r == nil || r.blobs == nil || library == "" || !release.Valid() {
		return "", false
	}
	ns := r.blobs.Namespace(library, blobcache.Quota{})
	return ns.LookupKey(materializedKey(item, release))
}

// MaterializeLaunchRelease acquires one selected release and admits its
// exact payload to the existing media pool. The client ticket establishes
// item visibility before calling this method.
func (r *KindResolver) MaterializeLaunchRelease(ctx context.Context, library string, itemRef core.ItemRef, release clientlaunch.ReleaseSpec) (blobcache.Ref, error) {
	if r == nil || r.blobs == nil || !release.Valid() || library == "" {
		return "", core.ErrNotAvailable
	}
	item, libID, err := r.items.GetByRef(ctx, itemRef)
	if err != nil {
		return "", err
	}
	lib, err := r.libs.Get(ctx, libID)
	if err != nil || lib.Key != library {
		return "", core.ErrNotFound
	}
	rec, err := r.items.GetKindByLibrary(ctx, libID)
	if err != nil {
		return "", err
	}
	if err := r.mgr.AllowLaunchRelease(ctx, rec.PluginID); err != nil {
		return "", err
	}
	deps := r.kindstreamDeps(ctx, rec, lib, item, nil, nil)
	if deps.Cache == nil {
		return "", core.ErrNotAvailable
	}
	maxFetch, maxMember := deps.CacheWriteLimits()
	if release.MaxBytes > maxFetch || release.MaxBytes > maxMember {
		return "", blobcache.ErrTooLarge
	}
	ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
	source := selectedLaunchRelease(release)
	return cacheSelectedLaunchRelease(ctx, deps.Cache, materializedKey(itemRef, release), release.MaxBytes, release.ZIPMemberExtension, func(ctx context.Context) (kindstream.ByteSource, error) {
		media, err := r.openSingleSource(ctx, rec, lib, item, nil, source, r.allowUncachedReleaseQueue(ctx), nil, nil)
		if err != nil {
			return nil, err
		}
		return &materializeSource{KindMedia: media}, nil
	})
}

func selectedLaunchRelease(release clientlaunch.ReleaseSpec) core.PlayableSource {
	infoHash := release.InfoHash
	if release.TorrentRef != "" {
		// Resolve indexer-owned metadata at the host. A bare hash alone
		// cannot carry the originating torrent's private-tracker policy.
		infoHash = ""
	}
	source := core.PlayableSource{
		Pattern: kindstream.PatternRelease, MIME: "application/octet-stream", MaxBytes: release.MaxBytes,
		Release: &core.ReleaseHint{
			NZBRef: release.NZBRef, TorrentRef: release.TorrentRef, InfoHash: infoHash,
			File: release.File, FileCount: release.FileCount,
		},
	}
	if release.Member != "" {
		if release.NZBRef != "" {
			source.Release.FileHint = release.Member
		} else {
			source.Container = &core.ContainerRef{Member: release.Member}
		}
	}
	return source
}

type materializeSource struct{ *frontend.KindMedia }

func (m *materializeSource) Size() int64  { return m.KindMedia.Size }
func (m *materializeSource) Name() string { return m.KindMedia.Name }
func (m *materializeSource) MIME() string { return m.KindMedia.MIME }

func cacheSelectedLaunchRelease(ctx context.Context, ns *blobcache.Namespace, key string, maxBytes int64, zipExt string, open func(context.Context) (kindstream.ByteSource, error)) (blobcache.Ref, error) {
	return ns.SingleFlightPut(ctx, key, func(ctx context.Context) (blobcache.Ref, error) {
		source, err := open(ctx)
		if err != nil {
			return "", err
		}
		defer source.Close()
		if size := source.Size(); size <= 0 || size > maxBytes {
			return "", blobcache.ErrTooLarge
		}
		size := source.Size()
		var payload io.Reader = io.NewSectionReader(source, 0, size)
		if zipExt != "" {
			member, memberSize, err := singleMaterializedZIPMember(source, zipExt, maxBytes)
			if err != nil {
				return "", err
			}
			defer member.Close()
			payload, size = member, memberSize
		}
		ref, err := ns.Put(ctx, key, payload, size)
		if err != nil && errors.Is(err, kindstream.ErrSizeLimitExceeded) {
			return "", blobcache.ErrTooLarge
		}
		return ref, err
	})
}

func singleMaterializedZIPMember(source kindstream.ByteSource, extension string, limit int64) (io.ReadCloser, int64, error) {
	volumes := []archive.Volume{{R: source, Size: source.Size()}}
	entries, err := archive.ReadZIPDirectory(volumes)
	if err != nil {
		return nil, 0, err
	}
	match := func(name string) bool {
		return strings.EqualFold(path.Ext(name), "."+extension) &&
			!strings.HasPrefix(name, "__MACOSX/") && !strings.HasPrefix(path.Base(name), "._")
	}
	var name string
	for _, entry := range entries {
		if entry.Dir || !match(entry.Name) {
			continue
		}
		if name != "" {
			return nil, 0, core.ErrSourceUnavailable
		}
		if entry.Size <= 0 || entry.Size > limit {
			return nil, 0, blobcache.ErrTooLarge
		}
		name = entry.Name
	}
	if name == "" {
		return nil, 0, core.ErrSourceUnavailable
	}
	reader, member, err := archive.OpenZIPMember(volumes, func(_ int, member archive.Member) bool { return member.Name == name })
	return reader, member.Size, err
}
