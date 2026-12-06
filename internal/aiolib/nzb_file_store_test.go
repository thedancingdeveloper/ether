package aiolib

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/blobcache"
)

var (
	_ NZBStore    = (*FileNZBStore)(nil)
	_ NZBLoader   = (*FileNZBStore)(nil)
	_ NZBDeleter  = (*FileNZBStore)(nil)
	_ NZBPresence = (*FileNZBStore)(nil)
)

func newLegacyNS(t *testing.T) *blobcache.Namespace {
	t.Helper()
	cache, err := blobcache.Open(t.TempDir(), blobcache.Options{SweepPeriod: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	return cache.Namespace("aiolib-nzb", blobcache.Quota{})
}

func TestFileNZBStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := NewFileNZBStore(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("<nzb>payload</nzb>")
	key, err := s.PutNZB(ctx, "rel-1", data)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(key, FileNZBKeyPrefix) {
		t.Fatalf("key = %q", key)
	}
	sum := strings.TrimPrefix(key, FileNZBKeyPrefix)
	path := filepath.Join(dir, sum[:2], sum+".nzb.gz")
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("durable file missing: %v", err)
	}
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("file is not gzip: %v", err)
	}
	raw, _ := io.ReadAll(zr)
	_ = f.Close()
	if !bytes.Equal(raw, data) {
		t.Fatalf("gunzipped = %q", raw)
	}
	// No temp files are left behind by the atomic write.
	ents, _ := os.ReadDir(filepath.Dir(path))
	if len(ents) != 1 {
		t.Fatalf("shard entries = %d, want 1", len(ents))
	}
	if !s.HasNZB(key) {
		t.Fatal("HasNZB = false after put")
	}
	got, err := s.GetNZB(ctx, key)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("GetNZB = %q %v", got, err)
	}
	if key2, err := s.PutNZB(ctx, "rel-2", data); err != nil || key2 != key {
		t.Fatalf("second put = %q %v, want same key", key2, err)
	}
	if err := s.DeleteNZB(ctx, key); err != nil {
		t.Fatal(err)
	}
	if s.HasNZB(key) {
		t.Fatal("HasNZB = true after delete")
	}
	if _, err := s.GetNZB(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetNZB after delete err = %v", err)
	}
	if err := s.DeleteNZB(ctx, key); err != nil {
		t.Fatalf("second delete: %v", err)
	}
	if s.HasNZB("file:../../etc") || s.HasNZB("") {
		t.Fatal("malformed keys must not be present")
	}
}

func TestFileNZBStoreLegacyFallback(t *testing.T) {
	ctx := context.Background()
	legacy := newLegacyNS(t)
	s, err := NewFileNZBStore(t.TempDir(), legacy)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("<nzb>legacy</nzb>")
	ref, err := legacy.Put(ctx, "nzb/old", bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	key := ref.String()
	if !s.HasNZB(key) {
		t.Fatal("legacy key not present")
	}
	got, err := s.GetNZB(ctx, key)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("GetNZB legacy = %q %v", got, err)
	}
	// The read migrated the payload: it survives eviction from the LRU cache.
	if _, err := legacy.Delete(ref); err != nil {
		t.Fatal(err)
	}
	if !s.HasNZB(key) {
		t.Fatal("migrated legacy key lost after cache eviction")
	}
	if got, err := s.GetNZB(ctx, key); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("GetNZB migrated = %q %v", got, err)
	}
	if err := s.DeleteNZB(ctx, key); err != nil {
		t.Fatal(err)
	}
	if s.HasNZB(key) {
		t.Fatal("legacy key present after delete")
	}
	if _, err := s.GetNZB(ctx, "blob:missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing legacy err = %v", err)
	}
}

func TestDeleteUnreferencedNZBsKeepsSharedFiles(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestStore(t)
	s, err := NewFileNZBStore(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	key, err := s.PutNZB(ctx, "", []byte("<nzb>shared</nzb>"))
	if err != nil {
		t.Fatal(err)
	}
	for k := int64(1); k <= 2; k++ {
		if _, err := st.UpsertMonitor(ctx, Monitor{CatalogKey: k, MediaType: MediaMovie, TMDBID: k}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{CatalogKey: k, ReleaseID: "r", Indexer: "i", NZBBlobKey: key, Status: ReleaseReady}); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := st.MonitorNZBKeys(ctx, 1)
	if err != nil || len(keys) != 1 || keys[0] != key {
		t.Fatalf("MonitorNZBKeys = %v %v", keys, err)
	}
	if _, err := st.DeleteMonitor(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if err := DeleteUnreferencedNZBs(ctx, st, s, keys); err != nil {
		t.Fatal(err)
	}
	if !s.HasNZB(key) {
		t.Fatal("shared nzb deleted while monitor 2 still references it")
	}
	if _, err := st.DeleteMonitor(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if err := DeleteUnreferencedNZBs(ctx, st, s, keys); err != nil {
		t.Fatal(err)
	}
	if s.HasNZB(key) {
		t.Fatal("unreferenced nzb not deleted")
	}
}

func TestHealMissingNZBsDecaysAndRequeues(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestStore(t)
	s, err := NewFileNZBStore(t.TempDir(), newLegacyNS(t))
	if err != nil {
		t.Fatal(err)
	}
	good, err := s.PutNZB(ctx, "", []byte("<nzb>good</nzb>"))
	if err != nil {
		t.Fatal(err)
	}
	for k, nzb := range map[int64]string{1: good, 2: "blob:evicted", 3: "file:" + strings.Repeat("ab", 32)} {
		if _, err := st.UpsertMonitor(ctx, Monitor{CatalogKey: k, MediaType: MediaMovie, TMDBID: k}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{CatalogKey: k, ReleaseID: "r", Indexer: "i", NZBBlobKey: nzb, Status: ReleaseReady}); err != nil {
			t.Fatal(err)
		}
	}
	sum, err := HealMissingNZBs(ctx, st, s)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Checked != 3 || sum.Decayed != 2 || sum.Enqueued != 2 {
		t.Fatalf("summary = %+v", sum)
	}
	for k, want := range map[int64]string{1: ReleaseReady, 2: ReleaseDecayed, 3: ReleaseDecayed} {
		var status string
		if err := st.db.QueryRowContext(ctx, `SELECT status FROM validated_releases WHERE catalog_key=?`, k).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != want {
			t.Fatalf("key %d status = %q, want %q", k, status, want)
		}
		allJobs, err := st.ListQueue(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		var jobs []QueueItem
		for _, j := range allJobs {
			if j.CatalogKey == k {
				jobs = append(jobs, j)
			}
		}
		wantJobs := 0
		if want == ReleaseDecayed {
			wantJobs = 1
		}
		if len(jobs) != wantJobs || (wantJobs == 1 && jobs[0].Reason != ReasonDecayReplace) {
			t.Fatalf("key %d jobs = %+v", k, jobs)
		}
	}
	// A second pass finds nothing left to heal.
	if sum, err := HealMissingNZBs(ctx, st, s); err != nil || sum.Decayed != 0 {
		t.Fatalf("second pass = %+v %v", sum, err)
	}
}
