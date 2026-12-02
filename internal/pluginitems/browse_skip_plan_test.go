package pluginitems

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const skipPlanLibrary core.LibraryID = 91

const skipPlanItems = 30_000

// skipPlanFixture loads skipPlanItems works whose "tags" facet is dense
// (80% carry "dense"), mid (20% carry "mid") or sparse (1% carry "sparse"),
// titled so the default sort is the insertion order.
func skipPlanFixture(t *testing.T) *Service {
	t.Helper()
	ctx := context.Background()
	s, _ := openTestService(t, Options{})
	if _, err := s.UpsertKind(ctx, "test.works", skipPlanLibrary, largeFacetTestDecl(), false); err != nil {
		t.Fatal(err)
	}
	for start := 0; start < skipPlanItems; start += 5000 {
		items := make([]core.KindItem, 0, 5000)
		for g := start; g < start+5000; g++ {
			var tags []string
			if g%10 < 8 {
				tags = append(tags, "dense")
			}
			if g%5 == 1 {
				tags = append(tags, "mid")
			}
			if g%100 == 7 {
				tags = append(tags, "sparse")
			}
			tags = append(tags, "all")
			items = append(items, core.KindItem{
				ID: fmt.Sprintf("w%06d", g), Level: "work", Title: fmt.Sprintf("Work %06d", g),
				Fields: map[string]json.RawMessage{"tags": rawJSON(t, tags)},
			})
		}
		if _, err := s.UpsertItems(ctx, "test.works", "works", items); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// SkipBrowse plans with Browse's limit cap, not with the n rows it skips:
// with n=5000 the sort-index plan is never chosen for a library under about
// 40,000 items, however dense the facet. Timings are logged for the plan
// limits n, MaxBrowseLimit and a page of 20; the plan choice is asserted.
func TestSkipBrowsePlanLimit(t *testing.T) {
	ctx := context.Background()
	s := skipPlanFixture(t)
	dialect := store.DialectOf(s.db)
	const n, browseMax, pageLimit = 5000, MaxBrowseLimit, 20

	cases := []struct {
		facet              string
		skip               int  // rows to skip in one chain of steps
		wantSortIndexAtMax bool // the plan for limit MaxBrowseLimit (what SkipBrowse uses) drives from the sort index
		wantSortIndexAtN   bool // the plan for limit n does
	}{
		{facet: "dense", skip: 20_000, wantSortIndexAtMax: true},
		{facet: "mid", skip: 5_000},
		{facet: "sparse", skip: 200},
	}
	for _, c := range cases {
		t.Run(c.facet, func(t *testing.T) {
			q := BrowseQuery{LibraryID: skipPlanLibrary, Level: "work", Facets: map[string][]string{"tags": {c.facet}}, Limit: pageLimit}
			col, kind, desc, defaultDesc := parseBrowseSort(q)
			tally, err := s.browseTallyProbe(ctx, q, "", "work")
			if err != nil {
				t.Fatal(err)
			}
			atMax := shouldDriveFacetFromSortIndex(tally, col, kind, desc, defaultDesc, "work", nil, false, browseMax)
			atN := shouldDriveFacetFromSortIndex(tally, col, kind, desc, defaultDesc, "work", nil, false, n)
			if atMax != c.wantSortIndexAtMax || atN != c.wantSortIndexAtN {
				t.Fatalf("%s (%d of %d match): sort-index plan at limit %d = %v (want %v), at n=%d = %v (want %v)",
					c.facet, tally.total, tally.libTotal, browseMax, atMax, c.wantSortIndexAtMax, n, atN, c.wantSortIndexAtN)
			}
			if got := skipPlanLimit(n); got != browseMax {
				t.Fatalf("SkipBrowse plan limit for n=%d is %d, want %d", n, got, browseMax)
			}
			if got := skipPlanLimit(30); got != 30 {
				t.Fatalf("SkipBrowse plan limit for n=30 is %d, want 30", got)
			}

			// The chain of steps the Service takes to reach the offset, with
			// each plan limit: same cursor, and the time each takes.
			chain := func(planLimit int) (string, time.Duration) {
				var best time.Duration
				var cursor string
				for rep := 0; rep < 3; rep++ {
					start := time.Now()
					cursor = ""
					for done := 0; done < c.skip; {
						step := min(c.skip-done, n)
						sq := q
						sq.Cursor = cursor
						next, skipped, ok, err := s.skipBrowse(ctx, sq, step, planLimit)
						if err != nil || !ok || skipped != step {
							t.Fatalf("skipBrowse(%d, plan %d) = %q %d %v %v", step, planLimit, next, skipped, ok, err)
						}
						cursor, done = next, done+skipped
					}
					if d := time.Since(start); rep == 0 || d < best {
						best = d
					}
				}
				return cursor, best
			}
			curN, tN := chain(n)
			curMax, tMax := chain(browseMax)
			curPage, tPage := chain(pageLimit)
			if curN != curMax || curN != curPage {
				t.Fatalf("cursor differs between plans: n=%q max=%q page=%q", curN, curMax, curPage)
			}
			t.Logf("%s on %s: %d of %d match; skip to %d: plan limit n=%d %v, %d %v, %d %v",
				c.facet, dialect, tally.total, tally.libTotal, c.skip,
				n, tN.Round(time.Millisecond), browseMax, tMax.Round(time.Millisecond), pageLimit, tPage.Round(time.Millisecond))
		})
	}
}
