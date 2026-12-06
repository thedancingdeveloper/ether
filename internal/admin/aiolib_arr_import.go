package admin

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type aiolibArrImportRequest struct {
	Type            string `json:"type"`
	URL             string `json:"url"`
	APIKey          string `json:"api_key"`
	QualityProfile  string `json:"quality_profile,omitempty"`
	QueueSearch     bool   `json:"queue_search,omitempty"`
	DryRun          bool   `json:"dry_run,omitempty"`
	Ongoing         bool   `json:"ongoing,omitempty"`
	IntervalMinutes int    `json:"interval_minutes,omitempty"`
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

	if in.Ongoing && !in.DryRun && h.deps.Config != nil {
		if err := h.upsertArrSyncSource(config.ArrSyncSource{
			ID:              in.Type + "-" + strings.TrimRight(in.URL, "/"),
			Type:            in.Type,
			Name:            strings.ToUpper(in.Type[:1]) + in.Type[1:],
			URL:             strings.TrimRight(in.URL, "/"),
			APIKey:          in.APIKey,
			Enabled:         true,
			IntervalMinutes: in.IntervalMinutes,
			QualityProfile:  in.QualityProfile,
			QueueSearch:     in.QueueSearch,
		}); err != nil {
			h.log.Warn("aiolib arr ongoing sync config save failed", "type", in.Type, "err", err)
		} else if d := h.aiolibDeps(); d != nil && d.ArrSync != nil {
			d.ArrSync.Wake()
		}
	}

	writeJSON(w, http.StatusOK, res)
}

func (h *Handler) upsertArrSyncSource(src config.ArrSyncSource) error {
	if h.deps.Config == nil {
		return nil
	}
	return h.deps.Config.Update(func(c *config.Config) error {
		for i := range c.ArrSync.Sources {
			existing := c.ArrSync.Sources[i]
			if existing.ID == src.ID || (strings.EqualFold(existing.Type, src.Type) && sameProwlarrURL(existing.URL, src.URL)) {
				if src.ID == "" {
					src.ID = existing.ID
				}
				c.ArrSync.Sources[i] = src
				return nil
			}
		}
		c.ArrSync.Sources = append(c.ArrSync.Sources, src)
		return nil
	})
}

type aiolibArrSyncSourceDTO struct {
	config.ArrSyncSource
	EnvManaged bool `json:"envManaged,omitempty"`
}

func (h *Handler) mergedArrSyncSources() []aiolibArrSyncSourceDTO {
	var base config.ArrSync
	if h.deps.Config != nil {
		base = h.deps.Config.Get().ArrSync
	}
	envOnly, envErr := config.MergeArrSyncFromEnv(config.ArrSync{}, os.Getenv)
	envIDs := make(map[string]struct{}, len(envOnly.Sources))
	if envErr == nil {
		for _, s := range envOnly.Sources {
			if s.ID != "" {
				envIDs[s.ID] = struct{}{}
			}
		}
	}

	var sources []config.ArrSyncSource
	if h.deps.Config != nil {
		merged, err := config.MergeArrSyncFromEnv(base, os.Getenv)
		if err != nil {
			h.log.Warn("aiolib arr sync env merge failed", "err", err)
			sources = base.Sources
		} else {
			sources = merged.Sources
		}
	} else if envErr == nil {
		sources = envOnly.Sources
	}

	out := make([]aiolibArrSyncSourceDTO, len(sources))
	for i, s := range sources {
		_, isEnv := envIDs[s.ID]
		out[i] = aiolibArrSyncSourceDTO{
			ArrSyncSource: s,
			EnvManaged:    isEnv,
		}
	}
	return out
}

func (h *Handler) findArrSyncSource(id string) (aiolibArrSyncSourceDTO, bool) {
	id = strings.TrimSpace(id)
	if id == "" {
		return aiolibArrSyncSourceDTO{}, false
	}
	for _, s := range h.mergedArrSyncSources() {
		if s.ID == id {
			return s, true
		}
	}
	return aiolibArrSyncSourceDTO{}, false
}

