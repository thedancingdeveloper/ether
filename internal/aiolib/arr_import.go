package aiolib

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/egress"
	"github.com/braedonsaunders/ether/internal/httpclient"
)

// Supported Arr source types for one-way library import.
const (
	ArrTypeSonarr = "sonarr"
	ArrTypeRadarr = "radarr"
)

const (
	defaultArrTimeout             = 30 * time.Second
	defaultArrFailedRetryCooldown = 24 * time.Hour
	maxArrBodyBytes               = 32 << 20 // 32 MiB — accommodates large Sonarr/Radarr libraries safely
	maxArrWarnings                = 100
	arrProgressLogInterval        = 100
)

// Sentinel errors returned by ImportFromArr so HTTP handlers can map upstream
// failures cleanly without leaking credentials or raw transport details.
var (
	ErrArrInvalidRequest = errors.New("aiolib: invalid arr import request")
	ErrArrUnauthorized   = errors.New("aiolib: arr api key rejected")
	ErrArrUnreachable    = errors.New("aiolib: arr server unreachable")
)

// ArrImportRequest configures one-way migration from a Sonarr or Radarr v3
// instance. APIKey is sent solely via the X-Api-Key header and is never logged,
// echoed in errors, or persisted.
type ArrImportRequest struct {
	Type           string `json:"type"`
	URL            string `json:"url"`
	APIKey         string `json:"api_key"`
	QualityProfile string `json:"quality_profile,omitempty"`
	QueueSearch    bool   `json:"queue_search,omitempty"`
	DryRun         bool   `json:"dry_run,omitempty"`
}

// ArrIDResolver optionally maps an external ID (TVDB or IMDb) to a catalog key
// and TMDB ID when Sonarr or Radarr omits tmdbId.
type ArrIDResolver func(ctx context.Context, mediaType string, tvdbID int64, imdbID string) (catalogKey int64, tmdbID int64, ok bool, err error)

// ArrImportOptions carries optional dependencies for ImportFromArr.
type ArrImportOptions struct {
	// HTTPClient overrides the outbound client (e.g. for tests). When nil,
	// Ether's direct egress client is used with cross-host redirect protection.
	HTTPClient *http.Client

	// IDResolver optionally resolves missing TMDB IDs from TVDB or IMDb IDs.
	IDResolver ArrIDResolver

	// Logger overrides the logger. Nil uses slog.Default().
	Logger *slog.Logger

	// OwnershipTags overrides the keep-local / ether-stream tag labels.
	OwnershipTags ArrOwnershipTags
}

// ArrImportItem describes one movie or show imported (or planned in dry-run).
type ArrImportItem struct {
	CatalogKey        int64  `json:"catalog_key"`
	MediaType         string `json:"media_type"`
	Title             string `json:"title"`
	Year              int    `json:"year,omitempty"`
	TMDBID            int64  `json:"tmdb_id"`
	TVDBID            int64  `json:"tvdb_id,omitempty"`
	Created           bool   `json:"created"`
	EpisodesTotal     int    `json:"episodes_total,omitempty"`
	EpisodesMonitored int    `json:"episodes_monitored,omitempty"`
	Queued            int    `json:"queued,omitempty"`
}

// ArrImportResult summarizes a one-way Sonarr or Radarr library import.
type ArrImportResult struct {
	Type               string `json:"type"`
	DryRun             bool   `json:"dry_run"`
	QualityProfile     string `json:"quality_profile,omitempty"`
	Fetched            int    `json:"fetched"`
	Imported           int    `json:"imported"`
	Created            int    `json:"created"`
	Updated            int    `json:"updated"`
	EpisodesImported   int    `json:"episodes_imported"`
	EpisodesMonitored  int    `json:"episodes_monitored"`
	Queued             int    `json:"queued"`
	SkippedUnmonitored int    `json:"skipped_unmonitored"`
	SkippedMissingID   int    `json:"skipped_missing_id"`
	SkippedKeepLocal   int    `json:"skipped_keep_local,omitempty"`
	// Preserved counts titles Ether already manages whose Arr state (tags,
	// HasFile) was refreshed while they were unmonitored or keep-local in
	// the Arr app. Their AIO Library monitoring is left as it was.
	Preserved int             `json:"preserved,omitempty"`
	Warnings  []string        `json:"warnings,omitempty"`
	Items     []ArrImportItem `json:"items"`
}

