package aiolib

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/braedonsaunders/ether/internal/blobcache"
)

// FileNZBKeyPrefix prefixes validated_releases.nzb_blob_key values written by
// FileNZBStore ("file:<sha256 of the raw .nzb>").
const FileNZBKeyPrefix = "file:"

// FileNZBStore keeps validated .nzb payloads durably on disk, gzipped and
// content-addressed under dir (normally <configDir>/aiolib/nzb). Files are
// never LRU-evicted: they are removed only by an explicit DeleteNZB, which
// callers issue when a release is replaced or decayed or its monitor is
// removed and no other validated_releases row still references the key.
//
// Legacy, when set, is the old LRU blobcache namespace. Keys written there
// ("blob:<sha256>") are still read and probed through it, so releases
// validated before the move keep working; a successful legacy read also
// copies the payload into dir so it survives later cache eviction.
type FileNZBStore struct {
	dir    string
	Legacy *blobcache.Namespace
}

// NewFileNZBStore creates dir if needed and returns a store rooted there.
func NewFileNZBStore(dir string, legacy *blobcache.Namespace) (*FileNZBStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, errors.New("aiolib: nzb directory required")
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("aiolib: create nzb directory: %w", err)
	}
	return &FileNZBStore{dir: dir, Legacy: legacy}, nil
}

// Dir returns the store's root directory.
func (s *FileNZBStore) Dir() string { return s.dir }

func (s *FileNZBStore) pathFor(key string) (string, bool) {
	sum, ok := strings.CutPrefix(key, FileNZBKeyPrefix)
	if !ok || len(sum) != sha256.Size*2 {
		return "", false
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return "", false
	}
	return filepath.Join(s.dir, sum[:2], sum+".nzb.gz"), true
}

func isLegacyNZBKey(key string) bool {
	return !strings.HasPrefix(key, FileNZBKeyPrefix)
}

// PutNZB gzips nzbData and writes it atomically (temp file, fsync, rename)
// at its content address, returning "file:<sha256>". Writing an identical
// payload again is a no-op.
func (s *FileNZBStore) PutNZB(ctx context.Context, _ string, nzbData []byte) (string, error) {
	if len(nzbData) == 0 {
		return "", errors.New("aiolib: empty nzb payload")
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	sum := sha256.Sum256(nzbData)
	key := FileNZBKeyPrefix + hex.EncodeToString(sum[:])
	path, _ := s.pathFor(key)
	if _, err := os.Stat(path); err == nil {
		return key, nil
	}
	if err := writeGzipAtomic(path, nzbData); err != nil {
		return "", err
	}
	return key, nil
}

func writeGzipAtomic(path string, data []byte) (err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return fmt.Errorf("aiolib: create nzb shard: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*.nzb.gz")
	if err != nil {
		return fmt.Errorf("aiolib: create nzb temp file: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmp.Name())
		}
	}()
	zw := gzip.NewWriter(tmp)
	if _, err = zw.Write(data); err != nil {
		return err
	}
	if err = zw.Close(); err != nil {
		return err
	}
	if err = tmp.Sync(); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// GetNZB reads a stored payload. "file:" keys are read from disk; any other
// key is read from Legacy and, on success, migrated to disk (the row keeps
// its legacy key, which stays readable through the migrated copy).
func (s *FileNZBStore) GetNZB(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(key) == "" {
		return nil, ErrNotFound
	}
	if !isLegacyNZBKey(key) {
		path, ok := s.pathFor(key)
		if !ok {
			return nil, fmt.Errorf("%w: malformed nzb key", ErrNotFound)
		}
		return readGzipFile(path)
	}
	if path, ok := s.legacyPath(key); ok {
		if data, err := readGzipFile(path); err == nil {
			return data, nil
		}
	}
	if s.Legacy == nil {
		return nil, ErrNotFound
	}
	src, err := s.Legacy.Open(blobcache.Ref(key))
	if err != nil {
		if errors.Is(err, blobcache.ErrNotFound) || errors.Is(err, blobcache.ErrBadRef) {
			return nil, fmt.Errorf("%w: %w", ErrNotFound, err)
		}
		return nil, err
	}
	defer src.Close()
	data, err := io.ReadAll(src)
	if err != nil {
		return nil, err
	}
	if path, ok := s.legacyPath(key); ok {
		_ = writeGzipAtomic(path, data) // best effort; legacy copy still serves
	}
	return data, nil
}

// legacyPath is where a migrated legacy blob is kept: legacy/<sha256 of key>.
func (s *FileNZBStore) legacyPath(key string) (string, bool) {
	if strings.TrimSpace(key) == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(key))
	h := hex.EncodeToString(sum[:])
	return filepath.Join(s.dir, "legacy", h[:2], h+".nzb.gz"), true
}

func readGzipFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %w", ErrNotFound, err)
		}
		return nil, err
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, zr); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// HasNZB reports whether key's payload is present, without reading it:
// os.Stat for "file:" keys; for legacy keys a migrated copy or Legacy.Open.
func (s *FileNZBStore) HasNZB(key string) bool {
	if strings.TrimSpace(key) == "" {
		return false
	}
	if !isLegacyNZBKey(key) {
		path, ok := s.pathFor(key)
		if !ok {
			return false
		}
		_, err := os.Stat(path)
		return err == nil
	}
	if path, ok := s.legacyPath(key); ok {
		if _, err := os.Stat(path); err == nil {
			return true
		}
	}
	if s.Legacy == nil {
		return false
	}
	src, err := s.Legacy.Open(blobcache.Ref(key))
	if err != nil {
		return false
	}
	_ = src.Close()
	return true
}

