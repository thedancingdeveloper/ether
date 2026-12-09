package admin

import (
	"context"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/wantedexport"
)

// WantedExportEnv names the environment variable holding the scoped,
// read-only bearer token for the wanted export endpoints.
const WantedExportEnv = "ETHER_WANTED_EXPORT_TOKEN"

// WantedExporter backs GET /api/admin/wanted/export*. Every read is local
// (database and in-memory pins); none searches an indexer.
type WantedExporter interface {
	LibraryItems(ctx context.Context, media string) ([]wantedexport.Item, error)
	Catalogue(ctx context.Context, media, cursor string, limit int) ([]wantedexport.Item, string, error)
	Episodes(ctx context.Context, tvdbID, tmdbID int64) (*wantedexport.Series, error)
}

const (
	wantedExportPath         = "/api/admin/wanted/export"
	wantedExportEpisodesPath = "/api/admin/wanted/export/episodes"
	wantedExportDefaultLimit = 500
)

func (h *Handler) wantedExportRoutes(mux *route.Mux) {
	mux.HandleFunc(wantedExportPath, h.requireWantedExport(h.wantedExport))
	mux.HandleFunc(wantedExportEpisodesPath, h.requireWantedExport(h.wantedExportEpisodes))
}

// requireWantedExport admits GET requests carrying the scoped export token
// or normal owner/administrator credentials. The scoped token is checked
// here only, so it opens these two read-only endpoints and nothing else.
func (h *Handler) requireWantedExport(next http.HandlerFunc) http.HandlerFunc {
	owner := h.requireAuth(next)
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "the wanted export is read-only; use GET")
			return
		}
		if want := h.deps.WantedExportToken; want != "" {
			if got := tokenFromRequest(r); got != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1 {
				next(w, r)
				return
			}
		}
		owner(w, r)
	}
}

func wantedMedia(r *http.Request) (string, bool) {
	switch m := r.URL.Query().Get("media"); m {
	case "", "movie", "tv":
		return m, true
	}
	return "", false
}

func (h *Handler) wantedExport(w http.ResponseWriter, r *http.Request) {
	exp := h.deps.WantedExport
	if exp == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "the wanted export is not available on this server")
		return
	}
	q := r.URL.Query()
	media, ok := wantedMedia(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "invalid_media", "media must be movie or tv")
		return
	}
	if o := q.Get("order"); o != "" && o != "popularity" {
		writeError(w, http.StatusBadRequest, "invalid_order", "order must be popularity")
		return
	}
	limit := wantedExportDefaultLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be a positive number")
			return
		}
		limit = min(n, wantedexport.MaxLimit)
	}
	cursor := q.Get("cursor")
	switch q.Get("source") {
	case "", "libraries":
		offset, err := decodeOffsetCursor(cursor)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "cursor is not valid")
			return
		}
		items, err := exp.LibraryItems(r.Context(), media)
		if err != nil {
			h.log.ErrorContext(r.Context(), "admin: wanted export libraries", "err", err)
			writeError(w, http.StatusInternalServerError, "export_failed", "couldn't read the library export")
			return
		}
		page, next := items[min(offset, len(items)):], ""
		if len(page) > limit {
			page, next = page[:limit], encodeOffsetCursor(offset+limit)
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": page, "next_cursor": next})
	case "catalogue", "catalog":
		items, next, err := exp.Catalogue(r.Context(), media, cursor, limit)
		if errors.Is(err, wantedexport.ErrBadCursor) {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "cursor is not valid")
			return
		}
		if err != nil {
			h.log.ErrorContext(r.Context(), "admin: wanted export catalogue", "err", err)
			writeError(w, http.StatusInternalServerError, "export_failed", "couldn't read the catalogue export")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next})
	default:
		writeError(w, http.StatusBadRequest, "invalid_source", "source must be libraries or catalogue")
	}
}

func (h *Handler) wantedExportEpisodes(w http.ResponseWriter, r *http.Request) {
	exp := h.deps.WantedExport
	if exp == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "the wanted export is not available on this server")
		return
	}
	id := func(name string) (int64, bool) {
		v := r.URL.Query().Get(name)
		if v == "" {
			return 0, true
		}
		n, err := strconv.ParseInt(v, 10, 64)
		return n, err == nil && n > 0
	}
	tvdb, ok1 := id("tvdb_id")
	tmdb, ok2 := id("tmdb_id")
	if !ok1 || !ok2 || (tvdb == 0 && tmdb == 0) {
		writeError(w, http.StatusBadRequest, "invalid_id", "give a positive tvdb_id or tmdb_id")
		return
	}
	series, err := exp.Episodes(r.Context(), tvdb, tmdb)
	if err != nil {
		h.log.ErrorContext(r.Context(), "admin: wanted export episodes", "err", err)
		writeError(w, http.StatusInternalServerError, "export_failed", "couldn't read the series episodes")
		return
	}
	if series == nil {
		writeError(w, http.StatusNotFound, "not_found", "the catalogue doesn't hold this series")
		return
	}
	writeJSON(w, http.StatusOK, series)
}

const offsetCursorPrefix = "o:"

func encodeOffsetCursor(n int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(offsetCursorPrefix + strconv.Itoa(n)))
}

func decodeOffsetCursor(s string) (int, error) {
	if s == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return 0, err
	}
	v, ok := strings.CutPrefix(string(raw), offsetCursorPrefix)
	if !ok {
		return 0, errors.New("bad cursor")
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return 0, errors.New("bad cursor")
	}
	return n, nil
}