// ValidateArrType reports whether t is a supported Arr application type.
func ValidateArrType(t string) bool {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case ArrTypeSonarr, ArrTypeRadarr:
		return true
	}
	return false
}

// NormalizeArrBaseURL validates and normalizes a Sonarr/Radarr base URL.
// It rejects non-HTTP(S) schemes, missing hosts, embedded credentials, query
// strings, and fragments.
func NormalizeArrBaseURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return nil, fmt.Errorf("%w: url is required", ErrArrInvalidRequest)
	}
	base, err := url.Parse(trimmed)
	if err != nil || base.Host == "" || (base.Scheme != "http" && base.Scheme != "https") || base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return nil, fmt.Errorf("%w: url must be an HTTP(S) base URL without credentials, query, or fragment", ErrArrInvalidRequest)
	}
	return base, nil
}

// ImportFromArr performs a one-way import of monitored titles (and, for Sonarr,
// episodes) from a Radarr or Sonarr v3 API into store. Re-running the same
// import is idempotent across library_monitors, library_episode_monitors, and
// validation_queue.
func ImportFromArr(ctx context.Context, st *Store, req ArrImportRequest, opts ArrImportOptions) (ArrImportResult, error) {
	if st == nil {
		return ArrImportResult{}, errors.New("aiolib: store required")
	}
	appType := strings.ToLower(strings.TrimSpace(req.Type))
	if !ValidateArrType(appType) {
		return ArrImportResult{}, fmt.Errorf("%w: type must be %q or %q", ErrArrInvalidRequest, ArrTypeSonarr, ArrTypeRadarr)
	}
	base, err := NormalizeArrBaseURL(req.URL)
	if err != nil {
		return ArrImportResult{}, err
	}
	apiKey := strings.TrimSpace(req.APIKey)
	if apiKey == "" {
		return ArrImportResult{}, fmt.Errorf("%w: api_key is required", ErrArrInvalidRequest)
	}
	profile := strings.TrimSpace(req.QualityProfile)
	cl := arrHTTPClient(opts.HTTPClient, base)
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}

	started := time.Now()
	log.Info("aiolib: arr import started",
		"type", appType,
		"host", base.Host,
		"dry_run", req.DryRun,
		"queue_search", req.QueueSearch,
	)

	res := ArrImportResult{
		Type:           appType,
		DryRun:         req.DryRun,
		QualityProfile: profile,
		Items:          []ArrImportItem{},
	}

	tags := &arrTagResolver{ctx: ctx, cl: cl, appType: appType, baseURL: base.String(), apiKey: apiKey, tags: opts.OwnershipTags}
	var importErr error
	switch appType {
	case ArrTypeRadarr:
		importErr = importRadarr(ctx, st, cl, base.String(), apiKey, profile, req.QueueSearch, req.DryRun, opts.IDResolver, tags, log, &res)
	case ArrTypeSonarr:
		importErr = importSonarr(ctx, st, cl, base.String(), apiKey, profile, req.QueueSearch, req.DryRun, opts.IDResolver, tags, log, &res)
	}
	durMS := time.Since(started).Milliseconds()
	if importErr != nil {
		log.Warn("aiolib: arr import failed",
			"type", appType,
			"host", base.Host,
			"dry_run", req.DryRun,
			"duration_ms", durMS,
			"err", importErr,
		)
		return ArrImportResult{}, importErr
	}
	log.Info("aiolib: arr import completed",
		"type", appType,
		"host", base.Host,
		"dry_run", req.DryRun,
		"fetched", res.Fetched,
		"imported", res.Imported,
		"created", res.Created,
		"updated", res.Updated,
		"episodes_imported", res.EpisodesImported,
		"episodes_monitored", res.EpisodesMonitored,
		"queued", res.Queued,
		"skipped_unmonitored", res.SkippedUnmonitored,
		"skipped_missing_id", res.SkippedMissingID,
		"warnings", len(res.Warnings),
		"duration_ms", durMS,
	)
	return res, nil
}

