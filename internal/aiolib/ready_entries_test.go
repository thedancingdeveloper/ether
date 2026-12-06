package aiolib

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestReadyEntriesListsOnlyReadyMonitoredSlotsWithExactSize(t *testing.T) {
	ctx := context.Background()
	st, c := newTestStore(t)
	lib := &Library{Store: st}

	probe := func(size int64) string {
		return mustBuildProbeJSON(t, CachedProbe{
			Info: core.MediaInfo{
				Container: "mkv", Duration: time.Hour, Size: size, FileSize: size,
				Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080}},
			},
			FileSize: size,
		})
	}
	if _, err := st.UpsertMonitor(ctx, Monitor{CatalogKey: 1, MediaType: MediaMovie, TMDBID: 1, Title: "Heat", Year: 1995}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertMonitor(ctx, Monitor{CatalogKey: 2, MediaType: MediaShow, TMDBID: 2, Title: "Andor"}); err != nil {
		t.Fatal(err)
	}
	// Untitled monitor and unmonitored key are both excluded.
	if _, err := st.UpsertMonitor(ctx, Monitor{CatalogKey: 3, MediaType: MediaMovie, TMDBID: 3}); err != nil {
		t.Fatal(err)
	}
	put := func(v ValidatedRelease) {
		t.Helper()
		v.Indexer, v.NZBBlobKey, v.ReleaseTitle = "geek", "blob:"+v.ReleaseID, v.ReleaseID
		if _, err := st.UpsertValidatedRelease(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	// size_bytes is an indexer estimate; the probe size is authoritative.
	put(ValidatedRelease{CatalogKey: 1, ReleaseID: "heat-hd", QualityProfile: "hd", SizeBytes: 999, Status: ReleaseReady, ProbeJSON: probe(5000)})
	c.t = c.t.Add(time.Hour)
	put(ValidatedRelease{CatalogKey: 1, ReleaseID: "heat-any", QualityProfile: "", SizeBytes: 1, Status: ReleaseReady, ProbeJSON: probe(7000)})
	put(ValidatedRelease{CatalogKey: 2, Season: 1, Episode: 2, ReleaseID: "andor-102", Status: ReleaseReady, ProbeJSON: probe(3000)})
	put(ValidatedRelease{CatalogKey: 2, Season: 1, Episode: 3, ReleaseID: "andor-103", Status: ReleaseDecayed, ProbeJSON: probe(3000)})
	put(ValidatedRelease{CatalogKey: 2, Season: 1, Episode: 4, ReleaseID: "andor-104-noprobe", Status: ReleaseReady})
	put(ValidatedRelease{CatalogKey: 3, ReleaseID: "untitled", Status: ReleaseReady, ProbeJSON: probe(10)})
	put(ValidatedRelease{CatalogKey: 4, ReleaseID: "unmonitored", Status: ReleaseReady, ProbeJSON: probe(10)})

	got, err := lib.ReadyEntries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("entries = %+v", got)
	}
	movie, ep := got[0], got[1]
	if movie.ReleaseID != "heat-any" || movie.Size != 7000 || movie.Title != "Heat" || movie.Year != 1995 || movie.MediaType != MediaMovie {
		t.Fatalf("movie = %+v", movie)
	}
	if !movie.CheckedAt.Equal(c.t.Truncate(time.Second)) {
		t.Fatalf("checked_at = %v, want %v", movie.CheckedAt, c.t)
	}
	if ep.ReleaseID != "andor-102" || ep.Season != 1 || ep.Episode != 2 || ep.Size != 3000 || ep.MediaType != MediaShow {
		t.Fatalf("episode = %+v", ep)
	}
	// Stable across calls.
	again, err := lib.ReadyEntries(ctx)
	if err != nil || len(again) != 2 || again[0] != movie || again[1] != ep {
		t.Fatalf("unstable: %+v %v", again, err)
	}
}

func TestReadyEntriesFallsBackWhenPreferredRowLacksProbe(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestStore(t)
	if _, err := st.UpsertMonitor(ctx, Monitor{CatalogKey: 1, MediaType: MediaMovie, TMDBID: 1, Title: "Heat"}); err != nil {
		t.Fatal(err)
	}
	probeJSON := mustBuildProbeJSON(t, CachedProbe{
		Info:     core.MediaInfo{Container: "mkv", Duration: time.Hour, Size: 42, FileSize: 42, Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "h264", Width: 640, Height: 360}}},
		FileSize: 42,
	})
	for _, v := range []ValidatedRelease{
		{CatalogKey: 1, ReleaseID: "a", QualityProfile: "", Status: ReleaseReady},
		{CatalogKey: 1, ReleaseID: "b", QualityProfile: "hd", Status: ReleaseReady, ProbeJSON: probeJSON},
	} {
		v.Indexer, v.NZBBlobKey, v.ReleaseTitle = "g", "blob", v.ReleaseID
		if _, err := st.UpsertValidatedRelease(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	got, err := (&Library{Store: st}).ReadyEntries(ctx)
	if err != nil || len(got) != 1 || got[0].ReleaseID != "b" || got[0].Size != 42 {
		t.Fatalf("got %+v %v", got, err)
	}
}

func TestReadyEntriesExcludesKeepLocalTitles(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestStore(t)
	lib := &Library{Store: st}
	probe := mustBuildProbeJSON(t, CachedProbe{
		Info:     core.MediaInfo{Container: "mkv", Duration: time.Hour, Size: 100, FileSize: 100, Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "h264"}}},
		FileSize: 100,
	})
	for i, own := range []string{"", ArrOwnershipKeepLocal, ArrOwnershipEtherStream} {
		key := int64(i + 1)
		if _, err := st.UpsertMonitor(ctx, Monitor{CatalogKey: key, MediaType: MediaMovie, TMDBID: key, Title: "M"}); err != nil {
			t.Fatal(err)
		}
		if err := st.SetArrState(ctx, key, own, true); err != nil {
			t.Fatal(err)
		}
		if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{CatalogKey: key, ReleaseID: "r" + own, Indexer: "i", NZBBlobKey: "b", Status: ReleaseReady, ProbeJSON: probe}); err != nil {
			t.Fatal(err)
		}
	}
	got, err := lib.ReadyEntries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].CatalogKey != 1 || got[1].CatalogKey != 3 {
		t.Fatalf("entries = %+v, want keys 1 and 3 (keep-local key 2 excluded)", got)
	}
}

