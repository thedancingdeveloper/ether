package tmdb

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiskCachePersistsAcrossClientRestarts(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		fmt.Fprint(w, `{"id":550,"title":"Fjord Harbor","release_date":"1999-10-15"}`)
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "cache", "tmdb")
	ctx := context.Background()

	c1 := testClient(t, srv, "secret-v3-api-key-alpha", WithCacheDir(dir), WithCacheTTL(time.Hour))
	d1, err := c1.MovieDetails(ctx, 550)
	if err != nil {
		t.Fatalf("c1.MovieDetails: %v", err)
	}
	if d1.Title != "Fjord Harbor" || hits.Load() != 1 {
		t.Fatalf("c1 got title=%q hits=%d", d1.Title, hits.Load())
	}

	// A fresh client (simulating pod restart, even with a rotated api_key)
	// must serve the fresh entry from disk without contacting TMDB.
	c2 := testClient(t, srv, "secret-v3-api-key-beta", WithCacheDir(dir), WithCacheTTL(time.Hour))
	d2, err := c2.MovieDetails(ctx, 550)
	if err != nil {
		t.Fatalf("c2.MovieDetails: %v", err)
	}
	if d2.Title != "Fjord Harbor" || hits.Load() != 1 {
		t.Fatalf("c2 got title=%q hits=%d, want 1 hit", d2.Title, hits.Load())
	}
}

