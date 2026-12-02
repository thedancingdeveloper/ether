package plex

import (
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// A deep library page that spent its request budget is a retryable 503, not
// an empty container and not a 500.
func TestPlexPageScanBudgetIsRetryable503(t *testing.T) {
	s := &Server{log: slog.Default()}
	w := httptest.NewRecorder()
	s.writeErr(w, httptest.NewRequest(http.MethodGet, "/", nil), fmt.Errorf("page: %w", frontend.ErrPageScanBudget))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("writeErr status = %d, want 503", w.Code)
	}
	if got := w.Header().Get("Retry-After"); got != pageScanBudgetRetryAfter {
		t.Fatalf("Retry-After = %q, want %q", got, pageScanBudgetRetryAfter)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
}

// The section listing route carries the budget error to that answer.
func TestPlexSectionListingPageScanBudget(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	f.catalog.browseErr = frontend.ErrPageScanBudget
	w := f.get(t, "/library/sections/1/all?X-Plex-Container-Start=21600&X-Plex-Container-Size=50")
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != pageScanBudgetRetryAfter {
		t.Fatalf("section listing = %d Retry-After=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body.String())
	}
	f.catalog.browseErr = nil
	if w := f.get(t, "/library/sections/1/all?X-Plex-Container-Start=0&X-Plex-Container-Size=50"); w.Code != http.StatusOK {
		t.Fatalf("section listing after the error cleared = %d", w.Code)
	}
}
