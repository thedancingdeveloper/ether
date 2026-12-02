package experience

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// virtualLibrary is a plugin library of size rows that exist only as numbers,
// so the budget tests can walk hundreds of thousands of rows cheaply. Its
// cursor is the offset. It counts what a request reads: keys passed by
// SkipBrowse and full rows returned by Browse.
type virtualLibrary struct {
	*levelFake
	size    int
	rev     uint64
	decline bool // SkipBrowse answers ok=false (a sort the key skip leaves to Browse)
	// onBrowse, when set, runs before each Browse and may fail it.
	onBrowse func() error

	skipped int
	loaded  int
}

func (v *virtualLibrary) Browse(_ context.Context, _ core.Library, _ frontend.ItemQuery, cursor string, limit int) (PluginBrowsePage, error) {
	if v.onBrowse != nil {
		if err := v.onBrowse(); err != nil {
			return PluginBrowsePage{}, err
		}
	}
	start, _ := strconv.Atoi(cursor)
	end := min(start+limit, v.size)
	items := make([]core.Title, 0, end-start)
	for i := start; i < end; i++ {
		items = append(items, core.Title{Key: core.RatingKey(1_000_000 + i), Type: core.TypeSeason, KindLevel: "album", Title: strconv.Itoa(i)})
	}
	v.loaded += len(items)
	page := PluginBrowsePage{Items: items, Total: v.size, TotalExact: true}
	if end < v.size {
		page.NextCursor = strconv.Itoa(end)
	}
	return page, nil
}

func (v *virtualLibrary) SkipBrowse(_ context.Context, _ core.Library, _ frontend.ItemQuery, cursor string, n int) (string, int, bool, error) {
	if v.decline {
		return "", 0, false, nil
	}
	start, _ := strconv.Atoi(cursor)
	end := min(start+n, v.size)
	v.skipped += end - start
	if end >= v.size {
		return "", end - start, true, nil
	}
	return strconv.Itoa(end), end - start, true, nil
}

func (v *virtualLibrary) CatalogRevision(context.Context) (uint64, bool) { return v.rev, true }

func newVirtualService(t *testing.T, v *virtualLibrary) *Service {
	t.Helper()
	v.levelFake = newLevelFake()
	s := newGateService(t, v.levelFake)
	s.d.PluginLibraries = v
	return s
}

func readDeepPage(s *Service, offset int) (core.Page, error) {
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	q := frontend.ItemQuery{Level: "album", Limit: 20, Offset: offset}
	return s.readPluginLibraryItems(frontend.WithPageScanRetry(context.Background()), &core.User{ID: 5}, lib, q, nil)
}

// A frontend that does not retry a spent budget keeps the unbounded walk:
// the page arrives in one request, as before budgets existed.
func TestDeepPageUnboundedWithoutRetryingFrontend(t *testing.T) {
	const offset = 12_000
	v := &virtualLibrary{size: 30_000, rev: 1, decline: true}
	s := newVirtualService(t, v)
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	page, err := s.readPluginLibraryItems(context.Background(), &core.User{ID: 5}, lib, frontend.ItemQuery{Level: "album", Limit: 20, Offset: offset}, nil)
	if err != nil {
		t.Fatalf("err = %v, want the page in one request", err)
	}
	wantDeepPage(t, page, offset)
}

func wantDeepPage(t *testing.T, page core.Page, offset int) {
	t.Helper()
	if len(page.Items) != 20 || page.Items[0].Title != strconv.Itoa(offset) || page.Items[19].Title != strconv.Itoa(offset+19) {
		t.Fatalf("page at %d = %d items starting %q, want 20 starting %d", offset, len(page.Items), firstTitle(page), offset)
	}
}

func firstTitle(p core.Page) string {
	if len(p.Items) == 0 {
		return ""
	}
	return p.Items[0].Title
}

// The deepest measured page, 21,600, is reached by key alone in one request.
func TestDeepPageKeyOnlySkipFinishesInOneRequest(t *testing.T) {
	v := &virtualLibrary{size: 30_000, rev: 1}
	s := newVirtualService(t, v)
	page, err := readDeepPage(s, 21_600)
	if err != nil {
		t.Fatalf("skip to 21,600: %v", err)
	}
	wantDeepPage(t, page, 21_600)
	if v.skipped != 21_600 || v.loaded != 20 {
		t.Fatalf("skipped %d by key and loaded %d in full, want 21600 and 20", v.skipped, v.loaded)
	}
}

// A key-only skip past its budget stops with the retryable error, keeps its
// checkpoint, and the next request finishes from it.
func TestDeepPageKeyOnlySkipStopsAtBudgetAndResumes(t *testing.T) {
	size := pluginSkipRowBudget + 40_000
	offset := pluginSkipRowBudget + 20_000
	v := &virtualLibrary{size: size, rev: 1}
	s := newVirtualService(t, v)
	_, err := readDeepPage(s, offset)
	if !errors.Is(err, frontend.ErrPageScanBudget) {
		t.Fatalf("first request err = %v, want ErrPageScanBudget", err)
	}
	if v.skipped != pluginSkipRowBudget {
		t.Fatalf("first request skipped %d rows, want the budget %d", v.skipped, pluginSkipRowBudget)
	}
	page, err := readDeepPage(s, offset)
	if err != nil {
		t.Fatalf("retry: %v", err)
	}
	wantDeepPage(t, page, offset)
	if v.skipped != offset {
		t.Fatalf("both requests skipped %d rows in total, want %d (the retry resumed)", v.skipped, offset)
	}
}

