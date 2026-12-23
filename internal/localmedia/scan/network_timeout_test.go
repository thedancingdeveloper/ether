package scan

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// A network folder whose listing never returns must not stop the walk:
// the scan skips that folder, reports it, and emits the other files.
func TestNetworkReadDirThatNeverReturnsIsSkipped(t *testing.T) {
	root := t.TempDir()
	writeOld(t, filepath.Join(root, "A Film (2020)", "a.mkv"), "a")
	writeOld(t, filepath.Join(root, "Stuck (2021)", "s.mkv"), "s")
	writeOld(t, filepath.Join(root, "Z Film (2022)", "z.mkv"), "z")

	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	st := newMemState()
	s := newScanner(st, root)
	s.classOverride = ClassNetwork
	s.NetworkCallTimeout = 50 * time.Millisecond
	s.readDirFn = func(abs string) ([]os.DirEntry, error) {
		if filepath.Base(abs) == "Stuck (2021)" {
			<-stuck // a FUSE call that never answers
		}
		return os.ReadDir(abs)
	}

	done := make(chan struct{})
	var sum Summary
	var err error
	go func() {
		defer close(done)
		sum, err = s.ScanRoot(context.Background(), "r1")
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("scan did not finish: one stuck folder listing stopped the whole walk")
	}
	if err != nil {
		t.Fatal(err)
	}
	if sum.TimedOut != 1 || !sum.Incomplete {
		t.Fatalf("summary = TimedOut %d Incomplete %v, want 1 and true", sum.TimedOut, sum.Incomplete)
	}
	var got []string
	for _, c := range st.drain() {
		got = append(got, c.Entry.RelPath)
	}
	sort.Strings(got)
	if strings.Join(got, ",") != "A Film (2020)/a.mkv,Z Film (2022)/z.mkv" {
		t.Fatalf("emitted %v, want the two folders that answered", got)
	}
}

