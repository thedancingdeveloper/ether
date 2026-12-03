package adapters

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/plugins/clientlaunch"
	"github.com/braedonsaunders/ether/internal/segcache"
)

type materializeFixture struct {
	*bytes.Reader
	closed bool
}

func (f *materializeFixture) Name() string { return "payload.bin" }
func (f *materializeFixture) MIME() string { return "application/octet-stream" }
func (f *materializeFixture) Close() error { f.closed = true; return nil }

func TestMaterializeSelectedReleaseCacheAdmission(t *testing.T) {
	const capacity = int64(8)
	cache, err := blobcache.Open(filepath.Join(t.TempDir(), "files"), blobcache.Options{
		Unified: true, PoolCapacity: func() int64 { return capacity },
		MakeFileRoom: func(accounted, unwritten, additional int64, candidates segcache.FileCandidates) error {
			if accounted+additional > capacity {
				return blobcache.ErrTooLarge
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	ctx := context.Background()
	ns := cache.Namespace("library", blobcache.Quota{})
	openCount := 0
	var source *materializeFixture
	open := func(context.Context) (kindstream.ByteSource, error) {
		openCount++
		source = &materializeFixture{Reader: bytes.NewReader([]byte("bytes"))}
		return source, nil
	}
	ref, err := cacheSelectedLaunchRelease(ctx, ns, "release", 6, "", open)
	if err != nil || !source.closed || openCount != 1 {
		t.Fatalf("first materialization: ref %s, open count %d, error %v", ref, openCount, err)
	}
	if reuse, err := cacheSelectedLaunchRelease(ctx, ns, "release", 6, "", open); reuse != ref || err != nil || openCount != 1 {
		t.Fatalf("cache hit opened upstream: %s %d %v", reuse, openCount, err)
	}
	playing, err := ns.Open(ref)
	if err != nil {
		t.Fatal(err)
	}
	defer playing.Close()
	if _, err = cacheSelectedLaunchRelease(ctx, ns, "another", 6, "", open); !errors.Is(err, blobcache.ErrTooLarge) {
		t.Fatalf("inadequate cache: %v", err)
	}
	if _, ok := ns.LookupKey("release"); !ok {
		t.Fatal("materialization displaced active content")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = cacheSelectedLaunchRelease(cancelled, ns, "cancelled", 6, "", open); !errors.Is(err, context.Canceled) || openCount != 2 {
		t.Fatalf("cancelled materialization opened upstream: %d, %v", openCount, err)
	}
}

func TestMaterializedReleaseUsesExactArchiveSelection(t *testing.T) {
	usenet := selectedLaunchRelease(clientlaunch.ReleaseSpec{NZBRef: "opaque", File: "outer.rar", Member: "directory/file.bin", MaxBytes: 1024})
	torrent := selectedLaunchRelease(clientlaunch.ReleaseSpec{TorrentRef: "opaque", InfoHash: "abcd", File: "outer.zip", Member: "directory/file.bin", MaxBytes: 1024})
	if usenet.Release.File != "outer.rar" || usenet.Release.FileHint != "directory/file.bin" || usenet.Container != nil {
		t.Fatalf("incorrect Usenet selector: %+v", usenet)
	}
	if torrent.Release.TorrentRef != "opaque" || torrent.Release.InfoHash != "" || torrent.Release.File != "outer.zip" || torrent.Release.FileHint != "" || torrent.Container == nil || torrent.Container.Member != "directory/file.bin" {
		t.Fatalf("incorrect torrent selector: %+v", torrent)
	}
}

func TestMaterializeSingleZIPMemberRejectsAmbiguity(t *testing.T) {
	zipSource := func(files ...string) *materializeFixture {
		t.Helper()
		var buf bytes.Buffer
		writer := zip.NewWriter(&buf)
		for _, name := range files {
			file, err := writer.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = io.WriteString(file, name); err != nil {
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		return &materializeFixture{Reader: bytes.NewReader(buf.Bytes())}
	}
	src := zipSource("notes.txt", "path/payload.bin")
	member, _, err := singleMaterializedZIPMember(src, "bin", 128)
	if err != nil {
		t.Fatal(err)
	}
	defer member.Close()
	got, err := io.ReadAll(member)
	if err != nil || string(got) != "path/payload.bin" {
		t.Fatalf("selected bytes: %q, %v", got, err)
	}
	if _, _, err := singleMaterializedZIPMember(zipSource("a.bin", "b.bin"), "bin", 128); err == nil {
		t.Fatal("accepted two possible payloads")
	}
	if _, _, err := singleMaterializedZIPMember(src, "bin", 4); !errors.Is(err, blobcache.ErrTooLarge) {
		t.Fatalf("oversized member: %v", err)
	}
}