// arrHTTPClient returns the client to use for Arr API calls. When the caller
// does not inject a custom client, it builds an egress-aware client that strips
// X-Api-Key on any cross-host redirect so credentials never leak to third parties.
func arrHTTPClient(custom *http.Client, base *url.URL) *http.Client {
	if custom != nil {
		return custom
	}
	cl := egress.Client(egress.CapDirect, defaultArrTimeout)
	origCheck := cl.CheckRedirect
	cl.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if origCheck != nil {
			if err := origCheck(req, via); err != nil {
				return err
			}
		} else if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if !sameArrOrigin(req.URL, base) {
			req.Header.Del("X-Api-Key")
		}
		return nil
	}
	return cl
}

func sameArrOrigin(a, b *url.URL) bool {
	if a == nil || b == nil {
		return false
	}
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func arrDisplayName(appType string) string {
	if appType == ArrTypeSonarr {
		return "Sonarr"
	}
	return "Radarr"
}

// arrGET performs one authenticated GET against a Sonarr or Radarr v3 endpoint.
// Transport and status errors are intentionally generic and never echo apiKey
// or full URLs containing credentials.
func arrGET(ctx context.Context, cl *http.Client, appType, rawURL, apiKey, what string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: could not build %s %s request", ErrArrUnreachable, arrDisplayName(appType), what)
	}
	req.Header.Set("X-Api-Key", apiKey)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", httpclient.UserAgent())

	resp, err := cl.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("%w: %s %s request timed out", ErrArrUnreachable, arrDisplayName(appType), what)
		}
		return nil, fmt.Errorf("%w: %s %s request failed", ErrArrUnreachable, arrDisplayName(appType), what)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w: %s rejected the API key (HTTP %d)", ErrArrUnauthorized, arrDisplayName(appType), resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %s %s returned HTTP %d", ErrArrUnreachable, arrDisplayName(appType), what, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxArrBodyBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: reading %s %s response failed", ErrArrUnreachable, arrDisplayName(appType), what)
	}
	if len(data) > maxArrBodyBytes {
		return nil, fmt.Errorf("%w: %s %s response exceeds limit", ErrArrUnreachable, arrDisplayName(appType), what)
	}
	return data, nil
}

func appendArrWarning(res *ArrImportResult, msg string) {
	if len(res.Warnings) < maxArrWarnings {
		res.Warnings = append(res.Warnings, msg)
	}
}

// ---- Radarr ----

type radarrMovie struct {
	ID              int64   `json:"id"`
	Title           string  `json:"title"`
	Year            int     `json:"year"`
	TMDBID          int64   `json:"tmdbId"`
	IMDBID          string  `json:"imdbId"`
	Monitored       bool    `json:"monitored"`
	IsAvailable     *bool   `json:"isAvailable,omitempty"`
	Status          string  `json:"status,omitempty"`
	DigitalRelease  string  `json:"digitalRelease,omitempty"`
	PhysicalRelease string  `json:"physicalRelease,omitempty"`
	InCinemas       string  `json:"inCinemas,omitempty"`
	HasFile         bool    `json:"hasFile"`
	Tags            []int64 `json:"tags,omitempty"`
}