// GET /api/library/arr/sync
func (h *Handler) handleAIOLibGetArrSync(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.aiolibRequireStore(w); !ok {
		return
	}
	merged := h.mergedArrSyncSources()
	redacted := make([]aiolibArrSyncSourceDTO, len(merged))
	for i, s := range merged {
		s.APIKey = redact(s.APIKey)
		redacted[i] = s
	}
	var status map[string]aiolib.ArrSyncSourceStatus
	if d := h.aiolibDeps(); d != nil && d.ArrSync != nil {
		status = d.ArrSync.Status()
	}
	if status == nil {
		status = map[string]aiolib.ArrSyncSourceStatus{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sources": redacted,
		"status":  status,
	})
}

// POST /api/library/arr/sync/{id}/test
func (h *Handler) handleAIOLibTestArrSync(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	id := r.PathValue("id")
	src, found := h.findArrSyncSource(id)
	if !found {
		writeError(w, http.StatusNotFound, "not_found", "arr sync source not found")
		return
	}
	apiKey := src.ResolveAPIKey(os.Getenv)
	if apiKey == "" {
		writeError(w, http.StatusBadRequest, "validation_error", "API key is not configured for this source")
		return
	}

	opts := aiolib.ArrImportOptions{
		IDResolver: h.aiolibArrIDResolver(),
	}
	if d := h.aiolibDeps(); d != nil && d.ArrHTTPClient != nil {
		opts.HTTPClient = d.ArrHTTPClient
	}

	res, err := aiolib.ImportFromArr(r.Context(), st, aiolib.ArrImportRequest{
		Type:           src.Type,
		URL:            src.URL,
		APIKey:         apiKey,
		QualityProfile: src.QualityProfile,
		QueueSearch:    false,
		DryRun:         true,
	}, opts)
	if err != nil {
		switch {
		case errors.Is(err, aiolib.ErrArrInvalidRequest):
			writeError(w, http.StatusBadRequest, "validation_error", "invalid Sonarr/Radarr parameters")
		case errors.Is(err, aiolib.ErrArrUnauthorized):
			h.log.Warn("aiolib arr sync test unauthorized", "id", src.ID, "type", src.Type)
			writeError(w, http.StatusBadGateway, "arr_auth", "The server rejected the API key. Check the key and try again.")
		case errors.Is(err, aiolib.ErrArrUnreachable):
			h.log.Warn("aiolib arr sync test unreachable", "id", src.ID, "type", src.Type, "err", err)
			writeError(w, http.StatusBadGateway, "arr_unreachable", err.Error())
		default:
			h.log.Warn("aiolib arr sync test failed", "id", src.ID, "type", src.Type, "err", err)
			writeError(w, http.StatusInternalServerError, "internal", "failed to test Sonarr/Radarr connection")
		}
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"ok":                true,
		"id":                src.ID,
		"type":              src.Type,
		"fetched":           res.Fetched,
		"imported":          res.Imported,
		"episodes_imported": res.EpisodesImported,
	})
}

// POST /api/library/arr/sync/{id}/run
func (h *Handler) handleAIOLibRunArrSync(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	id := r.PathValue("id")
	src, found := h.findArrSyncSource(id)
	if !found {
		writeError(w, http.StatusNotFound, "not_found", "arr sync source not found")
		return
	}
	apiKey := src.ResolveAPIKey(os.Getenv)
	if apiKey == "" {
		writeError(w, http.StatusBadRequest, "validation_error", "API key is not configured for this source")
		return
	}

	var (
		res    aiolib.ArrImportResult
		err    error
		status *aiolib.ArrSyncSourceStatus
	)
	if d := h.aiolibDeps(); d != nil && d.ArrSync != nil {
		res, err = d.ArrSync.SyncSource(r.Context(), aiolib.ArrSyncSourceConfig{
			ID:             src.ID,
			Type:           src.Type,
			Name:           src.Name,
			URL:            src.URL,
			APIKey:         apiKey,
			Enabled:        src.Enabled,
			Interval:       src.EffectiveInterval(),
			QualityProfile: src.QualityProfile,
			QueueSearch:    src.QueueSearch,
		})
		if stMap := d.ArrSync.Status(); stMap != nil {
			if cur, exists := stMap[src.ID]; exists {
				status = &cur
			}
		}
	} else {
		opts := aiolib.ArrImportOptions{
			IDResolver: h.aiolibArrIDResolver(),
		}
		if d := h.aiolibDeps(); d != nil && d.ArrHTTPClient != nil {
			opts.HTTPClient = d.ArrHTTPClient
		}
		res, err = aiolib.ImportFromArr(r.Context(), st, aiolib.ArrImportRequest{
			Type:           src.Type,
			URL:            src.URL,
			APIKey:         apiKey,
			QualityProfile: src.QualityProfile,
			QueueSearch:    src.QueueSearch,
			DryRun:         false,
		}, opts)
		if err == nil && src.QueueSearch && res.Queued > 0 {
			h.aiolibWakeWorker()
		}
	}

	if err != nil {
		switch {
		case errors.Is(err, aiolib.ErrArrInvalidRequest):
			writeError(w, http.StatusBadRequest, "validation_error", "invalid Sonarr/Radarr parameters")
		case errors.Is(err, aiolib.ErrArrUnauthorized):
			h.log.Warn("aiolib arr sync run unauthorized", "id", src.ID, "type", src.Type)
			writeError(w, http.StatusBadGateway, "arr_auth", "The server rejected the API key. Check the key and try again.")
		case errors.Is(err, aiolib.ErrArrUnreachable):
			h.log.Warn("aiolib arr sync run unreachable", "id", src.ID, "type", src.Type, "err", err)
			writeError(w, http.StatusBadGateway, "arr_unreachable", err.Error())
		default:
			h.log.Warn("aiolib arr sync run failed", "id", src.ID, "type", src.Type, "err", err)
			writeError(w, http.StatusInternalServerError, "internal", "failed to sync from Sonarr/Radarr")
		}
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"result": res,
		"status": status,
	})
}

