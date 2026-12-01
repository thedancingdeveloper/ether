package admin

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
)

type aiolibArrImportRequest struct {
	Type           string `json:"type"`
	URL            string `json:"url"`
	APIKey         string `json:"api_key"`
	QualityProfile string `json:"quality_profile,omitempty"`
	QueueSearch    bool   `json:"queue_search,omitempty"`
	DryRun         bool   `json:"dry_run,omitempty"`
}

// POST /api/library/import/arr
func (h *Handler) handleAIOLibImportArr(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	var in aiolibArrImportRequest
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}

	in.Type = strings.ToLower(strings.TrimSpace(in.Type))
	in.URL = strings.TrimSpace(in.URL)
	in.APIKey = strings.TrimSpace(in.APIKey)
	in.QualityProfile = strings.TrimSpace(in.QualityProfile)

	var fieldErrs []FieldError
	if !aiolib.ValidateArrType(in.Type) {
		fieldErrs = append(fieldErrs, FieldError{Field: "type", Message: "must be sonarr or radarr"})
	}
	if _, err := aiolib.NormalizeArrBaseURL(in.URL); err != nil {
		fieldErrs = append(fieldErrs, FieldError{Field: "url", Message: "must be a valid http(s) base URL"})
	}
	if in.APIKey == "" {
		fieldErrs = append(fieldErrs, FieldError{Field: "api_key", Message: "api_key is required"})
	}
	if len(fieldErrs) > 0 {
		writeValidationError(w, fieldErrs)
		return
	}

	opts := aiolib.ArrImportOptions{
		IDResolver: h.aiolibArrIDResolver(),
	}
	if d := h.aiolibDeps(); d != nil && d.ArrHTTPClient != nil {
		opts.HTTPClient = d.ArrHTTPClient
	}

	res, err := aiolib.ImportFromArr(r.Context(), st, aiolib.ArrImportRequest{
		Type:           in.Type,
		URL:            in.URL,
		APIKey:         in.APIKey,
		QualityProfile: in.QualityProfile,
		QueueSearch:    in.QueueSearch,
		DryRun:         in.DryRun,
	}, opts)
	if err != nil {
		switch {
		case errors.Is(err, aiolib.ErrArrInvalidRequest):
			writeError(w, http.StatusBadRequest, "validation_error", "invalid Sonarr/Radarr import parameters")
		case errors.Is(err, aiolib.ErrArrUnauthorized):
			h.log.Warn("aiolib arr import unauthorized", "type", in.Type)
			writeError(w, http.StatusBadGateway, "arr_auth", "The server rejected the API key. Check the key and try again.")
		case errors.Is(err, aiolib.ErrArrUnreachable):
			h.log.Warn("aiolib arr import unreachable", "type", in.Type, "err", err)
			writeError(w, http.StatusBadGateway, "arr_unreachable", err.Error())
		default:
			h.log.Warn("aiolib arr import failed", "type", in.Type, "err", err)
			writeError(w, http.StatusInternalServerError, "internal", "failed to import from Sonarr/Radarr")
		}
		return
	}

	if in.QueueSearch && !in.DryRun && res.Queued > 0 {
		h.aiolibWakeWorker()
	}

	writeJSON(w, http.StatusOK, res)
}

type arrExternalIDLookup interface {
	ByExternalID(ctx context.Context, source, id string) (*core.Title, error)
}

type arrExternalIDTypedLookup interface {
	ByExternalIDForType(ctx context.Context, source, id string, typ core.MediaType) (*core.Title, error)
}

func (h *Handler) aiolibArrIDResolver() aiolib.ArrIDResolver {
	if d := h.aiolibDeps(); d != nil && d.ArrIDResolver != nil {
		return d.ArrIDResolver
	}
	if h.deps.CatalogHelper == nil {
		return nil
	}
	typed, hasTyped := h.deps.CatalogHelper.(arrExternalIDTypedLookup)
	plain, hasPlain := h.deps.CatalogHelper.(arrExternalIDLookup)
	imdbExt, hasIMDB := h.deps.CatalogHelper.(CatalogExternal)
	if !hasTyped && !hasPlain && !hasIMDB {
		return nil
	}
	return func(ctx context.Context, mediaType string, tvdbID int64, imdbID string) (int64, int64, bool, error) {
		wantType := core.TypeMovie
		if mediaType == aiolib.MediaShow {
			wantType = core.TypeShow
		}
		lookup := func(source, id string) (*core.Title, bool) {
			if hasTyped {
				if t, err := typed.ByExternalIDForType(ctx, source, id, wantType); err == nil && t != nil {
					return t, true
				}
			}
			if hasPlain {
				if t, err := plain.ByExternalID(ctx, source, id); err == nil && t != nil && t.Type == wantType {
					return t, true
				}
			}
			return nil, false
		}
		if tvdbID > 0 {
			if t, ok := lookup("tvdb", strconv.FormatInt(tvdbID, 10)); ok && t.Key.Valid() {
				return int64(t.Key), t.IDs.TMDB, true, nil
			}
		}
		if imdbID != "" {
			if t, ok := lookup("imdb", imdbID); ok && t.Key.Valid() {
				return int64(t.Key), t.IDs.TMDB, true, nil
			}
			if hasIMDB {
				for _, t := range imdbExt.TitlesByIMDB(ctx, []string{imdbID}) {
					if t.Type == wantType && t.Key.Valid() {
						return int64(t.Key), t.IDs.TMDB, true, nil
					}
				}
			}
		}
		return 0, 0, false, nil
	}
}