func importRadarr(
	ctx context.Context,
	st *Store,
	cl *http.Client,
	baseURL, apiKey, profile string,
	queueSearch, dryRun bool,
	resolver ArrIDResolver,
	tags *arrTagResolver,
	log *slog.Logger,
	res *ArrImportResult,
) error {
	data, err := arrGET(ctx, cl, ArrTypeRadarr, baseURL+"/api/v3/movie", apiKey, "movie list")
	if err != nil {
		return err
	}
	var movies []radarrMovie
	if err := json.Unmarshal(data, &movies); err != nil {
		return fmt.Errorf("%w: invalid Radarr movie list response", ErrArrUnreachable)
	}
	log.Debug("aiolib: arr radarr movie batch fetched", "total", len(movies))

	seenKeys := make(map[int64]bool, len(movies))
	for i, mv := range movies {
		res.Fetched++
		if i > 0 && i%arrProgressLogInterval == 0 {
			log.Info("aiolib: arr import progress",
				"type", ArrTypeRadarr,
				"processed", i,
				"total", len(movies),
				"imported", res.Imported,
				"created", res.Created,
				"updated", res.Updated,
				"skipped_unmonitored", res.SkippedUnmonitored,
				"skipped_missing_id", res.SkippedMissingID,
			)
		}
		ownership := tags.ownership(mv.Tags, res)
		if !mv.Monitored && ownership != ArrOwnershipEtherStream || ownership == ArrOwnershipKeepLocal {
			kept, err := refreshManagedArrState(ctx, st, MediaMovie, mv.TMDBID, ownership, mv.HasFile, dryRun)
			if err != nil {
				return err
			}
			reason := "unmonitored"
			switch {
			case kept:
				res.Preserved++
				reason = "preserved"
			case ownership == ArrOwnershipKeepLocal:
				res.SkippedKeepLocal++
				reason = "keep_local"
			default:
				res.SkippedUnmonitored++
			}
			log.Debug("aiolib: arr movie not imported",
				"reason", reason,
				"title", arrTitleLabel(mv.Title, mv.ID),
				"tmdb_id", mv.TMDBID,
			)
			continue
		}
		catalogKey, tmdbID, ok, err := resolveArrTitleID(ctx, MediaMovie, mv.TMDBID, 0, mv.IMDBID, resolver)
		if err != nil {
			log.Warn("aiolib: arr title ID lookup failed",
				"type", ArrTypeRadarr,
				"title", arrTitleLabel(mv.Title, mv.ID),
				"tmdb_id", mv.TMDBID,
				"err", err,
			)
			appendArrWarning(res, fmt.Sprintf("Skipped movie %q: ID lookup failed", arrTitleLabel(mv.Title, mv.ID)))
			res.SkippedMissingID++
			continue
		}
		if !ok || catalogKey <= 0 || tmdbID <= 0 {
			appendArrWarning(res, fmt.Sprintf("Skipped movie %q: missing TMDB ID", arrTitleLabel(mv.Title, mv.ID)))
			res.SkippedMissingID++
			log.Debug("aiolib: arr movie skipped",
				"reason", "missing_tmdb_id",
				"title", arrTitleLabel(mv.Title, mv.ID),
				"tmdb_id", mv.TMDBID,
			)
			continue
		}
		if seenKeys[catalogKey] {
			log.Debug("aiolib: arr movie skipped",
				"reason", "duplicate_catalog_key",
				"catalog_key", catalogKey,
				"title", arrTitleLabel(mv.Title, mv.ID),
			)
			continue
		}
		seenKeys[catalogKey] = true

		existed, err := monitorExists(ctx, st, catalogKey)
		if err != nil {
			return err
		}
		if !dryRun {
			if _, err := st.UpsertMonitor(ctx, Monitor{
				CatalogKey:     catalogKey,
				MediaType:      MediaMovie,
				TMDBID:         tmdbID,
				Title:          strings.TrimSpace(mv.Title),
				Year:           mv.Year,
				MonitorMode:    ModeAll,
				QualityProfile: profile,
			}); err != nil {
				return err
			}
			if err := st.SetArrState(ctx, catalogKey, ownership, mv.HasFile); err != nil {
				return err
			}
		}

		queuedCount := 0
		if queueSearch && !dryRun && !isArrMovieUnreleased(mv, st.now().UTC()) {
			okToQueue, err := shouldEnqueueArrTarget(ctx, st, catalogKey, 0, 0, profile, st.now().UTC())
			if err != nil {
				return err
			}
			if okToQueue {
				var sortDate int64
				if mv.Year > 0 {
					sortDate = time.Date(mv.Year, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
				}
				_, created, err := st.EnqueueWithSortDate(ctx, catalogKey, 0, 0, ReasonInitial, 0, sortDate)
				if err != nil {
					return err
				}
				if created {
					queuedCount = 1
					res.Queued++
				}
			}
		}

		res.Imported++
		if existed {
			res.Updated++
		} else {
			res.Created++
		}
		res.Items = append(res.Items, ArrImportItem{
			CatalogKey: catalogKey,
			MediaType:  MediaMovie,
			Title:      strings.TrimSpace(mv.Title),
			Year:       mv.Year,
			TMDBID:     tmdbID,
			Created:    !existed,
			Queued:     queuedCount,
		})
		log.Debug("aiolib: arr movie imported",
			"catalog_key", catalogKey,
			"title", arrTitleLabel(mv.Title, mv.ID),
			"tmdb_id", tmdbID,
			"created", !existed,
			"queued", queuedCount,
			"dry_run", dryRun,
		)
	}
	return nil
}

// ---- Sonarr ----

type sonarrSeason struct {
	SeasonNumber int  `json:"seasonNumber"`
	Monitored    bool `json:"monitored"`
}

type sonarrSeries struct {
	ID        int64          `json:"id"`
	Title     string         `json:"title"`
	Year      int            `json:"year"`
	TMDBID    int64          `json:"tmdbId"`
	TVDBID    int64          `json:"tvdbId"`
	IMDBID    string         `json:"imdbId"`
	Monitored bool           `json:"monitored"`
	Seasons   []sonarrSeason `json:"seasons"`
	Tags      []int64        `json:"tags,omitempty"`
}

type sonarrEpisode struct {
	ID            int64  `json:"id"`
	SeriesID      int64  `json:"seriesId"`
	SeasonNumber  int    `json:"seasonNumber"`
	EpisodeNumber int    `json:"episodeNumber"`
	Title         string `json:"title"`
	AirDateUTC    string `json:"airDateUtc"`
	AirDate       string `json:"airDate"`
	Monitored     bool   `json:"monitored"`
	HasFile       bool   `json:"hasFile"`
}

func importSonarr(
	ctx context.Context,
	st *Store,
	cl *http.Client,
	baseURL, apiKey, profile string,
	queueSearch, dryRun bool,
	resolver ArrIDResolver,
	tags *arrTagResolver,
	log *slog.Logger,
	res *ArrImportResult,
) error {
	data, err := arrGET(ctx, cl, ArrTypeSonarr, baseURL+"/api/v3/series", apiKey, "series list")
	if err != nil {
		return err
	}
	var seriesList []sonarrSeries
	if err := json.Unmarshal(data, &seriesList); err != nil {
		return fmt.Errorf("%w: invalid Sonarr series list response", ErrArrUnreachable)
	}
	log.Debug("aiolib: arr sonarr series batch fetched", "total", len(seriesList))

	seenKeys := make(map[int64]bool, len(seriesList))
	for i, s := range seriesList {
		res.Fetched++
		if i > 0 && i%arrProgressLogInterval == 0 {
			log.Info("aiolib: arr import progress",
				"type", ArrTypeSonarr,
				"processed", i,
				"total", len(seriesList),
				"imported", res.Imported,
				"created", res.Created,
				"updated", res.Updated,
				"episodes_imported", res.EpisodesImported,
				"skipped_unmonitored", res.SkippedUnmonitored,
				"skipped_missing_id", res.SkippedMissingID,
			)
		}
		ownership := tags.ownership(s.Tags, res)
		// stateOnly: Ether already manages this series but Sonarr has it
		// unmonitored or keep-local. Refresh episodes and Arr state (managed
		// episodes stay monitored) without upserting or queueing.
		stateOnly := false
		if !s.Monitored && ownership != ArrOwnershipEtherStream || ownership == ArrOwnershipKeepLocal {
			managed := false
			if s.TMDBID > 0 {
				managed, err = monitorExists(ctx, st, catalogKeyForTMDB(MediaShow, s.TMDBID))
				if err != nil {
					return err
				}
			}
			if !managed {
				reason := "unmonitored"
				if ownership == ArrOwnershipKeepLocal {
					res.SkippedKeepLocal++
					reason = "keep_local"
				} else {
					res.SkippedUnmonitored++
				}
				log.Debug("aiolib: arr series skipped",
					"reason", reason,
					"title", arrTitleLabel(s.Title, s.ID),
					"tmdb_id", s.TMDBID,
					"tvdb_id", s.TVDBID,
				)
				continue
			}
			stateOnly = true
		}
		catalogKey, tmdbID, ok, err := resolveArrTitleID(ctx, MediaShow, s.TMDBID, s.TVDBID, s.IMDBID, resolver)
		if err != nil {
			log.Warn("aiolib: arr title ID lookup failed",
				"type", ArrTypeSonarr,
				"title", arrTitleLabel(s.Title, s.ID),
				"tmdb_id", s.TMDBID,
				"tvdb_id", s.TVDBID,
				"err", err,
			)
			appendArrWarning(res, fmt.Sprintf("Skipped series %q: ID lookup failed", arrTitleLabel(s.Title, s.ID)))
			res.SkippedMissingID++
			continue
		}
		if !ok || catalogKey <= 0 || tmdbID <= 0 {
			if s.TVDBID > 0 {
				appendArrWarning(res, fmt.Sprintf("Skipped series %q (TVDB %d): could not resolve TMDB ID", arrTitleLabel(s.Title, s.ID), s.TVDBID))
			} else {
				appendArrWarning(res, fmt.Sprintf("Skipped series %q: missing TMDB/TVDB ID", arrTitleLabel(s.Title, s.ID)))
			}
			res.SkippedMissingID++
			log.Debug("aiolib: arr series skipped",
				"reason", "missing_id",
				"title", arrTitleLabel(s.Title, s.ID),
				"tmdb_id", s.TMDBID,
				"tvdb_id", s.TVDBID,
			)
			continue
		}
		if seenKeys[catalogKey] {
			log.Debug("aiolib: arr series skipped",
				"reason", "duplicate_catalog_key",
				"catalog_key", catalogKey,
				"title", arrTitleLabel(s.Title, s.ID),
			)
			continue
		}
		seenKeys[catalogKey] = true

		// Fetch episodes for this monitored series.
		var episodes []EpisodeMonitor
		if s.ID > 0 {
			epURL := baseURL + "/api/v3/episode?seriesId=" + strconv.FormatInt(s.ID, 10)
			epData, epErr := arrGET(ctx, cl, ArrTypeSonarr, epURL, apiKey, "episode list")
			if epErr != nil {
				// Auth failures should abort immediately rather than repeating per series.
				if errors.Is(epErr, ErrArrUnauthorized) {
					return epErr
				}
				log.Warn("aiolib: arr series episodes skipped",
					"type", ArrTypeSonarr,
					"series_id", s.ID,
					"title", arrTitleLabel(s.Title, s.ID),
					"err", epErr,
				)
				appendArrWarning(res, fmt.Sprintf("Imported series %q without episodes: failed to fetch episodes", arrTitleLabel(s.Title, s.ID)))
			} else {
				var rawEps []sonarrEpisode
				if err := json.Unmarshal(epData, &rawEps); err != nil {
					log.Warn("aiolib: arr series episodes skipped",
						"type", ArrTypeSonarr,
						"series_id", s.ID,
						"title", arrTitleLabel(s.Title, s.ID),
						"reason", "invalid episode response",
					)
					appendArrWarning(res, fmt.Sprintf("Imported series %q without episodes: invalid episode response", arrTitleLabel(s.Title, s.ID)))
				} else {
					episodes = mapSonarrEpisodes(catalogKey, rawEps)
					if ownership == ArrOwnershipEtherStream {
						for i := range episodes {
							episodes[i].Monitored = true
						}
					}
				}
			}
		}

		monitorSpecials := seriesMonitorsSpecials(s.Seasons, episodes)
		existed, err := monitorExists(ctx, st, catalogKey)
		if err != nil {
			return err
		}

		monitoredEpCount := 0
		seriesHasFile := false
		for _, ep := range episodes {
			if ep.Monitored {
				monitoredEpCount++
			}
			if ep.HasFile {
				seriesHasFile = true
			}
		}

		if stateOnly {
			if !dryRun {
				if len(episodes) > 0 {
					if err := st.SetArrEpisodeMonitors(ctx, episodes); err != nil {
						return err
					}
				}
				if err := st.SetArrState(ctx, catalogKey, ownership, seriesHasFile); err != nil {
					return err
				}
			}
			res.Preserved++
			log.Debug("aiolib: arr series preserved",
				"catalog_key", catalogKey,
				"title", arrTitleLabel(s.Title, s.ID),
				"ownership", ownership,
				"dry_run", dryRun,
			)
			continue
		}

		if !dryRun {
			if _, err := st.UpsertMonitor(ctx, Monitor{
				CatalogKey:      catalogKey,
				MediaType:       MediaShow,
				TMDBID:          tmdbID,
				TVDBID:          maxInt64(s.TVDBID, 0),
				Title:           strings.TrimSpace(s.Title),
				Year:            s.Year,
				MonitorMode:     ModeAll,
				MonitorSpecials: monitorSpecials,
				QualityProfile:  profile,
			}); err != nil {
				return err
			}
			if len(episodes) > 0 {
				if err := st.SetArrEpisodeMonitors(ctx, episodes); err != nil {
					return err
				}
			}
			if err := st.SetArrState(ctx, catalogKey, ownership, seriesHasFile); err != nil {
				return err
			}
		}

		queuedCount := 0
		if queueSearch && !dryRun {
			now := st.now().UTC()
			if len(episodes) > 0 {
				for _, ep := range episodes {
					if !ep.Monitored || isArrEpisodeUnaired(ep, now) {
						continue
					}
					okToQueue, err := shouldEnqueueArrTarget(ctx, st, catalogKey, ep.Season, ep.Episode, profile, now)
					if err != nil {
						return err
					}
					if !okToQueue {
						continue
					}
					_, created, err := st.Enqueue(ctx, catalogKey, ep.Season, ep.Episode, ReasonInitial, 0)
					if err != nil {
						return err
					}
					if created {
						queuedCount++
						res.Queued++
					}
				}
			} else {
				okToQueue, err := shouldEnqueueArrTarget(ctx, st, catalogKey, 0, 0, profile, now)
				if err != nil {
					return err
				}
				if okToQueue {
					_, created, err := st.Enqueue(ctx, catalogKey, 0, 0, ReasonInitial, 0)
					if err != nil {
						return err
					}
					if created {
						queuedCount++
						res.Queued++
					}
				}
			}
		}

		res.Imported++
		res.EpisodesImported += len(episodes)
		res.EpisodesMonitored += monitoredEpCount
		if existed {
			res.Updated++
		} else {
			res.Created++
		}
		res.Items = append(res.Items, ArrImportItem{
			CatalogKey:        catalogKey,
			MediaType:         MediaShow,
			Title:             strings.TrimSpace(s.Title),
			Year:              s.Year,
			TMDBID:            tmdbID,
			TVDBID:            maxInt64(s.TVDBID, 0),
			Created:           !existed,
			EpisodesTotal:     len(episodes),
			EpisodesMonitored: monitoredEpCount,
			Queued:            queuedCount,
		})
		log.Debug("aiolib: arr series imported",
			"catalog_key", catalogKey,
			"title", arrTitleLabel(s.Title, s.ID),
			"tmdb_id", tmdbID,
			"created", !existed,
			"episodes", len(episodes),
			"monitored_episodes", monitoredEpCount,
			"queued", queuedCount,
			"dry_run", dryRun,
		)
	}
	return nil
}

func resolveArrTitleID(
	ctx context.Context,
	mediaType string,
	tmdbID, tvdbID int64,
	imdbID string,
	resolver ArrIDResolver,
) (catalogKey int64, resolvedTMDB int64, ok bool, err error) {
	if tmdbID > 0 {
		return catalogKeyForTMDB(mediaType, tmdbID), tmdbID, true, nil
	}
	imdbID = strings.TrimSpace(imdbID)
	if resolver == nil || (tvdbID <= 0 && imdbID == "") {
		return 0, 0, false, nil
	}
	ck, resolved, found, err := resolver(ctx, mediaType, tvdbID, imdbID)
	if err != nil || !found {
		return 0, 0, false, err
	}
	if ck <= 0 && resolved > 0 {
		ck = catalogKeyForTMDB(mediaType, resolved)
	}
	if resolved <= 0 && ck > 0 {
		if rk := core.RatingKey(ck); rk.Valid() {
			resolved = rk.TMDB()
		}
	}
	if ck <= 0 || resolved <= 0 {
		return 0, 0, false, nil
	}
	return ck, resolved, true, nil
}

func catalogKeyForTMDB(mediaType string, tmdbID int64) int64 {
	if mediaType == MediaShow {
		return int64(core.ShowKey(tmdbID))
	}
	return int64(core.MovieKey(tmdbID))
}

// refreshManagedArrState updates the Arr ownership and HasFile state of a
// title Ether already monitors, leaving its monitoring untouched. It reports
// whether the title was already managed. Only a direct TMDB ID is consulted,
// so titles Ether does not manage cost no ID lookup.
func refreshManagedArrState(ctx context.Context, st *Store, mediaType string, tmdbID int64, ownership string, hasFile, dryRun bool) (bool, error) {
	if tmdbID <= 0 {
		return false, nil
	}
	key := catalogKeyForTMDB(mediaType, tmdbID)
	managed, err := monitorExists(ctx, st, key)
	if err != nil || !managed || dryRun {
		return managed, err
	}
	return true, st.SetArrState(ctx, key, ownership, hasFile)
}

func monitorExists(ctx context.Context, st *Store, catalogKey int64) (bool, error) {
	_, err := st.GetMonitor(ctx, catalogKey)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func mapSonarrEpisodes(catalogKey int64, raw []sonarrEpisode) []EpisodeMonitor {
	bySE := make(map[[2]int]EpisodeMonitor, len(raw))
	for _, ep := range raw {
		if ep.SeasonNumber < 0 || ep.EpisodeNumber <= 0 {
			continue
		}
		key := [2]int{ep.SeasonNumber, ep.EpisodeNumber}
		airDate := parseArrAirDate(ep.AirDateUTC, ep.AirDate)
		if prev, exists := bySE[key]; exists {
			// If Sonarr has duplicate rows for the same S/E, prefer monitored=true
			// and keep any known air date.
			if ep.Monitored {
				prev.Monitored = true
			}
			if ep.HasFile {
				prev.HasFile = true
			}
			if prev.AirDate == 0 && airDate > 0 {
				prev.AirDate = airDate
			}
			bySE[key] = prev
			continue
		}
		bySE[key] = EpisodeMonitor{
			CatalogKey: catalogKey,
			Season:     ep.SeasonNumber,
			Episode:    ep.EpisodeNumber,
			Monitored:  ep.Monitored,
			AirDate:    airDate,
			HasFile:    ep.HasFile,
		}
	}
	out := make([]EpisodeMonitor, 0, len(bySE))
	for _, ep := range bySE {
		out = append(out, ep)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Season != out[j].Season {
			return out[i].Season < out[j].Season
		}
		return out[i].Episode < out[j].Episode
	})
	return out
}

func parseArrAirDate(airDateUTC, airDate string) int64 {
	if s := strings.TrimSpace(airDateUTC); s != "" {
		if t, err := time.Parse(time.RFC3339, s); err == nil && t.Unix() > 0 {
			return t.Unix()
		}
	}
	if s := strings.TrimSpace(airDate); s != "" {
		if t, err := time.Parse("2006-01-02", s); err == nil && t.Unix() > 0 {
			return t.UTC().Unix()
		}
	}
	return 0
}

func seriesMonitorsSpecials(seasons []sonarrSeason, eps []EpisodeMonitor) bool {
	for _, s := range seasons {
		if s.SeasonNumber == 0 && s.Monitored {
			return true
		}
	}
	for _, e := range eps {
		if e.Season == 0 && e.Monitored {
			return true
		}
	}
	return false
}

func arrTitleLabel(title string, id int64) string {
	if t := strings.TrimSpace(title); t != "" {
		return t
	}
	return "#" + strconv.FormatInt(id, 10)
}

func shouldEnqueueArrTarget(ctx context.Context, st *Store, catalogKey int64, season, episode int, profile string, now time.Time) (bool, error) {
	ready, err := st.HasReadyRelease(ctx, catalogKey, season, episode, profile)
	if err != nil {
		return false, err
	}
	if ready {
		return false, nil
	}
	failedRecently, err := st.HasRecentFailedInitial(ctx, catalogKey, season, episode, now.Add(-defaultArrFailedRetryCooldown).Unix())
	if err != nil {
		return false, err
	}
	if failedRecently {
		return false, nil
	}
	return true, nil
}

func isArrMovieUnreleased(mv radarrMovie, now time.Time) bool {
	if mv.IsAvailable != nil {
		return !*mv.IsAvailable
	}
	status := strings.ToLower(strings.TrimSpace(mv.Status))
	if status == "tba" || status == "announced" {
		return true
	}
	var earliest int64
	for _, raw := range []string{mv.DigitalRelease, mv.PhysicalRelease, mv.InCinemas} {
		ts := parseArrAirDate(raw, raw)
		if ts > 0 && (earliest == 0 || ts < earliest) {
			earliest = ts
		}
	}
	if earliest > 0 {
		return earliest > now.Unix()
	}
	return mv.Year > now.UTC().Year()
}

func isArrEpisodeUnaired(ep EpisodeMonitor, now time.Time) bool {
	return ep.AirDate > now.Unix()
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