// DeleteNZB removes key's payload (durable file, migrated copy and legacy
// blob). It does not check references: callers confirm with
// Store.BlobKeyInUse first. Deleting an absent key returns nil.
func (s *FileNZBStore) DeleteNZB(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(key) == "" {
		return nil
	}
	if !isLegacyNZBKey(key) {
		path, ok := s.pathFor(key)
		if !ok {
			return nil
		}
		return removeIfExists(path)
	}
	if path, ok := s.legacyPath(key); ok {
		if err := removeIfExists(path); err != nil {
			return err
		}
	}
	if s.Legacy != nil {
		if _, err := s.Legacy.Delete(blobcache.Ref(key)); err != nil && !errors.Is(err, blobcache.ErrNotFound) && !errors.Is(err, blobcache.ErrBadRef) {
			return err
		}
	}
	return nil
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// NZBPresence reports whether a stored .nzb is still present.
// *FileNZBStore implements it.
type NZBPresence interface {
	HasNZB(key string) bool
}

// DeleteUnreferencedNZBs deletes each key no validated_releases row still
// references. Errors are collected; the remaining keys are still tried.
func DeleteUnreferencedNZBs(ctx context.Context, st *Store, del NZBDeleter, keys []string) error {
	if st == nil || del == nil {
		return nil
	}
	var errs []error
	seen := map[string]bool{}
	for _, k := range keys {
		if strings.TrimSpace(k) == "" || seen[k] {
			continue
		}
		seen[k] = true
		inUse, err := st.BlobKeyInUse(ctx, k)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if inUse {
			continue
		}
		if err := del.DeleteNZB(ctx, k); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// MonitorNZBKeys lists the distinct nzb_blob_key values of a monitor's
// validated releases, so a caller can delete them after DeleteMonitor.
func (s *Store) MonitorNZBKeys(ctx context.Context, catalogKey int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT nzb_blob_key FROM validated_releases WHERE catalog_key=? AND nzb_blob_key <> ''`, catalogKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// HealSummary reports what HealMissingNZBs changed.
type HealSummary struct {
	Checked  int
	Decayed  int
	Enqueued int
}

// HealMissingNZBs scans ready validated releases and, for each whose .nzb is
// missing from durable and legacy storage, marks the row decayed and
// enqueues a decay_replace validation job for its slot, so releases lost to
// the old LRU cache re-validate instead of staying dead in SQLite.
func HealMissingNZBs(ctx context.Context, st *Store, has NZBPresence) (HealSummary, error) {
	var sum HealSummary
	if st == nil || has == nil {
		return sum, nil
	}
	type row struct {
		id              int64
		key             int64
		season, episode int
		nzbKey          string
	}
	rows, err := st.db.QueryContext(ctx, `SELECT id, catalog_key, season, episode, nzb_blob_key FROM validated_releases WHERE status = ?`, ReleaseReady)
	if err != nil {
		return sum, err
	}
	var missing []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.key, &r.season, &r.episode, &r.nzbKey); err != nil {
			rows.Close()
			return sum, err
		}
		sum.Checked++
		if !has.HasNZB(r.nzbKey) {
			missing = append(missing, r)
		}
	}
	if err := rows.Close(); err != nil {
		return sum, err
	}
	if err := rows.Err(); err != nil {
		return sum, err
	}
	for _, r := range missing {
		if err := st.SetReleaseStatus(ctx, r.id, ReleaseDecayed); err != nil && !errors.Is(err, ErrNotFound) {
			return sum, err
		}
		sum.Decayed++
		if _, created, err := st.Enqueue(ctx, r.key, r.season, r.episode, ReasonDecayReplace, 0); err != nil {
			return sum, err
		} else if created {
			sum.Enqueued++
		}
	}
	return sum, nil
}