// A stuck directory stat on a network root is bounded the same way.
func TestNetworkDirStatThatNeverReturnsIsSkipped(t *testing.T) {
	root := t.TempDir()
	writeOld(t, filepath.Join(root, "Good", "g.mkv"), "g")
	writeOld(t, filepath.Join(root, "Stuck", "s.mkv"), "s")

	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	st := newMemState()
	s := newScanner(st, root)
	s.classOverride = ClassNetwork
	s.NetworkCallTimeout = 50 * time.Millisecond
	s.statDirFn = func(abs string) (os.FileInfo, error) {
		if filepath.Base(abs) == "Stuck" {
			<-stuck
		}
		return os.Stat(abs)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sum, err := s.ScanRoot(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if sum.TimedOut != 1 {
		t.Fatalf("TimedOut = %d, want 1", sum.TimedOut)
	}
	changes := st.drain()
	if len(changes) != 1 || changes[0].Entry.RelPath != "Good/g.mkv" {
		t.Fatalf("changes = %+v, want only Good/g.mkv", changes)
	}
}

// Local disks keep the unbounded behaviour: a slow listing is waited for.
func TestLocalReadDirIsNotBounded(t *testing.T) {
	root := t.TempDir()
	writeOld(t, filepath.Join(root, "Slow", "s.mkv"), "s")
	st := newMemState()
	s := newScanner(st, root)
	s.NetworkCallTimeout = 10 * time.Millisecond
	s.readDirFn = func(abs string) ([]os.DirEntry, error) {
		if filepath.Base(abs) == "Slow" {
			time.Sleep(100 * time.Millisecond)
		}
		return os.ReadDir(abs)
	}
	sum, err := s.ScanRoot(context.Background(), "r1")
	if err != nil {
		t.Fatal(err)
	}
	if sum.TimedOut != 0 || sum.Incomplete {
		t.Fatalf("local scan TimedOut %d Incomplete %v, want 0 and false", sum.TimedOut, sum.Incomplete)
	}
	if got := st.drain(); len(got) != 1 {
		t.Fatalf("changes = %d, want 1", len(got))
	}
}

// On a network root the per-folder disc checks run in parallel, up to the
// device limit, instead of one folder at a time.
func TestNetworkChildFolderChecksRunInParallel(t *testing.T) {
	root := t.TempDir()
	const folders = 8
	for i := range folders {
		writeOld(t, filepath.Join(root, "Film "+string(rune('A'+i)), "f.mkv"), "x")
	}
	writeOld(t, filepath.Join(root, "Disc", "BDMV", "STREAM", "00000.m2ts"), "d")
	old := time.Now().Add(-time.Hour)
	for _, d := range []string{"Disc", "Disc/BDMV", "Disc/BDMV/STREAM"} {
		if err := os.Chtimes(filepath.Join(root, filepath.FromSlash(d)), old, old); err != nil {
			t.Fatal(err)
		}
	}

	st := newMemState()
	s := newScanner(st, root)
	s.classOverride = ClassNetwork
	const slow = 100 * time.Millisecond
	s.statDirFn = func(abs string) (os.FileInfo, error) {
		if b := filepath.Base(abs); b == "BDMV" || b == "VIDEO_TS" {
			time.Sleep(slow) // one round trip to the remote server
		}
		return os.Stat(abs)
	}
	start := time.Now()
	sum, err := s.ScanRoot(context.Background(), "r1")
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	// Sequential: 9 folders, up to 2 checks each, at least 1s. Four
	// workers bring it near a quarter of that.
	if elapsed >= 900*time.Millisecond {
		t.Fatalf("scan took %v, want the folder checks to overlap", elapsed)
	}
	if sum.TimedOut != 0 || sum.Incomplete {
		t.Fatalf("summary TimedOut %d Incomplete %v, want 0 and false", sum.TimedOut, sum.Incomplete)
	}
	var films, discs int
	for _, c := range st.drain() {
		if c.Entry.Kind == Disc {
			discs++
		} else {
			films++
		}
	}
	for _, e := range sum.Pending {
		if e.RelPath == "Disc" {
			discs++ // a new disc folder may still be settling; both mean it was found
		}
	}
	if films != folders || discs != 1 {
		t.Fatalf("emitted %d films and %d discs, want %d and 1", films, discs, folders)
	}
}

// A network subfolder whose disc check never returns is skipped, not waited for.
func TestNetworkChildFolderCheckThatNeverReturnsIsSkipped(t *testing.T) {
	root := t.TempDir()
	writeOld(t, filepath.Join(root, "Good", "g.mkv"), "g")
	writeOld(t, filepath.Join(root, "Stuck", "s.mkv"), "s")
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	st := newMemState()
	s := newScanner(st, root)
	s.classOverride = ClassNetwork
	s.NetworkCallTimeout = 50 * time.Millisecond
	s.statDirFn = func(abs string) (os.FileInfo, error) {
		if abs == filepath.Join(root, "Stuck", "BDMV") {
			<-stuck
		}
		return os.Stat(abs)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sum, err := s.ScanRoot(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if sum.TimedOut != 1 {
		t.Fatalf("TimedOut = %d, want 1", sum.TimedOut)
	}
	changes := st.drain()
	if len(changes) != 1 || changes[0].Entry.RelPath != "Good/g.mkv" {
		t.Fatalf("changes = %+v, want only Good/g.mkv", changes)
	}
}

// A mount where more folders are stuck than the device has I/O slots must
// not wedge: this scan and the next one on the same Scanner both finish.
func TestNetworkStuckMountDoesNotWedgeLaterScans(t *testing.T) {
	root := t.TempDir()
	for i := range 6 {
		writeOld(t, filepath.Join(root, "Stuck "+string(rune('A'+i)), "s.mkv"), "s")
	}
	writeOld(t, filepath.Join(root, "top.mkv"), "t")
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	st := newMemState()
	s := newScanner(st, root)
	s.classOverride = ClassNetwork
	s.NetworkCallTimeout = 50 * time.Millisecond
	s.statDirFn = func(abs string) (os.FileInfo, error) {
		if strings.HasPrefix(filepath.Base(filepath.Dir(abs)), "Stuck ") || strings.HasPrefix(filepath.Base(abs), "Stuck ") {
			<-stuck
		}
		return os.Stat(abs)
	}
	type result struct {
		sum Summary
		err error
	}
	for scan := 1; scan <= 3; scan++ {
		limit := 10 * time.Second
		if scan == 3 {
			// Every slot is now held by an abandoned call. A long timeout
			// must not make each later scan wait it out for a slot.
			s.NetworkCallTimeout = time.Minute
			limit = 2 * time.Second
		}
		done := make(chan result, 1)
		go func() {
			sum, err := s.ScanRoot(context.Background(), "r1")
			done <- result{sum, err}
		}()
		select {
		case r := <-done:
			if r.err != nil {
				t.Fatalf("scan %d: %v", scan, r.err)
			}
			if !r.sum.Incomplete || r.sum.TimedOut == 0 {
				t.Fatalf("scan %d: Incomplete %v TimedOut %d, want true and > 0", scan, r.sum.Incomplete, r.sum.TimedOut)
			}
		case <-time.After(limit):
			t.Fatalf("scan %d hung: abandoned calls wedged the device's I/O slots", scan)
		}
	}
}
