package stream

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/usenet"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

// TestHealthCheckCatchesEarlyGapOverNNTP reproduces WI-5005 over real NNTP:
// a release with a missing article just past the old 12-article head window
// (slot 14, ~10-20 MB into a typical 750 KB/article post) and before the first
// spread sample used to pass Check() and then fail mid-stream on ReadAt with
// core.ErrArticleMissing.
func TestHealthCheckCatchesEarlyGapOverNNTP(t *testing.T) {
	srv := nntptest.Start(t, nntptest.Options{})

	// 400 segments so slot 14 sits after the old 12-slot head and well before
	// the first spread sample (slot 36 for 12 spread samples).
	const (
		segSize  = 16_000
		numSegs  = 400
		gapSlot  = 14 // 0-based; part 15
	)
	rel, err := srv.Post(
		map[string][]byte{"Matrix.4K.Remux.mkv": mkvBytes(7, segSize*numSegs)},
		segSize,
		nntptest.PostOptions{},
	)
	if err != nil {
		t.Fatal(err)
	}
	missingID := strings.Trim(rel.Files[0].Segments[gapSlot].MessageID, "<>")
	srv.SetFault(func(cmd, arg string) nntptest.Fault {
		if (cmd == "STAT" || cmd == "BODY") && strings.Trim(arg, "<>") == missingID {
			return nntptest.Fault{Code: 430, Text: "no such article"}
		}
		return nntptest.Fault{}
	})

	quietLog := slog.New(slog.NewTextHandler(io.Discard, nil))
	fetcher := usenet.New([]config.UsenetProvider{srv.Provider("frugal", 4)}, usenet.Options{
		Logger:  quietLog,
		MinIdle: -1,
		Retries: 0,
	})
	t.Cleanup(func() { _ = fetcher.Close() })

	e := newTestEngine(t, fetcher, nil, Options{})
	ctx := context.Background()

	ok, err := e.Check(ctx, rel.NZB)
	if ok || !errors.Is(err, core.ErrArticleMissing) {
		t.Fatalf("Check(early gap at slot %d/%d) = (%v, %v); want (false, ErrArticleMissing)", gapSlot, numSegs, ok, err)
	}
}

// TestHealthCheckFalsePassRate measures the exact false-pass rate of the
// default health sample selection for a single contiguous gap of size G placed
// at every possible starting offset in releases of realistic sizes.
func TestHealthCheckFalsePassRate(t *testing.T) {
	e := newTestEngine(t, newFakeFetcher(), nil, Options{})

	measure := func(totalSlots int, segBytes int64, gapSizes []int) {
		f := &nzb.File{Name: "release.mkv", ExpectedSegments: totalSlots}
		f.Segments = make([]nzb.Segment, totalSlots)
		for i := 0; i < totalSlots; i++ {
			f.Segments[i] = nzb.Segment{
				Number:    i + 1,
				Bytes:     segBytes,
				MessageID: "seg",
			}
		}
		pf := newPostedFile(0, f, 0, nil)
		refs, _ := e.selectHealthSamples([]*postedFile{pf}, 0)

		sampled := make([]bool, totalSlots)
		for _, r := range refs {
			sampled[r.slot] = true
		}

		// Prefix sums of sampled slots so we can check any [start, start+g) in O(1).
		prefix := make([]int, totalSlots+1)
		for i := 0; i < totalSlots; i++ {
			prefix[i+1] = prefix[i]
			if sampled[i] {
				prefix[i+1]++
			}
		}

		t.Logf("release=%d slots (%.1f GB): %d sampled slots", totalSlots, float64(int64(totalSlots)*segBytes)/(1<<30), len(refs))
		for _, g := range gapSizes {
			if g > totalSlots {
				continue
			}
			positions := totalSlots - g + 1
			missed := 0
			for start := 0; start < positions; start++ {
				if prefix[start+g]-prefix[start] == 0 {
					missed++
				}
			}
			rate := 100.0 * float64(missed) / float64(positions)
			t.Logf("  gap=%4d articles (%6.1f MB): false-pass = %6.2f%% (%d/%d)", g, float64(int64(g)*segBytes)/(1<<20), rate, missed, positions)
		}
	}

	const avgSegBytes = 750 * 1024 // ~750 KiB typical usenet article
	// 2 GB 1080p episode (~2,700 articles)
	measure(2700, avgSegBytes, []int{1, 5, 10, 25, 50, 100, 250})
	// 45 GB 4K remux (~60,000 articles)
	measure(60000, avgSegBytes, []int{1, 5, 10, 25, 50, 100, 250, 500, 1000})
}