// The Browse fallback (a skip declined) stops at its budget with the error;
// the retry resumes from the checkpoint and finishes.
func TestDeepPageFallbackWalkStopsAtBudgetAndResumes(t *testing.T) {
	const offset = 12_000
	v := &virtualLibrary{size: 30_000, rev: 1, decline: true}
	s := newVirtualService(t, v)
	_, err := readDeepPage(s, offset)
	if !errors.Is(err, frontend.ErrPageScanBudget) {
		t.Fatalf("first request err = %v, want ErrPageScanBudget", err)
	}
	if v.loaded != pluginFallbackRowBudget {
		t.Fatalf("first request loaded %d rows, want the budget %d", v.loaded, pluginFallbackRowBudget)
	}
	loaded := v.loaded
	if _, err = readDeepPage(s, offset); !errors.Is(err, frontend.ErrPageScanBudget) {
		t.Fatalf("second request err = %v, want ErrPageScanBudget", err)
	}
	if v.loaded-loaded != pluginFallbackRowBudget {
		t.Fatalf("second request loaded %d rows, want %d: it did not resume from the checkpoint", v.loaded-loaded, pluginFallbackRowBudget)
	}
	loaded = v.loaded
	page, err := readDeepPage(s, offset)
	if err != nil {
		t.Fatalf("third request: %v", err)
	}
	wantDeepPage(t, page, offset)
	if got := v.loaded - loaded; got != offset-2*pluginFallbackRowBudget+20 {
		t.Fatalf("third request loaded %d rows, want %d", got, offset-2*pluginFallbackRowBudget+20)
	}
}

// A request that has to walk at most one budget of rows never errors, at the
// exact edge too.
func TestDeepPageFallbackWalkAtBudgetEdgeSucceeds(t *testing.T) {
	v := &virtualLibrary{size: 30_000, rev: 1, decline: true}
	s := newVirtualService(t, v)
	page, err := readDeepPage(s, pluginFallbackRowBudget)
	if err != nil {
		t.Fatalf("offset equal to the budget: %v", err)
	}
	wantDeepPage(t, page, pluginFallbackRowBudget)
}

// A cold deep request converges within ceil(offset/budget) requests, and when
// the catalogue changes once between retries it restarts and still converges:
// within the requests spent before the change plus a full cold walk.
func TestDeepPageConvergesWithinBoundedRetries(t *testing.T) {
	const offset = 21_600
	budget := pluginFallbackRowBudget
	cold := (offset + budget - 1) / budget // requests a cold walk needs: 5
	for _, changeAfter := range []int{0, 1, 3, cold - 1} {
		v := &virtualLibrary{size: 30_000, rev: 1, decline: true}
		s := newVirtualService(t, v)
		maxLoad := 0
		attempts := 0
		changed := changeAfter == 0 // 0: the catalogue never changes
		var page core.Page
		for {
			attempts++
			if attempts > changeAfter+cold {
				t.Fatalf("changeAfter=%d: still no page after %d requests, bound is %d", changeAfter, attempts-1, changeAfter+cold)
			}
			before := v.loaded
			p, err := readDeepPage(s, offset)
			maxLoad = max(maxLoad, v.loaded-before)
			if err == nil {
				page = p
				break
			}
			if !errors.Is(err, frontend.ErrPageScanBudget) {
				t.Fatalf("changeAfter=%d: %v", changeAfter, err)
			}
			if !changed && attempts == changeAfter {
				v.rev++ // the catalogue changed between two retries
				changed = true
			}
		}
		wantDeepPage(t, page, offset)
		if maxLoad > budget+20 {
			t.Fatalf("changeAfter=%d: a request loaded %d rows, over the budget %d (+ the 20-row page)", changeAfter, maxLoad, budget)
		}
		t.Logf("changeAfter=%d: converged in %d requests (bound %d)", changeAfter, attempts, changeAfter+cold)
		if changeAfter == 0 && attempts != cold {
			t.Fatalf("no change: converged in %d requests, want %d", attempts, cold)
		}
	}
}

// A cancelled request returns the context error, never the budget error.
func TestDeepPageContextCancelStillReturnsContextError(t *testing.T) {
	v := &virtualLibrary{size: 30_000, rev: 1, decline: true}
	s := newVirtualService(t, v)
	ctx, cancel := context.WithCancel(frontend.WithPageScanRetry(context.Background()))
	v.onBrowse = func() error {
		cancel()
		return ctx.Err()
	}
	lib := core.Library{ID: 7, Source: core.LibraryPlugin}
	_, err := s.readPluginLibraryItems(ctx, &core.User{ID: 5}, lib, frontend.ItemQuery{Level: "album", Limit: 20, Offset: 12_000}, nil)
	if !errors.Is(err, context.Canceled) || errors.Is(err, frontend.ErrPageScanBudget) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}