type aiolibArrSyncPutRequest struct {
	Sources []config.ArrSyncSource `json:"sources"`
}

// PUT /api/library/arr/sync
func (h *Handler) handleAIOLibPutArrSync(w http.ResponseWriter, r *http.Request) {
	if _, ok := h.aiolibRequireStore(w); !ok {
		return
	}
	if h.deps.Config == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "config store unavailable")
		return
	}
	var in aiolibArrSyncPutRequest
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}

	prev := h.deps.Config.Get().ArrSync
	next := config.ArrSync{Sources: make([]config.ArrSyncSource, len(in.Sources))}
	var fieldErrs []FieldError
	for i, s := range in.Sources {
		s.Type = strings.ToLower(strings.TrimSpace(s.Type))
		s.URL = strings.TrimRight(strings.TrimSpace(s.URL), "/")
		s.QualityProfile = strings.TrimSpace(s.QualityProfile)
		s.EnvRef = strings.TrimSpace(s.EnvRef)
		if s.APIKey == RedactedSecret {
			var prevKey string
			var sameTarget bool
			for _, ps := range prev.Sources {
				if (s.ID != "" && s.ID == ps.ID) || (s.ID == "" && strings.EqualFold(s.Type, ps.Type) && sameProwlarrURL(s.URL, ps.URL)) {
					prevKey = ps.APIKey
					sameTarget = sameProwlarrURL(s.URL, ps.URL)
					break
				}
			}
			if sameTarget && prevKey != "" {
				s.APIKey = prevKey
			} else {
				fieldErrs = append(fieldErrs, FieldError{
					Field:   "sources[" + strconv.Itoa(i) + "].apiKey",
					Message: "re-enter API key when changing URL",
				})
				s.APIKey = ""
			}
		}
		if s.ID == "" && s.Type != "" && s.URL != "" {
			s.ID = s.Type + "-" + s.URL
		}
		next.Sources[i] = s
	}
	if len(fieldErrs) > 0 {
		writeValidationError(w, fieldErrs)
		return
	}
	if err := config.ValidateArrSync(next, os.Getenv); err != nil {
		writeError(w, http.StatusBadRequest, "validation_error", err.Error())
		return
	}

	if err := h.deps.Config.Update(func(c *config.Config) error {
		c.ArrSync = next
		return nil
	}); err != nil {
		h.log.Warn("aiolib arr sync save failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to save arr sync configuration")
		return
	}

	if d := h.aiolibDeps(); d != nil && d.ArrSync != nil {
		d.ArrSync.Wake()
	}

	redacted := make([]config.ArrSyncSource, len(next.Sources))
	for i, s := range next.Sources {
		s.APIKey = redact(s.APIKey)
		redacted[i] = s
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sources": redacted,
	})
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