func TestReadyEntriesGatesOnNZBNotProbeBlobs(t *testing.T) {
	ctx := context.Background()
	st, c := newTestStore(t)
	cache, err := blobcache.Open(t.TempDir(), blobcache.Options{SweepPeriod: -1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.Close() })
	nzbNS := cache.Namespace("aiolib-nzb-test", blobcache.Quota{})
	probeNS := cache.Namespace("aiolib-probe-test", blobcache.Quota{})
	nzbs, err := NewFileNZBStore(t.TempDir(), nzbNS)
	if err != nil {
		t.Fatal(err)
	}
	lib := &Library{Store: st, NZBs: nzbs, ProbeBlobs: probeNS}

	probe := mustBuildProbeJSON(t, CachedProbe{
		Info:     core.MediaInfo{Container: "mkv", Duration: time.Hour, Size: 100, FileSize: 100, Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "h264"}}},
		FileSize: 100,
	})
	putBlob := func(ns *blobcache.Namespace, key string) blobcache.Ref {
		t.Helper()
		data := []byte("payload:" + key)
		ref, err := ns.Put(ctx, key, bytes.NewReader(data), int64(len(data)))
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}
	type rel struct {
		nzb, head, tail blobcache.Ref
	}
	// add stores a ready release with all three blobs cached and returns refs.
	add := func(key int64, id, profile string) rel {
		t.Helper()
		r := rel{
			nzb:  putBlob(nzbNS, "nzb/"+id),
			head: putBlob(probeNS, id+"/head"),
			tail: putBlob(probeNS, id+"/tail"),
		}
		if _, err := st.UpsertValidatedRelease(ctx, ValidatedRelease{
			CatalogKey: key, ReleaseID: id, ReleaseTitle: id, QualityProfile: profile, Indexer: "i", Status: ReleaseReady, ProbeJSON: probe,
			NZBBlobKey: r.nzb.String(), HeadBlobKey: r.head.String(), TailBlobKey: r.tail.String(),
		}); err != nil {
			t.Fatal(err)
		}
		return r
	}
	evict := func(ns *blobcache.Namespace, ref blobcache.Ref) {
		t.Helper()
		if ok, err := ns.Delete(ref); err != nil || !ok {
			t.Fatalf("delete %s: %v %v", ref, ok, err)
		}
	}
	for key := int64(1); key <= 5; key++ {
		if _, err := st.UpsertMonitor(ctx, Monitor{CatalogKey: key, MediaType: MediaMovie, TMDBID: key, Title: "M"}); err != nil {
			t.Fatal(err)
		}
	}
	add(1, "intact", "")
	evict(nzbNS, add(2, "no-nzb", "").nzb)
	evict(probeNS, add(3, "no-head", "").head)
	evict(probeNS, add(4, "no-tail", "").tail)
	// Slot 5: the older release is intact; the newer, preferred one lost
	// its NZB, so the intact older (profiled) one is listed instead.
	add(5, "older-intact", "hd")
	c.t = c.t.Add(time.Hour)
	evict(nzbNS, add(5, "newer-evicted", "").nzb)

	got, err := lib.ReadyEntries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Evicted probe blobs only lose the fast path: no-head and no-tail stay listed.
	if ids := readyIDs(got); ids != "intact,no-head,no-tail,older-intact" {
		t.Fatalf("entries = %+v, want intact,no-head,no-tail,older-intact", got)
	}

	// With every candidate of slot 5 evicted, the slot is left out.
	older, ok := nzbNS.LookupKey("nzb/older-intact")
	if !ok {
		t.Fatal("older-intact nzb missing before eviction")
	}
	evict(nzbNS, older)
	got, err = lib.ReadyEntries(ctx)
	if ids := readyIDs(got); err != nil || ids != "intact,no-head,no-tail" {
		t.Fatalf("entries = %+v %v, want intact,no-head,no-tail", got, err)
	}
}