func TestDiskCacheRevalidatesETagAcrossClientRestarts(t *testing.T) {
	var requests atomic.Int32
	var notModified atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("If-None-Match") == `"etag-v1"` {
			notModified.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"etag-v1"`)
		fmt.Fprint(w, `{"id":550,"title":"Fjord Harbor"}`)
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "tmdb")
	ctx := context.Background()

	c1 := testClient(t, srv, "key-1", WithCacheDir(dir), WithCacheTTL(15*time.Millisecond))
	d1, err := c1.MovieDetails(ctx, 550)
	if err != nil {
		t.Fatalf("c1.MovieDetails: %v", err)
	}
	if d1.Title != "Fjord Harbor" {
		t.Fatalf("c1 title = %q", d1.Title)
	}

	time.Sleep(30 * time.Millisecond)

	// Fresh client sees expired disk entry with ETag, sends If-None-Match,
	// receives 304, serves cached body, and refreshes TTL on disk.
	c2 := testClient(t, srv, "key-1", WithCacheDir(dir), WithCacheTTL(time.Hour))
	d2, err := c2.MovieDetails(ctx, 550)
	if err != nil {
		t.Fatalf("c2.MovieDetails: %v", err)
	}
	if d2.Title != "Fjord Harbor" || notModified.Load() != 1 || requests.Load() != 2 {
		t.Fatalf("c2 title=%q 304s=%d reqs=%d", d2.Title, notModified.Load(), requests.Load())
	}

	// Third client after restart must now hit the refreshed disk entry without
	// another network request.
	c3 := testClient(t, srv, "key-1", WithCacheDir(dir), WithCacheTTL(time.Hour))
	d3, err := c3.MovieDetails(ctx, 550)
	if err != nil {
		t.Fatalf("c3.MovieDetails: %v", err)
	}
	if d3.Title != "Fjord Harbor" || requests.Load() != 2 {
		t.Fatalf("c3 title=%q reqs=%d, want 2 reqs", d3.Title, requests.Load())
	}
}

func TestDiskCacheNeverWritesAPIKeyToDisk(t *testing.T) {
	const secretKey = "super-secret-tmdb-v3-key-9876543210"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api_key") != secretKey {
			http.Error(w, "missing key", http.StatusUnauthorized)
			return
		}
		w.Header().Set("ETag", `"k1"`)
		fmt.Fprint(w, `{"id":550,"title":"Fjord Harbor"}`)
	}))
	defer srv.Close()

	dir := filepath.Join(t.TempDir(), "tmdb")
	c := testClient(t, srv, secretKey, WithCacheDir(dir), WithCacheTTL(time.Hour))
	if _, err := c.MovieDetails(context.Background(), 550); err != nil {
		t.Fatalf("MovieDetails: %v", err)
	}

	var fileCount int
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(path, secretKey) {
			t.Fatalf("path %q leaked api_key", path)
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			t.Fatalf("leftover temp file %q", path)
		}
		fileCount++
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(raw, []byte(secretKey)) {
			t.Fatalf("raw file %q leaked api_key", path)
		}
		z, err := gzip.NewReader(bytes.NewReader(raw))
		if err != nil {
			return err
		}
		defer z.Close()
		plain, err := io.ReadAll(z)
		if err != nil {
			return err
		}
		if bytes.Contains(plain, []byte(secretKey)) || bytes.Contains(plain, []byte("api_key")) {
			t.Fatalf("decompressed file %q leaked api_key: %s", path, plain)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WalkDir: %v", err)
	}
	if fileCount != 1 {
		t.Fatalf("fileCount = %d, want 1", fileCount)
	}
}

func TestDiskCacheBoundsEntriesAndSize(t *testing.T) {
	dir := t.TempDir()
	d := newDiskCache(dir, 4, 256)

	now := time.Now()
	for i := 0; i < 20; i++ {
		dig := cacheDigest(fmt.Sprintf("https://api.example/3/movie/%d", i))
		d.put(dig, cacheEntry{body: []byte(`{"id":1}`), expires: now.Add(time.Hour)})
	}

	var files int
	_ = filepath.WalkDir(dir, func(_ string, de fs.DirEntry, err error) error {
		if err == nil && !de.IsDir() {
			files++
		}
		return nil
	})
	if files > 4 {
		t.Fatalf("files = %d, want <= 4", files)
	}

	// Oversized incompressible entry must not be written.
	huge := make([]byte, 4096)
	for i := range huge {
		huge[i] = byte(i*31 + i/7)
	}
	hugeDig := cacheDigest("https://api.example/3/movie/huge")
	d.put(hugeDig, cacheEntry{body: huge, expires: now.Add(time.Hour)})
	if _, ok := d.get(hugeDig); ok {
		t.Fatal("oversized entry should not be cached on disk")
	}
}

func TestDiskCacheIgnoresCorruptAndAncientEntries(t *testing.T) {
	var sawIfNoneMatch atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("If-None-Match") != "" {
			sawIfNoneMatch.Store(true)
		}
		fmt.Fprint(w, `{"id":550,"title":"Fjord Harbor"}`)
	}))
	defer srv.Close()

	dir := t.TempDir()
	ctx := context.Background()

	// Seed an entry expired beyond staleRetention.
	d := newDiskCache(dir, defaultDiskCacheSlots, defaultDiskCacheMaxEntry)
	sanitized := srv.URL + "/movie/550?append_to_response=credits%2Crelease_dates&language=en-US"
	dig := cacheDigest(sanitized)
	d.put(dig, cacheEntry{
		body:    []byte(`{"id":550,"title":"Old"}`),
		etag:    `"ancient"`,
		expires: time.Now().Add(-staleRetention - time.Hour),
	})

	c1 := testClient(t, srv, "k", WithCacheDir(dir), WithCacheTTL(time.Hour))
	got, err := c1.MovieDetails(ctx, 550)
	if err != nil {
		t.Fatalf("MovieDetails after ancient entry: %v", err)
	}
	if got.Title != "Fjord Harbor" || sawIfNoneMatch.Load() {
		t.Fatalf("ancient entry should not be revalidated: title=%q inm=%v", got.Title, sawIfNoneMatch.Load())
	}

	// Corrupt the disk file and verify a fresh client recovers cleanly.
	if err := os.WriteFile(d.path(dig), []byte("not-gzip"), 0o600); err != nil {
		t.Fatal(err)
	}
	c2 := testClient(t, srv, "k", WithCacheDir(dir), WithCacheTTL(time.Hour))
	got2, err := c2.MovieDetails(ctx, 550)
	if err != nil || got2.Title != "Fjord Harbor" {
		t.Fatalf("MovieDetails after corrupt file: %+v %v", got2, err)
	}
}