func TestReadyEntriesRetainsOlderProbeFactsVersion(t *testing.T) {
	ctx := context.Background()
	st, _ := newTestStore(t)
	for _, m := range []Monitor{
		{CatalogKey: 1, MediaType: MediaShow, TMDBID: 1, Title: "3 Body Problem"},
		{CatalogKey: 2, MediaType: MediaMovie, TMDBID: 2, Title: "Unversioned"},
	} {
		if _, err := st.UpsertMonitor(ctx, m); err != nil {
			t.Fatal(err)
		}
	}

	marshalProbe := func(version int, size int64) string {
		t.Helper()
		b, err := json.Marshal(CachedProbe{
			FactsVersion: version,
			Info: core.MediaInfo{
				Container: "mkv", Duration: time.Hour, Size: size, FileSize: size,
				Streams: []core.StreamInfo{{Index: 0, Type: "video", Codec: "hevc", Width: 3840, Height: 2160}},
			},
			FileSize: size,
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	olderVersion := core.ProbeFactsVersion - 1
	if olderVersion <= 0 {
		t.Fatalf("ProbeFactsVersion = %d, expected > 1", core.ProbeFactsVersion)
	}
	for _, v := range []ValidatedRelease{
		{CatalogKey: 1, Season: 1, Episode: 1, ReleaseID: "older-v", Indexer: "g", NZBBlobKey: "file:abc", ReleaseTitle: "3BP.S01E01", Status: ReleaseReady, ProbeJSON: marshalProbe(olderVersion, 5597176944)},
		{CatalogKey: 2, ReleaseID: "zero-v", Indexer: "g", NZBBlobKey: "file:def", ReleaseTitle: "ZeroV", Status: ReleaseReady, ProbeJSON: marshalProbe(0, 1234)},
	} {
		if _, err := st.UpsertValidatedRelease(ctx, v); err != nil {
			t.Fatal(err)
		}
	}

	got, err := (&Library{Store: st}).ReadyEntries(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ReleaseID != "older-v" || got[0].Size != 5597176944 {
		t.Fatalf("got = %+v, want single entry older-v with size 5597176944", got)
	}
}

func readyIDs(es []ReadyEntry) string {
	ids := make([]string, len(es))
	for i, e := range es {
		ids[i] = e.ReleaseID
	}
	return strings.Join(ids, ",")
}
