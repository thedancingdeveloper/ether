package admin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

// AIOLibraryNZBReader reads a stored .nzb payload by its blob key (from
// validated_releases.nzb_blob_key) for immediate re-verification.
type AIOLibraryNZBReader interface {
	GetNZB(ctx context.Context, blobKey string) ([]byte, error)
}

// AIOLibraryDeps groups the dependencies of the AIO Library Admin HTTP API
// (/api/library/*). Store is required for all routes; action-specific
// dependencies (Indexers, Validator, NZBStore, NZBReader, Blocklist) are
// checked by the handlers that need them and return 503 when absent.
type AIOLibraryDeps struct {
	Store     *aiolib.Store
	Worker    *aiolib.QueueWorker
	Indexers  aiolib.IndexerProvider
	Validator aiolib.ReleaseValidator
	NZBStore  aiolib.NZBStore
	NZBReader AIOLibraryNZBReader
	Blocklist aiolib.ReleaseBlocklist
	Ranker    aiolib.CandidateRanker
	Targets   aiolib.TargetResolver

	// Episodes optionally supplies known show episodes for expanding
	// monitor_mode when adding or updating a show without inline episodes.
	Episodes func(ctx context.Context, catalogKey int64) ([]aiolib.EpisodeInfo, error)

	// TitleTags optionally supplies title tags for the `tag` filter on
	// GET /api/library/monitors. When nil, CatalogHelper's tagger (if
	// implemented) is consulted.
	TitleTags func(ctx context.Context, catalogKey int64) ([]string, error)

	// LookupCandidate optionally resolves a release_id not found in the
	// handler's in-memory interactive search cache.
	LookupCandidate func(ctx context.Context, catalogKey int64, releaseID string) (core.Release, bool)

	// InitialRecheckInterval sets next_check_at for manually grabbed or
	// re-verified releases. Defaults to aiolib.DefaultInitialRecheckInterval.
	InitialRecheckInterval time.Duration

	// InteractiveReserve and DefaultDailyCap are used when computing daily
	// indexer budget meters without a QueueWorker. Zero values take aiolib
	// defaults.
	InteractiveReserve float64
	DefaultDailyCap    int

	// Now overrides the clock. Nil uses time.Now.
	Now func() time.Time

	// ArrHTTPClient overrides the HTTP client used by POST /api/library/import/arr
	// (primarily for tests). Nil uses aiolib's default egress client.
	ArrHTTPClient *http.Client

	// ArrIDResolver optionally maps TVDB/IMDb IDs to a catalog key and TMDB ID
	// when a Sonarr or Radarr entry omits tmdbId. When nil, CatalogHelper is
	// consulted if it supports external ID lookup.
	ArrIDResolver aiolib.ArrIDResolver

	// ArrSync optionally holds the background Sonarr/Radarr ongoing sync scheduler.
	ArrSync *aiolib.ArrSyncScheduler
}

const (
	aiolibCandidateCacheMax = 1024
	aiolibCandidateCacheTTL = 30 * time.Minute
	aiolibMaxReasonLen      = 500
)

type aiolibCandidateCacheKey struct {
	catalogKey int64
	releaseID  string
}

type aiolibCachedCandidate struct {
	release   core.Release
	expiresAt time.Time
	storedAt  time.Time
}

type aiolibCandidateCache struct {
	mu      sync.Mutex
	entries map[aiolibCandidateCacheKey]aiolibCachedCandidate
}

func newAIOLibCandidateCache() *aiolibCandidateCache {
	return &aiolibCandidateCache{
		entries: make(map[aiolibCandidateCacheKey]aiolibCachedCandidate),
	}
}

func (c *aiolibCandidateCache) put(catalogKey int64, rels []core.Release, now time.Time) {
	if c == nil || len(rels) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range c.entries {
		if !now.Before(v.expiresAt) {
			delete(c.entries, k)
		}
	}
	exp := now.Add(aiolibCandidateCacheTTL)
	for _, r := range rels {
		id := aiolibReleaseID(r)
		if id == "" {
			continue
		}
		r.ID = id
		r.Fallbacks = append([]core.Release(nil), r.Fallbacks...)
		c.entries[aiolibCandidateCacheKey{catalogKey: catalogKey, releaseID: id}] = aiolibCachedCandidate{
			release:   r,
			expiresAt: exp,
			storedAt:  now,
		}
	}
	if len(c.entries) > aiolibCandidateCacheMax {
		type keyed struct {
			k aiolibCandidateCacheKey
			t time.Time
		}
		all := make([]keyed, 0, len(c.entries))
		for k, v := range c.entries {
			all = append(all, keyed{k: k, t: v.storedAt})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].t.Before(all[j].t) })
		overflow := len(c.entries) - aiolibCandidateCacheMax
		for i := 0; i < overflow; i++ {
			delete(c.entries, all[i].k)
		}
	}
}

func (c *aiolibCandidateCache) get(catalogKey int64, releaseID string, now time.Time) (core.Release, bool) {
	if c == nil || releaseID == "" {
		return core.Release{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	key := aiolibCandidateCacheKey{catalogKey: catalogKey, releaseID: releaseID}
	ent, ok := c.entries[key]
	if !ok {
		return core.Release{}, false
	}
	if !now.Before(ent.expiresAt) {
		delete(c.entries, key)
		return core.Release{}, false
	}
	rel := ent.release
	rel.Fallbacks = append([]core.Release(nil), rel.Fallbacks...)
	return rel, true
}

// aiolibRoutes mounts the AIO Library Admin HTTP API behind owner auth and
// Ether's mutating CSRF/JSON guard.
func (h *Handler) aiolibRoutes(api func(string, http.HandlerFunc)) {
	if h.deps.AIOLibrary == nil {
		return
	}
	api("GET /api/library/monitors", h.handleAIOLibListMonitors)
	api("POST /api/library/monitors", h.handleAIOLibCreateMonitor)
	api("GET /api/library/monitors/{key}", h.handleAIOLibGetMonitor)
	api("PATCH /api/library/monitors/{key}", h.handleAIOLibUpdateMonitor)
	api("DELETE /api/library/monitors/{key}", h.handleAIOLibDeleteMonitor)
	api("PATCH /api/library/monitors/{key}/episodes", h.handleAIOLibPatchEpisodes)
	api("POST /api/library/monitors/{key}/search", h.handleAIOLibSearchMonitor)
	api("GET /api/library/monitors/{key}/candidates", h.handleAIOLibListCandidates)
	api("POST /api/library/monitors/{key}/grab", h.handleAIOLibGrabCandidate)
	api("POST /api/library/monitors/{key}/reverify", h.handleAIOLibReverifyMonitor)
	api("POST /api/library/monitors/{key}/blocklist", h.handleAIOLibBlocklistMonitor)
	api("GET /api/library/activity", h.handleAIOLibActivity)
	api("POST /api/library/import/arr", h.handleAIOLibImportArr)
	api("GET /api/library/arr/sync", h.handleAIOLibGetArrSync)
	api("PUT /api/library/arr/sync", h.handleAIOLibPutArrSync)
	api("POST /api/library/arr/sync/{id}/test", h.handleAIOLibTestArrSync)
	api("POST /api/library/arr/sync/{id}/run", h.handleAIOLibRunArrSync)
}

func (h *Handler) aiolibDeps() *AIOLibraryDeps {
	return h.deps.AIOLibrary
}

func (h *Handler) aiolibRequireStore(w http.ResponseWriter) (*aiolib.Store, bool) {
	d := h.aiolibDeps()
	if d == nil || d.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "AIO Library store is not configured")
		return nil, false
	}
	return d.Store, true
}

func (h *Handler) aiolibNow() time.Time {
	if d := h.aiolibDeps(); d != nil && d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (h *Handler) aiolibRecheckInterval() time.Duration {
	if d := h.aiolibDeps(); d != nil && d.InitialRecheckInterval > 0 {
		return d.InitialRecheckInterval
	}
	return aiolib.DefaultInitialRecheckInterval
}

func (h *Handler) aiolibInteractiveReserve() float64 {
	if d := h.aiolibDeps(); d != nil && d.InteractiveReserve > 0 {
		if d.InteractiveReserve > 1 {
			return 1
		}
		return d.InteractiveReserve
	}
	return aiolib.DefaultInteractiveReserve
}

func (h *Handler) aiolibDefaultDailyCap() int {
	if d := h.aiolibDeps(); d != nil && d.DefaultDailyCap > 0 {
		return d.DefaultDailyCap
	}
	return aiolib.DefaultIndexerDailyCap
}

func (h *Handler) aiolibNZBReader() AIOLibraryNZBReader {
	d := h.aiolibDeps()
	if d == nil {
		return nil
	}
	if d.NZBReader != nil {
		return d.NZBReader
	}
	if r, ok := d.NZBStore.(AIOLibraryNZBReader); ok {
		return r
	}
	return nil
}

func (h *Handler) aiolibTitleTags(ctx context.Context, catalogKey int64) ([]string, error) {
	if d := h.aiolibDeps(); d != nil && d.TitleTags != nil {
		return d.TitleTags(ctx, catalogKey)
	}
	if tagger, ok := h.deps.CatalogHelper.(catalogTagger); ok {
		rk := core.RatingKey(catalogKey)
		if rk.Valid() {
			return tagger.TitleTags(ctx, rk)
		}
	}
	return nil, nil
}

func (h *Handler) aiolibTitleTagsBatch(ctx context.Context, catalogKeys []int64) (map[int64][]string, error) {
	out := make(map[int64][]string, len(catalogKeys))
	if len(catalogKeys) == 0 {
		return out, nil
	}
	if d := h.aiolibDeps(); d != nil && d.TitleTags != nil {
		for _, k := range catalogKeys {
			tags, err := d.TitleTags(ctx, k)
			if err != nil {
				h.log.Warn("aiolib title tags", "catalog_key", k, "err", err)
				continue
			}
			out[k] = tags
		}
		return out, nil
	}
	if batchTagger, ok := h.deps.CatalogHelper.(interface {
		TitleTagsBatch(context.Context, []core.RatingKey) (map[core.RatingKey][]string, error)
	}); ok {
		rks := make([]core.RatingKey, 0, len(catalogKeys))
		for _, k := range catalogKeys {
			rk := core.RatingKey(k)
			if rk.Valid() {
				rks = append(rks, rk)
			}
		}
		if len(rks) == 0 {
			return out, nil
		}
		byRK, err := batchTagger.TitleTagsBatch(ctx, rks)
		if err != nil {
			return nil, err
		}
		for rk, tags := range byRK {
			out[int64(rk)] = tags
		}
		return out, nil
	}
	if tagger, ok := h.deps.CatalogHelper.(catalogTagger); ok {
		for _, k := range catalogKeys {
			rk := core.RatingKey(k)
			if !rk.Valid() {
				continue
			}
			tags, err := tagger.TitleTags(ctx, rk)
			if err != nil {
				h.log.Warn("aiolib title tags", "catalog_key", k, "err", err)
				continue
			}
			out[k] = tags
		}
	}
	return out, nil
}

func (h *Handler) aiolibWakeWorker() {
	if d := h.aiolibDeps(); d != nil && d.Worker != nil {
		d.Worker.Wake()
	}
}

func parseAIOLibKey(w http.ResponseWriter, raw string) (int64, bool) {
	k, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || k <= 0 {
		writeValidationError(w, []FieldError{{Field: "key", Message: "must be a positive integer catalog key"}})
		return 0, false
	}
	return k, true
}

func decodeAIOLibOptionalJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes+1))
	if err != nil {
		return fmt.Errorf("%w: %s", errBadJSON, err)
	}
	if len(raw) > maxBodyBytes {
		return fmt.Errorf("%w: request body too large", errBadJSON)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return fmt.Errorf("%w: %s", errBadJSON, err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return errBadJSON
	}
	return nil
}

// ---- JSON view types ----

type aiolibMonitorView struct {
	CatalogKey          int64    `json:"catalog_key"`
	MediaType           string   `json:"media_type"`
	TMDBID              int64    `json:"tmdb_id"`
	TVDBID              int64    `json:"tvdb_id"`
	Title               string   `json:"title,omitempty"`
	Year                int      `json:"year,omitempty"`
	Poster              string   `json:"poster,omitempty"`
	CollectionName      string   `json:"collection_name,omitempty"`
	ReleaseDate         string   `json:"release_date,omitempty"`
	TitleStatus         string   `json:"title_status,omitempty"`
	MonitorMode         string   `json:"monitor_mode"`
	MonitorSpecials     bool     `json:"monitor_specials"`
	QualityProfile      string   `json:"quality_profile"`
	Status              string   `json:"status"`
	Tags                []string `json:"tags"`
	EpisodesMonitored   int      `json:"episodes_monitored"`
	EpisodesTotal       int      `json:"episodes_total"`
	HasAiredEpisode     *bool    `json:"has_aired_episode,omitempty"`
	ReleasesReady       int      `json:"releases_ready"`
	ReleasesDecayed     int      `json:"releases_decayed"`
	ReleasesFailed      int      `json:"releases_failed"`
	PrimaryReleaseTitle string   `json:"primary_release_title,omitempty"`
	PrimaryQualityLabel string   `json:"primary_quality_label,omitempty"`
	TotalBytes          int64    `json:"total_bytes,omitempty"`
	LastCheckedAt       int64    `json:"last_checked_at,omitempty"`
	QueuePending        int      `json:"queue_pending"`
	AddedAt             int64    `json:"added_at"`
	UpdatedAt           int64    `json:"updated_at"`
}

type aiolibEpisodeMonitorView struct {
	CatalogKey int64 `json:"catalog_key"`
	Season     int   `json:"season"`
	Episode    int   `json:"episode"`
	Monitored  bool  `json:"monitored"`
	AirDate    int64 `json:"air_date"`
}

type aiolibValidatedReleaseView struct {
	ID             int64  `json:"id"`
	CatalogKey     int64  `json:"catalog_key"`
	Title          string `json:"title,omitempty"`
	Year           int    `json:"year,omitempty"`
	Season         int    `json:"season"`
	Episode        int    `json:"episode"`
	ReleaseID      string `json:"release_id"`
	ReleaseTitle   string `json:"release_title"`
	Indexer        string `json:"indexer"`
	QualityProfile string `json:"quality_profile"`
	SizeBytes      int64  `json:"size_bytes"`
	NZBBlobKey     string `json:"nzb_blob_key"`
	Status         string `json:"status"`
	PAR2Repairable bool   `json:"par2_repairable"`
	ProbeJSON      string `json:"probe_json,omitempty"`
	HeadBlobKey    string `json:"head_blob_key,omitempty"`
	TailBlobKey    string `json:"tail_blob_key,omitempty"`
	CheckedAt      int64  `json:"checked_at"`
	NextCheckAt    int64  `json:"next_check_at"`
	CheckStage     int    `json:"check_stage"`
}

type aiolibQueueItemView struct {
	ID         int64  `json:"id"`
	CatalogKey int64  `json:"catalog_key"`
	Title      string `json:"title,omitempty"`
	Year       int    `json:"year,omitempty"`
	Season     int    `json:"season"`
	Episode    int    `json:"episode"`
	Reason     string `json:"reason"`
	State      string `json:"state"`
	Attempts   int    `json:"attempts"`
	LastError  string `json:"last_error,omitempty"`
	NotBefore  int64  `json:"not_before"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
}

type aiolibBudgetView struct {
	Indexer             string  `json:"indexer"`
	DayUTC              string  `json:"day_utc"`
	DailyCap            int     `json:"daily_cap"`
	BackgroundLimit     int     `json:"background_limit"`
	BackgroundCalls     int     `json:"background_calls"`
	InteractiveCalls    int     `json:"interactive_calls"`
	BackgroundRemaining int     `json:"background_remaining"`
	InteractiveReserve  float64 `json:"interactive_reserve"`
}

type aiolibCandidateView struct {
	ReleaseID string           `json:"release_id"`
	GUID      string           `json:"guid,omitempty"`
	Title     string           `json:"title"`
	Indexer   string           `json:"indexer"`
	SizeBytes int64            `json:"size_bytes"`
	AgeHours  float64          `json:"age_hours"`
	PubDate   string           `json:"pub_date,omitempty"`
	Score     float64          `json:"score"`
	Grabs     int              `json:"grabs,omitempty"`
	Bad       bool             `json:"bad"`
	Password  bool             `json:"password,omitempty"`
	Info      core.ReleaseInfo `json:"info"`
}

type aiolibVerdictView struct {
	Status          string `json:"status"`
	Playable        bool   `json:"playable"`
	TotalArticles   int    `json:"total_articles"`
	CheckedArticles int    `json:"checked_articles"`
	MissingArticles int    `json:"missing_articles"`
	MissingBlocks   int    `json:"missing_blocks"`
	RecoveryBlocks  int    `json:"recovery_blocks"`
	CheckedMs       int64  `json:"checked_ms"`
	Reason          string `json:"reason,omitempty"`
}

type aiolibEpisodeInfoInput struct {
	Season  int   `json:"season"`
	Episode int   `json:"episode"`
	AirDate int64 `json:"air_date,omitempty"`
	HasFile bool  `json:"has_file,omitempty"`
}

func toEpisodeMonitorViews(eps []aiolib.EpisodeMonitor) []aiolibEpisodeMonitorView {
	out := make([]aiolibEpisodeMonitorView, 0, len(eps))
	for _, e := range eps {
		out = append(out, aiolibEpisodeMonitorView{
			CatalogKey: e.CatalogKey,
			Season:     e.Season,
			Episode:    e.Episode,
			Monitored:  e.Monitored,
			AirDate:    e.AirDate,
		})
	}
	return out
}

func toValidatedReleaseView(r aiolib.ValidatedRelease) aiolibValidatedReleaseView {
	return aiolibValidatedReleaseView{
		ID:             r.ID,
		CatalogKey:     r.CatalogKey,
		Season:         r.Season,
		Episode:        r.Episode,
		ReleaseID:      r.ReleaseID,
		ReleaseTitle:   r.ReleaseTitle,
		Indexer:        r.Indexer,
		QualityProfile: r.QualityProfile,
		SizeBytes:      r.SizeBytes,
		NZBBlobKey:     r.NZBBlobKey,
		Status:         r.Status,
		PAR2Repairable: r.PAR2Repairable,
		ProbeJSON:      r.ProbeJSON,
		HeadBlobKey:    r.HeadBlobKey,
		TailBlobKey:    r.TailBlobKey,
		CheckedAt:      r.CheckedAt,
		NextCheckAt:    r.NextCheckAt,
		CheckStage:     r.CheckStage,
	}
}

func toValidatedReleaseViews(rels []aiolib.ValidatedRelease) []aiolibValidatedReleaseView {
	out := make([]aiolibValidatedReleaseView, 0, len(rels))
	for _, r := range rels {
		out = append(out, toValidatedReleaseView(r))
	}
	return out
}

func toQueueItemView(q aiolib.QueueItem) aiolibQueueItemView {
	return aiolibQueueItemView{
		ID:         q.ID,
		CatalogKey: q.CatalogKey,
		Season:     q.Season,
		Episode:    q.Episode,
		Reason:     q.Reason,
		State:      q.State,
		Attempts:   q.Attempts,
		LastError:  q.LastError,
		NotBefore:  q.NotBefore,
		CreatedAt:  q.CreatedAt,
		UpdatedAt:  q.UpdatedAt,
	}
}

func toQueueItemViews(items []aiolib.QueueItem) []aiolibQueueItemView {
	out := make([]aiolibQueueItemView, 0, len(items))
	for _, it := range items {
		out = append(out, toQueueItemView(it))
	}
	return out
}

func toVerdictView(v aiolib.Verdict) aiolibVerdictView {
	return aiolibVerdictView{
		Status:          string(v.Status),
		Playable:        v.Playable(),
		TotalArticles:   v.TotalArticles,
		CheckedArticles: v.CheckedArticles,
		MissingArticles: v.MissingArticles,
		MissingBlocks:   v.MissingBlocks,
		RecoveryBlocks:  v.RecoveryBlocks,
		CheckedMs:       v.CheckedDuration.Milliseconds(),
		Reason:          v.Reason,
	}
}

func toBudgetView(b aiolib.IndexerBudgetStatus) aiolibBudgetView {
	return aiolibBudgetView{
		Indexer:             b.Indexer,
		DayUTC:              b.DayUTC,
		DailyCap:            b.DailyCap,
		BackgroundLimit:     b.BackgroundLimit,
		BackgroundCalls:     b.BackgroundCalls,
		InteractiveCalls:    b.InteractiveCalls,
		BackgroundRemaining: b.BackgroundRemaining,
		InteractiveReserve:  b.InteractiveReserve,
	}
}

func validMonitorStatusFilter(s string) bool {
	switch s {
	case "", "ready", "partial", "decayed", "failed", "queued", "missing", "unmonitored":
		return true
	}
	return false
}

func validQueueReason(r string) bool {
	switch r {
	case aiolib.ReasonInitial, aiolib.ReasonAired, aiolib.ReasonManual, aiolib.ReasonRecheck, aiolib.ReasonDecayReplace:
		return true
	}
	return false
}

func validQueueState(s string) bool {
	switch s {
	case "", aiolib.QueueQueued, aiolib.QueueRunning, aiolib.QueueFailed, aiolib.QueueDone:
		return true
	}
	return false
}

func buildMonitorView(m aiolib.Monitor, eps []aiolib.EpisodeMonitor, rels []aiolib.ValidatedRelease, jobs []aiolib.QueueItem, tags []string) aiolibMonitorView {
	if tags == nil {
		tags = []string{}
	}
	var (
		readyCount     int
		decayedCount   int
		failedRelCount int
		pendingJobs    int
		failedJobs     int
		monitoredEps   int
		readyEpSet     = make(map[[2]int]bool)
	)
	for _, r := range rels {
		if m.QualityProfile != "" && r.QualityProfile != "" && r.QualityProfile != m.QualityProfile {
			continue
		}
		switch r.Status {
		case aiolib.ReleaseReady:
			readyCount++
			readyEpSet[[2]int{r.Season, r.Episode}] = true
		case aiolib.ReleaseDecayed:
			decayedCount++
		case aiolib.ReleaseFailed:
			failedRelCount++
		}
	}
	for _, j := range jobs {
		switch j.State {
		case aiolib.QueueQueued, aiolib.QueueRunning:
			pendingJobs++
		case aiolib.QueueFailed:
			failedJobs++
		}
	}
	readyMonitored := 0
	for _, e := range eps {
		if e.Monitored {
			monitoredEps++
			if readyEpSet[[2]int{e.Season, e.Episode}] {
				readyMonitored++
			}
		}
	}

	status := "missing"
	if m.MediaType == aiolib.MediaMovie {
		switch {
		case readyCount > 0:
			status = "ready"
		case decayedCount > 0:
			status = "decayed"
		case pendingJobs > 0:
			status = "queued"
		case failedRelCount > 0 || failedJobs > 0:
			status = "failed"
		case m.MonitorMode == aiolib.ModeNone:
			status = "unmonitored"
		}
	} else {
		switch {
		case readyMonitored > 0 || readyCount > 0:
			status = "ready"
		case decayedCount > 0:
			status = "decayed"
		case pendingJobs > 0:
			status = "queued"
		case failedRelCount > 0 || failedJobs > 0:
			status = "failed"
		case monitoredEps == 0 && m.MonitorMode == aiolib.ModeNone:
			status = "unmonitored"
		}
	}

	return aiolibMonitorView{
		CatalogKey:        m.CatalogKey,
		MediaType:         m.MediaType,
		TMDBID:            m.TMDBID,
		TVDBID:            m.TVDBID,
		MonitorMode:       m.MonitorMode,
		MonitorSpecials:   m.MonitorSpecials,
		QualityProfile:    m.QualityProfile,
		Status:            status,
		Tags:              tags,
		EpisodesMonitored: monitoredEps,
		EpisodesTotal:     len(eps),
		ReleasesReady:     readyCount,
		ReleasesDecayed:   decayedCount,
		ReleasesFailed:    failedRelCount,
		QueuePending:      pendingJobs,
		AddedAt:           m.AddedAt,
		UpdatedAt:         m.UpdatedAt,
	}
}

func hasTagFold(tags []string, want string) bool {
	for _, t := range tags {
		if strings.EqualFold(strings.TrimSpace(t), want) {
			return true
		}
	}
	return false
}

var aiolibResolutionRe = regexp.MustCompile(`(?i)\b(2160p|4K|1080p|720p|480p)\b`)

func aiolibReleaseQualityLabel(rel *aiolib.ValidatedRelease, fallbackProfile string) string {
	if rel != nil && rel.ProbeJSON != "" {
		var parsed struct {
			Resolution     string `json:"resolution"`
			Height         int    `json:"height"`
			VideoCodec     string `json:"videoCodec"`
			VideoCodecSnak string `json:"video_codec"`
		}
		if err := json.Unmarshal([]byte(rel.ProbeJSON), &parsed); err == nil {
			res := parsed.Resolution
			if res == "" && parsed.Height > 0 {
				switch {
				case parsed.Height >= 2000:
					res = "2160p"
				case parsed.Height >= 1000:
					res = "1080p"
				case parsed.Height >= 700:
					res = "720p"
				default:
					res = fmt.Sprintf("%dp", parsed.Height)
				}
			}
			codec := parsed.VideoCodec
			if codec == "" {
				codec = parsed.VideoCodecSnak
			}
			if res != "" && codec != "" {
				return res + " " + codec
			}
			if res != "" {
				return res
			}
			if codec != "" {
				return codec
			}
		}
	}
	if rel != nil && rel.ReleaseTitle != "" {
		if m := aiolibResolutionRe.FindStringSubmatch(rel.ReleaseTitle); len(m) > 1 {
			if strings.EqualFold(m[1], "4K") {
				return "2160p"
			}
			return m[1]
		}
	}
	if rel != nil && rel.QualityProfile != "" {
		return rel.QualityProfile
	}
	return fallbackProfile
}

func (h *Handler) aiolibStoredTitlesBatch(ctx context.Context, keys []int64) map[core.RatingKey]*core.Title {
	if len(keys) == 0 || h.deps.CatalogHelper == nil {
		return nil
	}
	batch, ok := h.deps.CatalogHelper.(interface {
		StoredTitles(context.Context, []core.RatingKey) map[core.RatingKey]*core.Title
	})
	if !ok {
		return nil
	}
	rkeys := make([]core.RatingKey, 0, len(keys))
	for _, k := range keys {
		if rk := core.RatingKey(k); rk.Valid() {
			rkeys = append(rkeys, rk)
		}
	}
	if len(rkeys) == 0 {
		return nil
	}
	return batch.StoredTitles(ctx, rkeys)
}

func enrichMonitorView(
	v *aiolibMonitorView,
	m aiolib.Monitor,
	title *core.Title,
	eps []aiolib.EpisodeMonitor,
	rels []aiolib.ValidatedRelease,
	nowSec int64,
) {
	if title != nil {
		if title.Title != "" {
			v.Title = title.Title
		}
		if title.Year > 0 {
			v.Year = title.Year
		}
		v.Poster = CardFor(*title).Poster
		if title.CollectionID > 0 {
			v.CollectionName = title.CollectionName
		}
		v.ReleaseDate = airDate(title.Released)
		v.TitleStatus = title.Status
	}
	if v.Title == "" && m.Title != "" {
		v.Title = m.Title
	}
	if v.Year == 0 && m.Year > 0 {
		v.Year = m.Year
	}

	if m.MediaType == aiolib.MediaShow && len(eps) > 0 {
		hasMonitored := false
		hasAired := false
		for _, ep := range eps {
			if !ep.Monitored {
				continue
			}
			hasMonitored = true
			if ep.AirDate > 0 && ep.AirDate <= nowSec {
				hasAired = true
				break
			}
		}
		if hasMonitored {
			v.HasAiredEpisode = &hasAired
		}
	}

	if len(rels) > 0 {
		rank := func(s string) int {
			switch s {
			case aiolib.ReleaseReady:
				return 0
			case aiolib.ReleaseDecayed:
				return 1
			default:
				return 2
			}
		}
		primaryIdx := 0
		var readyBytes, allBytes, lastChecked int64
		hasReady := false
		for i := range rels {
			r := &rels[i]
			if i > 0 {
				p := &rels[primaryIdx]
				rd, pd := rank(r.Status), rank(p.Status)
				if rd < pd || (rd == pd && r.CheckedAt > p.CheckedAt) {
					primaryIdx = i
				}
			}
			if r.SizeBytes > 0 {
				allBytes += r.SizeBytes
				if r.Status == aiolib.ReleaseReady {
					hasReady = true
					readyBytes += r.SizeBytes
				}
			} else if r.Status == aiolib.ReleaseReady {
				hasReady = true
			}
			if r.CheckedAt > lastChecked {
				lastChecked = r.CheckedAt
			}
		}
		primary := &rels[primaryIdx]
		v.PrimaryReleaseTitle = primary.ReleaseTitle
		v.PrimaryQualityLabel = aiolibReleaseQualityLabel(primary, m.QualityProfile)
		if hasReady {
			v.TotalBytes = readyBytes
		} else {
			v.TotalBytes = allBytes
		}
		v.LastCheckedAt = lastChecked
	}
}

// ---- Handlers ----

// GET /api/library/monitors
func (h *Handler) handleAIOLibListMonitors(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	q := r.URL.Query()
	mediaType := strings.TrimSpace(q.Get("media_type"))
	statusFilter := strings.TrimSpace(q.Get("status"))
	profile := strings.TrimSpace(q.Get("quality_profile"))
	tagFilter := strings.TrimSpace(q.Get("tag"))

	var fieldErrs []FieldError
	if mediaType != "" && mediaType != aiolib.MediaMovie && mediaType != aiolib.MediaShow {
		fieldErrs = append(fieldErrs, FieldError{Field: "media_type", Message: "must be movie or show"})
	}
	if !validMonitorStatusFilter(statusFilter) {
		fieldErrs = append(fieldErrs, FieldError{Field: "status", Message: "invalid status filter"})
	}
	if len(fieldErrs) > 0 {
		writeValidationError(w, fieldErrs)
		return
	}

	ctx := r.Context()
	monitors, err := st.ListMonitors(ctx, aiolib.MonitorFilter{
		MediaType:      mediaType,
		QualityProfile: profile,
	})
	if err != nil {
		h.log.Warn("aiolib list monitors", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to list monitors")
		return
	}
	allQueue, err := st.ListQueue(ctx, "")
	if err != nil {
		h.log.Warn("aiolib list queue", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load validation queue")
		return
	}
	jobsByKey := make(map[int64][]aiolib.QueueItem)
	for _, j := range allQueue {
		jobsByKey[j.CatalogKey] = append(jobsByKey[j.CatalogKey], j)
	}

	allKeys := make([]int64, 0, len(monitors))
	showKeys := make([]int64, 0)
	for _, m := range monitors {
		allKeys = append(allKeys, m.CatalogKey)
		if m.MediaType == aiolib.MediaShow {
			showKeys = append(showKeys, m.CatalogKey)
		}
	}

	tagsByKey, err := h.aiolibTitleTagsBatch(ctx, allKeys)
	if err != nil {
		h.log.Warn("aiolib title tags batch", "err", err)
		tagsByKey = nil
	}
	epsByKey, err := st.ListEpisodeMonitorsByKeys(ctx, showKeys, false)
	if err != nil {
		h.log.Warn("aiolib list episode monitors batch", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to list episode monitors")
		return
	}
	relsByKey, err := st.ListValidatedReleasesByKeys(ctx, allKeys)
	if err != nil {
		h.log.Warn("aiolib list validated releases batch", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to list validated releases")
		return
	}
	titlesByKey := h.aiolibStoredTitlesBatch(ctx, allKeys)
	nowSec := h.aiolibNow().Unix()

	items := make([]aiolibMonitorView, 0, len(monitors))
	for _, m := range monitors {
		tags := tagsByKey[m.CatalogKey]
		if tagFilter != "" && !hasTagFold(tags, tagFilter) {
			continue
		}
		var eps []aiolib.EpisodeMonitor
		if m.MediaType == aiolib.MediaShow {
			eps = epsByKey[m.CatalogKey]
		}
		rels := relsByKey[m.CatalogKey]
		view := buildMonitorView(m, eps, rels, jobsByKey[m.CatalogKey], tags)
		if statusFilter != "" && view.Status != statusFilter {
			continue
		}
		var storedTitle *core.Title
		if titlesByKey != nil {
			storedTitle = titlesByKey[core.RatingKey(m.CatalogKey)]
		}
		enrichMonitorView(&view, m, storedTitle, eps, rels, nowSec)
		items = append(items, view)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"items": items,
		"total": len(items),
	})
}

// GET /api/library/monitors/{key}
func (h *Handler) handleAIOLibGetMonitor(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	key, ok := parseAIOLibKey(w, r.PathValue("key"))
	if !ok {
		return
	}
	ctx := r.Context()
	mon, err := st.GetMonitor(ctx, key)
	if errors.Is(err, aiolib.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such monitored title")
		return
	}
	if err != nil {
		h.log.Warn("aiolib get monitor", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load monitor")
		return
	}
	eps, err := st.ListEpisodeMonitors(ctx, key, false)
	if err != nil {
		h.log.Warn("aiolib list episodes", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load episodes")
		return
	}
	rels, err := st.ListValidatedReleases(ctx, key)
	if err != nil {
		h.log.Warn("aiolib list releases", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load validated releases")
		return
	}
	jobs, err := st.ListQueueByKey(ctx, key)
	if err != nil {
		h.log.Warn("aiolib list queue", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load validation queue")
		return
	}
	tags, _ := h.aiolibTitleTags(ctx, key)
	view := buildMonitorView(mon, eps, rels, jobs, tags)
	var storedTitle *core.Title
	if titles := h.aiolibStoredTitlesBatch(ctx, []int64{key}); titles != nil {
		storedTitle = titles[core.RatingKey(key)]
	}
	enrichMonitorView(&view, mon, storedTitle, eps, rels, h.aiolibNow().Unix())

	writeJSON(w, http.StatusOK, map[string]any{
		"monitor":  view,
		"episodes": toEpisodeMonitorViews(eps),
		"releases": toValidatedReleaseViews(rels),
		"queue":    toQueueItemViews(jobs),
	})
}

// POST /api/library/monitors
func (h *Handler) handleAIOLibCreateMonitor(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	var in struct {
		CatalogKey      int64                    `json:"catalog_key"`
		MediaType       string                   `json:"media_type"`
		TMDBID          int64                    `json:"tmdb_id"`
		TVDBID          int64                    `json:"tvdb_id"`
		MonitorMode     string                   `json:"monitor_mode"`
		MonitorSpecials bool                     `json:"monitor_specials"`
		QualityProfile  string                   `json:"quality_profile"`
		SearchNow       bool                     `json:"search_now"`
		Episodes        []aiolibEpisodeInfoInput `json:"episodes,omitempty"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}

	in.MediaType = strings.TrimSpace(in.MediaType)
	in.MonitorMode = strings.TrimSpace(in.MonitorMode)
	in.QualityProfile = strings.TrimSpace(in.QualityProfile)

	var fieldErrs []FieldError
	if in.MediaType != aiolib.MediaMovie && in.MediaType != aiolib.MediaShow {
		fieldErrs = append(fieldErrs, FieldError{Field: "media_type", Message: "must be movie or show"})
	}
	if in.TMDBID < 0 {
		fieldErrs = append(fieldErrs, FieldError{Field: "tmdb_id", Message: "must be >= 0"})
	}
	if in.TVDBID < 0 {
		fieldErrs = append(fieldErrs, FieldError{Field: "tvdb_id", Message: "must be >= 0"})
	}
	if in.CatalogKey <= 0 && in.TMDBID > 0 {
		switch in.MediaType {
		case aiolib.MediaMovie:
			in.CatalogKey = int64(core.MovieKey(in.TMDBID))
		case aiolib.MediaShow:
			in.CatalogKey = int64(core.ShowKey(in.TMDBID))
		}
	}
	if in.CatalogKey <= 0 {
		fieldErrs = append(fieldErrs, FieldError{Field: "catalog_key", Message: "catalog_key or tmdb_id is required"})
	}
	if in.TMDBID == 0 && in.CatalogKey > 0 {
		if rk := core.RatingKey(in.CatalogKey); rk.Valid() {
			in.TMDBID = rk.TMDB()
		}
	}
	if in.MonitorMode != "" && !aiolib.ValidMode(in.MonitorMode) {
		fieldErrs = append(fieldErrs, FieldError{Field: "monitor_mode", Message: fmt.Sprintf("unknown monitor mode %q", in.MonitorMode)})
	}
	for i, ep := range in.Episodes {
		if ep.Season < 0 || ep.Episode <= 0 {
			fieldErrs = append(fieldErrs, FieldError{
				Field:   fmt.Sprintf("episodes[%d]", i),
				Message: "season must be >= 0 and episode must be > 0",
			})
		}
	}
	if len(fieldErrs) > 0 {
		writeValidationError(w, fieldErrs)
		return
	}

	ctx := r.Context()
	mon, err := st.UpsertMonitor(ctx, aiolib.Monitor{
		CatalogKey:      in.CatalogKey,
		MediaType:       in.MediaType,
		TMDBID:          in.TMDBID,
		TVDBID:          in.TVDBID,
		MonitorMode:     in.MonitorMode,
		MonitorSpecials: in.MonitorSpecials,
		QualityProfile:  in.QualityProfile,
	})
	if err != nil {
		h.log.Warn("aiolib upsert monitor", "catalog_key", in.CatalogKey, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to save monitor")
		return
	}

	var eps []aiolib.EpisodeMonitor
	if mon.MediaType == aiolib.MediaShow {
		epInfos, err := h.resolveEpisodeInfos(ctx, mon.CatalogKey, in.Episodes)
		if err != nil {
			h.log.Warn("aiolib load episodes for mode expansion", "catalog_key", mon.CatalogKey, "err", err)
			writeError(w, http.StatusInternalServerError, "internal", "failed to resolve show episodes")
			return
		}
		if len(epInfos) > 0 {
			eps, err = st.ApplyMonitorMode(ctx, mon.CatalogKey, epInfos)
			if err != nil {
				h.log.Warn("aiolib apply monitor mode", "catalog_key", mon.CatalogKey, "err", err)
				writeError(w, http.StatusInternalServerError, "internal", "failed to apply monitor mode")
				return
			}
		} else {
			eps, _ = st.ListEpisodeMonitors(ctx, mon.CatalogKey, false)
		}
	}

	var queued []aiolib.QueueItem
	if in.SearchNow {
		var createdCount int
		queued, createdCount, err = h.enqueueMonitorSearch(ctx, st, mon, nil, nil, aiolib.ReasonInitial)
		if err != nil {
			h.log.Warn("aiolib search_now enqueue", "catalog_key", mon.CatalogKey, "err", err)
			writeError(w, http.StatusInternalServerError, "internal", "failed to enqueue search")
			return
		}
		if createdCount > 0 {
			h.aiolibWakeWorker()
		}
	}

	rels, _ := st.ListValidatedReleases(ctx, mon.CatalogKey)
	tags, _ := h.aiolibTitleTags(ctx, mon.CatalogKey)

	writeJSON(w, http.StatusCreated, map[string]any{
		"monitor":  buildMonitorView(mon, eps, rels, queued, tags),
		"episodes": toEpisodeMonitorViews(eps),
		"queued":   toQueueItemViews(queued),
	})
}

func (h *Handler) resolveEpisodeInfos(ctx context.Context, catalogKey int64, inline []aiolibEpisodeInfoInput) ([]aiolib.EpisodeInfo, error) {
	if len(inline) > 0 {
		out := make([]aiolib.EpisodeInfo, 0, len(inline))
		for _, e := range inline {
			out = append(out, aiolib.EpisodeInfo{
				Season:  e.Season,
				Episode: e.Episode,
				AirDate: e.AirDate,
				HasFile: e.HasFile,
			})
		}
		return out, nil
	}
	if d := h.aiolibDeps(); d != nil && d.Episodes != nil {
		return d.Episodes(ctx, catalogKey)
	}
	return nil, nil
}

// PATCH /api/library/monitors/{key}
func (h *Handler) handleAIOLibUpdateMonitor(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	key, ok := parseAIOLibKey(w, r.PathValue("key"))
	if !ok {
		return
	}
	ctx := r.Context()
	mon, err := st.GetMonitor(ctx, key)
	if errors.Is(err, aiolib.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such monitored title")
		return
	}
	if err != nil {
		h.log.Warn("aiolib get monitor for patch", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load monitor")
		return
	}

	var in struct {
		MonitorMode     *string                  `json:"monitor_mode"`
		MonitorSpecials *bool                    `json:"monitor_specials"`
		QualityProfile  *string                  `json:"quality_profile"`
		TVDBID          *int64                   `json:"tvdb_id"`
		ReapplyMode     bool                     `json:"reapply_mode"`
		Episodes        []aiolibEpisodeInfoInput `json:"episodes,omitempty"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}

	var fieldErrs []FieldError
	if in.MonitorMode != nil {
		mode := strings.TrimSpace(*in.MonitorMode)
		if !aiolib.ValidMode(mode) {
			fieldErrs = append(fieldErrs, FieldError{Field: "monitor_mode", Message: fmt.Sprintf("unknown monitor mode %q", mode)})
		} else {
			mon.MonitorMode = mode
		}
	}
	if in.MonitorSpecials != nil {
		mon.MonitorSpecials = *in.MonitorSpecials
	}
	if in.QualityProfile != nil {
		mon.QualityProfile = strings.TrimSpace(*in.QualityProfile)
	}
	if in.TVDBID != nil {
		if *in.TVDBID < 0 {
			fieldErrs = append(fieldErrs, FieldError{Field: "tvdb_id", Message: "must be >= 0"})
		} else {
			mon.TVDBID = *in.TVDBID
		}
	}
	for i, ep := range in.Episodes {
		if ep.Season < 0 || ep.Episode <= 0 {
			fieldErrs = append(fieldErrs, FieldError{
				Field:   fmt.Sprintf("episodes[%d]", i),
				Message: "season must be >= 0 and episode must be > 0",
			})
		}
	}
	if len(fieldErrs) > 0 {
		writeValidationError(w, fieldErrs)
		return
	}

	updated, err := st.UpsertMonitor(ctx, mon)
	if err != nil {
		h.log.Warn("aiolib patch monitor", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to update monitor")
		return
	}

	var eps []aiolib.EpisodeMonitor
	if updated.MediaType == aiolib.MediaShow {
		if in.ReapplyMode || len(in.Episodes) > 0 {
			epInfos, err := h.resolveEpisodeInfos(ctx, updated.CatalogKey, in.Episodes)
			if err != nil {
				h.log.Warn("aiolib resolve episodes on patch", "catalog_key", key, "err", err)
				writeError(w, http.StatusInternalServerError, "internal", "failed to resolve show episodes")
				return
			}
			if len(epInfos) > 0 {
				eps, err = st.ApplyMonitorMode(ctx, updated.CatalogKey, epInfos)
				if err != nil {
					h.log.Warn("aiolib apply mode on patch", "catalog_key", key, "err", err)
					writeError(w, http.StatusInternalServerError, "internal", "failed to apply monitor mode")
					return
				}
			}
		}
		if eps == nil {
			eps, _ = st.ListEpisodeMonitors(ctx, updated.CatalogKey, false)
		}
	}
	rels, _ := st.ListValidatedReleases(ctx, updated.CatalogKey)
	tags, _ := h.aiolibTitleTags(ctx, updated.CatalogKey)
	allQueue, _ := st.ListQueue(ctx, "")
	var jobs []aiolib.QueueItem
	for _, j := range allQueue {
		if j.CatalogKey == key {
			jobs = append(jobs, j)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"monitor":  buildMonitorView(updated, eps, rels, jobs, tags),
		"episodes": toEpisodeMonitorViews(eps),
	})
}

// DELETE /api/library/monitors/{key}
func (h *Handler) handleAIOLibDeleteMonitor(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	key, ok := parseAIOLibKey(w, r.PathValue("key"))
	if !ok {
		return
	}
	nzbKeys, kerr := st.MonitorNZBKeys(r.Context(), key)
	if kerr != nil {
		h.log.Warn("aiolib delete monitor: list nzb keys", "catalog_key", key, "err", kerr)
	}
	existed, err := st.DeleteMonitor(r.Context(), key)
	if err != nil {
		h.log.Warn("aiolib delete monitor", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to delete monitor")
		return
	}
	if !existed {
		writeError(w, http.StatusNotFound, "not_found", "no such monitored title")
		return
	}
	// The user removed the title: drop its durable .nzb files unless another
	// validated release still references the same content.
	if d := h.aiolibDeps(); d != nil && len(nzbKeys) > 0 {
		if del, ok := d.NZBStore.(aiolib.NZBDeleter); ok {
			if derr := aiolib.DeleteUnreferencedNZBs(r.Context(), st, del, nzbKeys); derr != nil {
				h.log.Warn("aiolib delete monitor: delete nzbs", "catalog_key", key, "err", derr)
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// PATCH /api/library/monitors/{key}/episodes
func (h *Handler) handleAIOLibPatchEpisodes(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	key, ok := parseAIOLibKey(w, r.PathValue("key"))
	if !ok {
		return
	}
	ctx := r.Context()
	mon, err := st.GetMonitor(ctx, key)
	if errors.Is(err, aiolib.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such monitored title")
		return
	}
	if err != nil {
		h.log.Warn("aiolib get monitor for episodes", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load monitor")
		return
	}
	if mon.MediaType != aiolib.MediaShow {
		writeValidationError(w, []FieldError{{Field: "key", Message: "episode monitors only apply to shows"}})
		return
	}

	type episodeToggle struct {
		Season    int    `json:"season"`
		Episode   int    `json:"episode"`
		Monitored bool   `json:"monitored"`
		AirDate   *int64 `json:"air_date,omitempty"`
	}
	type seasonToggle struct {
		Season    int  `json:"season"`
		Monitored bool `json:"monitored"`
	}
	var in struct {
		Episodes  []episodeToggle `json:"episodes,omitempty"`
		Seasons   []seasonToggle  `json:"seasons,omitempty"`
		Season    *int            `json:"season,omitempty"`
		Episode   *int            `json:"episode,omitempty"`
		Monitored *bool           `json:"monitored,omitempty"`
		AirDate   *int64          `json:"air_date,omitempty"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}

	var fieldErrs []FieldError
	hasSingle := in.Season != nil || in.Episode != nil || in.Monitored != nil
	if hasSingle {
		if in.Season == nil {
			fieldErrs = append(fieldErrs, FieldError{Field: "season", Message: "season is required"})
		} else if *in.Season < 0 {
			fieldErrs = append(fieldErrs, FieldError{Field: "season", Message: "must be >= 0"})
		}
		if in.Monitored == nil {
			fieldErrs = append(fieldErrs, FieldError{Field: "monitored", Message: "monitored is required"})
		}
		if in.Episode != nil && *in.Episode <= 0 {
			fieldErrs = append(fieldErrs, FieldError{Field: "episode", Message: "must be > 0"})
		}
	}
	for i, s := range in.Seasons {
		if s.Season < 0 {
			fieldErrs = append(fieldErrs, FieldError{Field: fmt.Sprintf("seasons[%d].season", i), Message: "must be >= 0"})
		}
	}
	for i, e := range in.Episodes {
		if e.Season < 0 || e.Episode <= 0 {
			fieldErrs = append(fieldErrs, FieldError{Field: fmt.Sprintf("episodes[%d]", i), Message: "season must be >= 0 and episode must be > 0"})
		}
	}
	if !hasSingle && len(in.Seasons) == 0 && len(in.Episodes) == 0 {
		fieldErrs = append(fieldErrs, FieldError{Field: "episodes", Message: "at least one season or episode toggle is required"})
	}
	if len(fieldErrs) > 0 {
		writeValidationError(w, fieldErrs)
		return
	}

	existing, err := st.ListEpisodeMonitors(ctx, key, false)
	if err != nil {
		h.log.Warn("aiolib list existing episodes", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load episode monitors")
		return
	}
	existingByKey := make(map[[2]int]aiolib.EpisodeMonitor, len(existing))
	bySeason := make(map[int][]aiolib.EpisodeMonitor)
	for _, e := range existing {
		existingByKey[[2]int{e.Season, e.Episode}] = e
		bySeason[e.Season] = append(bySeason[e.Season], e)
	}

	// Normalize single convenience fields into bulk slices.
	seasons := append([]seasonToggle(nil), in.Seasons...)
	episodes := append([]episodeToggle(nil), in.Episodes...)
	if hasSingle {
		if in.Episode != nil {
			episodes = append(episodes, episodeToggle{
				Season:    *in.Season,
				Episode:   *in.Episode,
				Monitored: *in.Monitored,
				AirDate:   in.AirDate,
			})
		} else {
			seasons = append(seasons, seasonToggle{
				Season:    *in.Season,
				Monitored: *in.Monitored,
			})
		}
	}

	merged := make(map[[2]int]aiolib.EpisodeMonitor)
	for _, s := range seasons {
		seasonEps := bySeason[s.Season]
		if len(seasonEps) == 0 {
			writeError(w, http.StatusNotFound, "not_found", fmt.Sprintf("no episodes found for season %d", s.Season))
			return
		}
		for _, e := range seasonEps {
			e.Monitored = s.Monitored
			merged[[2]int{e.Season, e.Episode}] = e
		}
	}
	for _, e := range episodes {
		epKey := [2]int{e.Season, e.Episode}
		row := aiolib.EpisodeMonitor{
			CatalogKey: key,
			Season:     e.Season,
			Episode:    e.Episode,
			Monitored:  e.Monitored,
		}
		if cur, ok := existingByKey[epKey]; ok {
			row.AirDate = cur.AirDate
		}
		if e.AirDate != nil {
			row.AirDate = *e.AirDate
		}
		merged[epKey] = row
	}

	updates := make([]aiolib.EpisodeMonitor, 0, len(merged))
	for _, row := range merged {
		updates = append(updates, row)
	}
	sort.Slice(updates, func(i, j int) bool {
		if updates[i].Season != updates[j].Season {
			return updates[i].Season < updates[j].Season
		}
		return updates[i].Episode < updates[j].Episode
	})

	if err := st.SetEpisodeMonitors(ctx, updates); err != nil {
		h.log.Warn("aiolib set episode monitors", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to update episode monitors")
		return
	}
	after, err := st.ListEpisodeMonitors(ctx, key, false)
	if err != nil {
		h.log.Warn("aiolib reload episode monitors", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to reload episode monitors")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"episodes": toEpisodeMonitorViews(after),
		"updated":  len(updates),
	})
}

// POST /api/library/monitors/{key}/search
func (h *Handler) handleAIOLibSearchMonitor(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	key, ok := parseAIOLibKey(w, r.PathValue("key"))
	if !ok {
		return
	}
	ctx := r.Context()
	mon, err := st.GetMonitor(ctx, key)
	if errors.Is(err, aiolib.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such monitored title")
		return
	}
	if err != nil {
		h.log.Warn("aiolib get monitor for search", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load monitor")
		return
	}

	var in struct {
		Season  *int   `json:"season,omitempty"`
		Episode *int   `json:"episode,omitempty"`
		Reason  string `json:"reason,omitempty"`
	}
	if err := decodeAIOLibOptionalJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}

	reason := strings.TrimSpace(in.Reason)
	if reason == "" {
		reason = aiolib.ReasonManual
	}
	var fieldErrs []FieldError
	if !validQueueReason(reason) {
		fieldErrs = append(fieldErrs, FieldError{Field: "reason", Message: fmt.Sprintf("invalid queue reason %q", reason)})
	}
	if in.Season != nil && *in.Season < 0 {
		fieldErrs = append(fieldErrs, FieldError{Field: "season", Message: "must be >= 0"})
	}
	if in.Episode != nil && *in.Episode <= 0 {
		fieldErrs = append(fieldErrs, FieldError{Field: "episode", Message: "must be > 0"})
	}
	if in.Episode != nil && in.Season == nil {
		fieldErrs = append(fieldErrs, FieldError{Field: "season", Message: "season is required when episode is set"})
	}
	if mon.MediaType == aiolib.MediaMovie && (in.Season != nil || in.Episode != nil) {
		fieldErrs = append(fieldErrs, FieldError{Field: "season", Message: "season and episode do not apply to movies"})
	}
	if len(fieldErrs) > 0 {
		writeValidationError(w, fieldErrs)
		return
	}

	released := h.aiolibReleaseDeferredForKey(ctx, st, key)
	items, createdCount, err := h.enqueueMonitorSearch(ctx, st, mon, in.Season, in.Episode, reason)
	if errors.Is(err, aiolib.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no matching episodes found for season")
		return
	}
	if err != nil {
		h.log.Warn("aiolib enqueue search", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to enqueue search")
		return
	}
	if createdCount > 0 || released > 0 {
		h.aiolibWakeWorker()
	}

	writeJSON(w, http.StatusAccepted, map[string]any{
		"queued":  toQueueItemViews(items),
		"created": createdCount,
	})
}

func (h *Handler) aiolibReleaseDeferredForKey(ctx context.Context, st *aiolib.Store, catalogKey int64) int64 {
	released, err := st.ReleaseBudgetDeferredForCatalogKey(ctx, catalogKey)
	if err != nil {
		h.log.Warn("aiolib release budget-deferred jobs", "catalog_key", catalogKey, "err", err)
		return 0
	}
	return released
}

func (h *Handler) enqueueMonitorSearch(ctx context.Context, st *aiolib.Store, mon aiolib.Monitor, season, episode *int, reason string) ([]aiolib.QueueItem, int, error) {
	if mon.MediaType == aiolib.MediaMovie {
		item, created, err := st.Enqueue(ctx, mon.CatalogKey, 0, 0, reason, 0)
		if err != nil {
			return nil, 0, err
		}
		n := 0
		if created {
			n = 1
		}
		return []aiolib.QueueItem{item}, n, nil
	}
	if season != nil && episode != nil {
		item, created, err := st.Enqueue(ctx, mon.CatalogKey, *season, *episode, reason, 0)
		if err != nil {
			return nil, 0, err
		}
		n := 0
		if created {
			n = 1
		}
		return []aiolib.QueueItem{item}, n, nil
	}
	if season != nil {
		allEps, err := st.ListEpisodeMonitors(ctx, mon.CatalogKey, false)
		if err != nil {
			return nil, 0, err
		}
		var inSeason []aiolib.EpisodeMonitor
		var monInSeason []aiolib.EpisodeMonitor
		for _, e := range allEps {
			if e.Season == *season {
				inSeason = append(inSeason, e)
				if e.Monitored {
					monInSeason = append(monInSeason, e)
				}
			}
		}
		if len(inSeason) == 0 {
			return nil, 0, aiolib.ErrNotFound
		}
		targets := monInSeason
		if len(targets) == 0 {
			targets = inSeason
		}
		var queued []aiolib.QueueItem
		createdCount := 0
		for _, e := range targets {
			it, created, err := st.Enqueue(ctx, mon.CatalogKey, e.Season, e.Episode, reason, 0)
			if err != nil {
				return nil, 0, err
			}
			queued = append(queued, it)
			if created {
				createdCount++
			}
		}
		return queued, createdCount, nil
	}

	monEps, err := st.ListEpisodeMonitors(ctx, mon.CatalogKey, true)
	if err != nil {
		return nil, 0, err
	}
	if len(monEps) == 0 {
		if mon.MonitorMode == aiolib.ModeNone {
			return nil, 0, nil
		}
		item, created, err := st.Enqueue(ctx, mon.CatalogKey, 0, 0, reason, 0)
		if err != nil {
			return nil, 0, err
		}
		n := 0
		if created {
			n = 1
		}
		return []aiolib.QueueItem{item}, n, nil
	}
	var queued []aiolib.QueueItem
	createdCount := 0
	for _, e := range monEps {
		it, created, err := st.Enqueue(ctx, mon.CatalogKey, e.Season, e.Episode, reason, 0)
		if err != nil {
			return nil, 0, err
		}
		queued = append(queued, it)
		if created {
			createdCount++
		}
	}
	return queued, createdCount, nil
}

// GET /api/library/monitors/{key}/candidates
func (h *Handler) handleAIOLibListCandidates(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	d := h.aiolibDeps()
	if d.Indexers == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "indexers are not configured")
		return
	}
	key, ok := parseAIOLibKey(w, r.PathValue("key"))
	if !ok {
		return
	}
	ctx := r.Context()
	mon, err := st.GetMonitor(ctx, key)
	if errors.Is(err, aiolib.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such monitored title")
		return
	}
	if err != nil {
		h.log.Warn("aiolib get monitor for candidates", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load monitor")
		return
	}

	q := r.URL.Query()
	var (
		season, episode int
		hasSeason       bool
		hasEpisode      bool
		fieldErrs       []FieldError
	)
	if raw := strings.TrimSpace(q.Get("season")); raw != "" {
		hasSeason = true
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			fieldErrs = append(fieldErrs, FieldError{Field: "season", Message: "must be a non-negative integer"})
		} else {
			season = n
		}
	}
	if raw := strings.TrimSpace(q.Get("episode")); raw != "" {
		hasEpisode = true
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			fieldErrs = append(fieldErrs, FieldError{Field: "episode", Message: "must be a positive integer"})
		} else {
			episode = n
		}
	}
	if hasEpisode && !hasSeason {
		fieldErrs = append(fieldErrs, FieldError{Field: "season", Message: "season is required when episode is set"})
	}
	if mon.MediaType == aiolib.MediaMovie && (hasSeason || hasEpisode) {
		fieldErrs = append(fieldErrs, FieldError{Field: "season", Message: "season and episode do not apply to movies"})
	}
	if len(fieldErrs) > 0 {
		writeValidationError(w, fieldErrs)
		return
	}

	profile := strings.TrimSpace(q.Get("profile"))
	if profile == "" {
		profile = mon.QualityProfile
	}

	target, err := h.resolveAIOLibTarget(ctx, mon, season, episode, profile)
	if err != nil {
		h.log.Warn("aiolib resolve candidate search target", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to resolve search target")
		return
	}

	indexers := d.Indexers.Indexers()
	if len(indexers) == 0 {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no indexers configured")
		return
	}

	var (
		rawReleases []core.Release
		idxErrors   []string
	)
	for _, idx := range indexers {
		name := idx.Name()
		if err := st.RecordInteractive(ctx, name); err != nil {
			h.log.Warn("aiolib record interactive call", "indexer", name, "err", err)
		}
		rels, serr := idx.Search(ctx, target.Request)
		if serr != nil {
			idxErrors = append(idxErrors, fmt.Sprintf("%s: %v", name, serr))
			continue
		}
		for _, rel := range rels {
			if rel.Indexer == "" {
				rel.Indexer = name
			}
			rel.ID = aiolibReleaseID(rel)
			rawReleases = append(rawReleases, rel)
		}
	}
	if len(rawReleases) == 0 && len(idxErrors) == len(indexers) {
		writeError(w, http.StatusBadGateway, "indexer_error", strings.Join(idxErrors, "; "))
		return
	}

	merged := dedupeAIOLibReleases(rawReleases)
	ranker := d.Ranker
	if ranker == nil {
		ranker = aiolib.CandidateRankerFunc(aiolib.DefaultRankCandidates)
	}
	ranked, err := ranker.Rank(ctx, target, merged)
	if err != nil {
		h.log.Warn("aiolib rank candidates", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to rank candidates")
		return
	}

	badMap, err := h.aiolibBlockedMap(ctx, ranked)
	if err != nil {
		h.log.Warn("aiolib check blocklist", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to check blocklist")
		return
	}

	now := h.aiolibNow()
	h.aiolibCandidates.put(key, ranked, now)

	views := make([]aiolibCandidateView, 0, len(ranked))
	for _, rel := range ranked {
		id := aiolibReleaseID(rel)
		var ageHours float64
		var pubDate string
		if !rel.PubDate.IsZero() {
			pubDate = rel.PubDate.UTC().Format(time.RFC3339)
			hours := now.Sub(rel.PubDate).Hours()
			if hours < 0 {
				hours = 0
			}
			ageHours = math.Round(hours*10) / 10
		}
		views = append(views, aiolibCandidateView{
			ReleaseID: id,
			GUID:      rel.GUID,
			Title:     rel.Name,
			Indexer:   rel.Indexer,
			SizeBytes: rel.Size,
			AgeHours:  ageHours,
			PubDate:   pubDate,
			Score:     rel.Score,
			Grabs:     rel.Grabs,
			Bad:       badMap[id],
			Password:  rel.Password,
			Info:      rel.Info,
		})
	}

	resp := map[string]any{
		"catalog_key":     key,
		"season":          season,
		"episode":         episode,
		"quality_profile": target.QualityProfile,
		"candidates":      views,
	}
	if len(idxErrors) > 0 {
		resp["errors"] = idxErrors
	}
	writeJSON(w, http.StatusOK, resp)
}

func (h *Handler) resolveAIOLibTarget(ctx context.Context, mon aiolib.Monitor, season, episode int, profile string) (aiolib.SearchTarget, error) {
	if d := h.aiolibDeps(); d != nil && d.Targets != nil {
		job := aiolib.QueueItem{
			CatalogKey: mon.CatalogKey,
			Season:     season,
			Episode:    episode,
			Reason:     aiolib.ReasonManual,
		}
		t, err := d.Targets.ResolveTarget(ctx, job, &mon)
		if err != nil {
			return aiolib.SearchTarget{}, err
		}
		if profile != "" {
			t.QualityProfile = profile
		} else if t.QualityProfile == "" {
			t.QualityProfile = mon.QualityProfile
		}
		return t, nil
	}
	req := core.SearchRequest{
		Type:    core.TypeMovie,
		IDs:     core.IDs{TMDB: mon.TMDBID, TVDB: mon.TVDBID},
		Season:  season,
		Episode: episode,
	}
	if mon.MediaType == aiolib.MediaShow || season > 0 || episode > 0 {
		req.Type = core.TypeEpisode
	}
	if h.deps.CatalogHelper != nil {
		if rk := core.RatingKey(mon.CatalogKey); rk.Valid() {
			if title, err := h.deps.CatalogHelper.TitleDetail(ctx, rk); err == nil && title != nil {
				req.Title = title.Title
				req.Year = title.Year
				if req.IDs.IMDB == "" {
					req.IDs.IMDB = title.IDs.IMDB
				}
				if req.IDs.TVDB == 0 {
					req.IDs.TVDB = title.IDs.TVDB
				}
			}
		}
	}
	return aiolib.SearchTarget{
		Request:        req,
		QualityProfile: profile,
	}, nil
}

func (h *Handler) aiolibBlockedMap(ctx context.Context, releases []core.Release) (map[string]bool, error) {
	out := make(map[string]bool, len(releases))
	d := h.aiolibDeps()
	if d == nil || d.Blocklist == nil || len(releases) == 0 {
		return out, nil
	}
	ids := make([]string, 0, len(releases))
	for _, r := range releases {
		if id := aiolibReleaseID(r); id != "" {
			ids = append(ids, id)
		}
	}
	if batch, ok := d.Blocklist.(core.ReleaseBatchBlockChecker); ok {
		return batch.ReleasesBlocked(ctx, ids)
	}
	for _, id := range ids {
		if _, seen := out[id]; seen {
			continue
		}
		blocked, err := d.Blocklist.ReleaseBlocked(ctx, id)
		if err != nil {
			return nil, err
		}
		out[id] = blocked
	}
	return out, nil
}

// POST /api/library/monitors/{key}/grab
func (h *Handler) handleAIOLibGrabCandidate(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	d := h.aiolibDeps()
	if d.Indexers == nil || d.Validator == nil || d.NZBStore == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "grab requires indexers, validator, and nzb store")
		return
	}
	key, ok := parseAIOLibKey(w, r.PathValue("key"))
	if !ok {
		return
	}
	ctx := r.Context()
	mon, err := st.GetMonitor(ctx, key)
	if errors.Is(err, aiolib.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such monitored title")
		return
	}
	if err != nil {
		h.log.Warn("aiolib get monitor for grab", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load monitor")
		return
	}

	var in struct {
		ReleaseID      string `json:"release_id"`
		Season         int    `json:"season,omitempty"`
		Episode        int    `json:"episode,omitempty"`
		QualityProfile string `json:"quality_profile,omitempty"`
	}
	if err := decodeJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	in.ReleaseID = strings.TrimSpace(in.ReleaseID)
	in.QualityProfile = strings.TrimSpace(in.QualityProfile)

	var fieldErrs []FieldError
	if in.ReleaseID == "" {
		fieldErrs = append(fieldErrs, FieldError{Field: "release_id", Message: "release_id is required"})
	}
	if in.Season < 0 {
		fieldErrs = append(fieldErrs, FieldError{Field: "season", Message: "must be >= 0"})
	}
	if in.Episode < 0 {
		fieldErrs = append(fieldErrs, FieldError{Field: "episode", Message: "must be >= 0"})
	}
	if mon.MediaType == aiolib.MediaMovie && (in.Season != 0 || in.Episode != 0) {
		fieldErrs = append(fieldErrs, FieldError{Field: "season", Message: "season and episode do not apply to movies"})
	}
	if len(fieldErrs) > 0 {
		writeValidationError(w, fieldErrs)
		return
	}

	now := h.aiolibNow()
	cand, found := h.aiolibCandidates.get(key, in.ReleaseID, now)
	if !found && d.LookupCandidate != nil {
		cand, found = d.LookupCandidate(ctx, key, in.ReleaseID)
	}
	if !found {
		writeError(w, http.StatusNotFound, "unknown_release", "candidate release not found; run interactive search first")
		return
	}

	indexers := d.Indexers.Indexers()
	idxByName := make(map[string]aiolib.BudgetedIndexer, len(indexers))
	for _, idx := range indexers {
		idxByName[idx.Name()] = idx
	}

	copies := make([]core.Release, 0, 1+len(cand.Fallbacks))
	copies = append(copies, cand)
	copies = append(copies, cand.Fallbacks...)

	var (
		nzbData     []byte
		fetchedCopy core.Release
		fetched     bool
		anyNotFound bool
		lastErr     error
	)
	for _, rel := range copies {
		idx, ok := idxByName[rel.Indexer]
		if !ok {
			continue
		}
		if err := st.RecordInteractive(ctx, idx.Name()); err != nil {
			h.log.Warn("aiolib record interactive grab", "indexer", idx.Name(), "err", err)
		}
		data, ferr := idx.FetchNZB(ctx, rel)
		if ferr == nil {
			nzbData = data
			fetchedCopy = rel
			fetched = true
			break
		}
		if errors.Is(ferr, core.ErrNotFound) {
			anyNotFound = true
		}
		lastErr = ferr
	}
	if !fetched {
		if anyNotFound {
			h.aiolibMarkBad(ctx, aiolibReleaseID(cand), fmt.Sprintf("nzb unavailable: %v", lastErr))
			writeError(w, http.StatusNotFound, "nzb_unavailable", "candidate NZB is no longer available from the indexer")
			return
		}
		if lastErr == nil {
			writeError(w, http.StatusServiceUnavailable, "unavailable", fmt.Sprintf("indexer %q is not available", cand.Indexer))
			return
		}
		writeError(w, http.StatusBadGateway, "fetch_failed", fmt.Sprintf("failed to fetch NZB: %v", lastErr))
		return
	}

	verdict, verr := d.Validator.Validate(ctx, nzbData)
	if verr != nil && !errors.Is(verr, nzb.ErrInvalid) {
		writeError(w, http.StatusBadGateway, "validation_error", fmt.Sprintf("release validation failed: %v", verr))
		return
	}
	if verr != nil || !verdict.Playable() {
		reason := strings.TrimSpace(verdict.Reason)
		if reason == "" && verr != nil {
			reason = fmt.Sprintf("invalid nzb: %v", verr)
		}
		if reason == "" {
			reason = string(verdict.Status)
		}
		h.aiolibMarkBad(ctx, aiolibReleaseID(fetchedCopy), reason)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": map[string]any{
				"code":    "validation_failed",
				"message": reason,
			},
			"verdict": toVerdictView(verdict),
		})
		return
	}

	storedID := aiolibReleaseID(fetchedCopy)
	blobKey, err := d.NZBStore.PutNZB(ctx, storedID, nzbData)
	if err != nil {
		h.log.Warn("aiolib put nzb on grab", "release_id", storedID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to persist validated NZB")
		return
	}
	profile := in.QualityProfile
	if profile == "" {
		profile = mon.QualityProfile
	}
	stored, err := st.UpsertValidatedRelease(ctx, aiolib.ValidatedRelease{
		CatalogKey:     key,
		Season:         in.Season,
		Episode:        in.Episode,
		ReleaseID:      storedID,
		ReleaseTitle:   fetchedCopy.Name,
		Indexer:        fetchedCopy.Indexer,
		QualityProfile: profile,
		SizeBytes:      fetchedCopy.Size,
		NZBBlobKey:     blobKey,
		Status:         aiolib.ReleaseReady,
		PAR2Repairable: verdict.Status == aiolib.StatusRepairable,
		CheckedAt:      now.Unix(),
		NextCheckAt:    now.Add(h.aiolibRecheckInterval()).Unix(),
		CheckStage:     0,
	})
	if err != nil {
		h.log.Warn("aiolib upsert validated release on grab", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to save validated release")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"release": toValidatedReleaseView(stored),
		"verdict": toVerdictView(verdict),
	})
}

// POST /api/library/monitors/{key}/reverify
func (h *Handler) handleAIOLibReverifyMonitor(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	d := h.aiolibDeps()
	nzbReader := h.aiolibNZBReader()
	if d.Validator == nil || nzbReader == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "reverify requires validator and nzb reader")
		return
	}
	key, ok := parseAIOLibKey(w, r.PathValue("key"))
	if !ok {
		return
	}
	ctx := r.Context()
	mon, err := st.GetMonitor(ctx, key)
	if errors.Is(err, aiolib.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such monitored title")
		return
	}
	if err != nil {
		h.log.Warn("aiolib get monitor for reverify", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load monitor")
		return
	}

	var in struct {
		Season         int    `json:"season,omitempty"`
		Episode        int    `json:"episode,omitempty"`
		QualityProfile string `json:"quality_profile,omitempty"`
		ReleaseID      string `json:"release_id,omitempty"`
		Replace        bool   `json:"replace,omitempty"`
	}
	if err := decodeAIOLibOptionalJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	var fieldErrs []FieldError
	if in.Season < 0 {
		fieldErrs = append(fieldErrs, FieldError{Field: "season", Message: "must be >= 0"})
	}
	if in.Episode < 0 {
		fieldErrs = append(fieldErrs, FieldError{Field: "episode", Message: "must be >= 0"})
	}
	if len(fieldErrs) > 0 {
		writeValidationError(w, fieldErrs)
		return
	}

	rel, err := findTargetRelease(ctx, st, mon, in.Season, in.Episode, strings.TrimSpace(in.QualityProfile), strings.TrimSpace(in.ReleaseID))
	if errors.Is(err, aiolib.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no validated release found for this title")
		return
	}
	if err != nil {
		h.log.Warn("aiolib lookup release for reverify", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load validated release")
		return
	}

	nzbData, err := nzbReader.GetNZB(ctx, rel.NZBBlobKey)
	if err != nil {
		if errors.Is(err, aiolib.ErrNotFound) || errors.Is(err, core.ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			writeError(w, http.StatusNotFound, "nzb_missing", "stored NZB blob is missing")
			return
		}
		h.log.Warn("aiolib read nzb for reverify", "blob_key", rel.NZBBlobKey, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to read stored NZB")
		return
	}

	verdict, verr := d.Validator.Validate(ctx, nzbData)
	if verr != nil && !errors.Is(verr, nzb.ErrInvalid) {
		writeError(w, http.StatusBadGateway, "validation_error", fmt.Sprintf("reverify validation failed: %v", verr))
		return
	}

	now := h.aiolibNow()
	playable := verr == nil && verdict.Playable()
	if playable {
		nextCheck := now.Add(h.aiolibRecheckInterval()).Unix()
		par2Rep := verdict.Status == aiolib.StatusRepairable
		if par2Rep != rel.PAR2Repairable {
			rel.Status = aiolib.ReleaseReady
			rel.PAR2Repairable = par2Rep
			rel.CheckedAt = now.Unix()
			rel.NextCheckAt = nextCheck
			rel, err = st.UpsertValidatedRelease(ctx, rel)
		} else {
			err = st.RecordRecheck(ctx, rel.ID, aiolib.ReleaseReady, rel.CheckStage, nextCheck)
			if err == nil {
				rel, err = st.GetValidatedRelease(ctx, rel.CatalogKey, rel.Season, rel.Episode, rel.QualityProfile)
			}
		}
		if err != nil {
			h.log.Warn("aiolib record recheck ready", "release_id", rel.ReleaseID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal", "failed to update release status")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"playable": true,
			"release":  toValidatedReleaseView(rel),
			"verdict":  toVerdictView(verdict),
		})
		return
	}

	if err := st.RecordRecheck(ctx, rel.ID, aiolib.ReleaseDecayed, rel.CheckStage, 0); err != nil {
		h.log.Warn("aiolib record recheck decayed", "release_id", rel.ReleaseID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to mark release decayed")
		return
	}
	rel, err = st.GetValidatedRelease(ctx, rel.CatalogKey, rel.Season, rel.Episode, rel.QualityProfile)
	if err != nil {
		h.log.Warn("aiolib reload decayed release", "release_id", rel.ReleaseID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to reload release")
		return
	}

	resp := map[string]any{
		"playable": false,
		"release":  toValidatedReleaseView(rel),
		"verdict":  toVerdictView(verdict),
	}
	if in.Replace {
		reason := strings.TrimSpace(verdict.Reason)
		if reason == "" {
			reason = "reverify failed"
		}
		h.aiolibMarkBad(ctx, rel.ReleaseID, reason)
		released := h.aiolibReleaseDeferredForKey(ctx, st, rel.CatalogKey)
		job, created, qerr := st.Enqueue(ctx, rel.CatalogKey, rel.Season, rel.Episode, aiolib.ReasonDecayReplace, 0)
		if qerr != nil {
			h.log.Warn("aiolib enqueue replacement after reverify", "catalog_key", key, "err", qerr)
			writeError(w, http.StatusInternalServerError, "internal", "failed to enqueue replacement")
			return
		}
		if created || released > 0 {
			h.aiolibWakeWorker()
		}
		resp["queued"] = toQueueItemView(job)
	}
	writeJSON(w, http.StatusOK, resp)
}

// POST /api/library/monitors/{key}/blocklist
func (h *Handler) handleAIOLibBlocklistMonitor(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	key, ok := parseAIOLibKey(w, r.PathValue("key"))
	if !ok {
		return
	}
	ctx := r.Context()
	mon, err := st.GetMonitor(ctx, key)
	if errors.Is(err, aiolib.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no such monitored title")
		return
	}
	if err != nil {
		h.log.Warn("aiolib get monitor for blocklist", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load monitor")
		return
	}

	var in struct {
		Season         int    `json:"season,omitempty"`
		Episode        int    `json:"episode,omitempty"`
		QualityProfile string `json:"quality_profile,omitempty"`
		ReleaseID      string `json:"release_id,omitempty"`
		Reason         string `json:"reason,omitempty"`
	}
	if err := decodeAIOLibOptionalJSON(r, &in); err != nil {
		writeError(w, http.StatusBadRequest, "bad_json", err.Error())
		return
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if in.Reason == "" {
		in.Reason = "manual blocklist"
	}
	var fieldErrs []FieldError
	if in.Season < 0 {
		fieldErrs = append(fieldErrs, FieldError{Field: "season", Message: "must be >= 0"})
	}
	if in.Episode < 0 {
		fieldErrs = append(fieldErrs, FieldError{Field: "episode", Message: "must be >= 0"})
	}
	if len(in.Reason) > aiolibMaxReasonLen {
		fieldErrs = append(fieldErrs, FieldError{Field: "reason", Message: "reason is too long"})
	}
	if len(fieldErrs) > 0 {
		writeValidationError(w, fieldErrs)
		return
	}

	rel, err := findTargetRelease(ctx, st, mon, in.Season, in.Episode, strings.TrimSpace(in.QualityProfile), strings.TrimSpace(in.ReleaseID))
	if errors.Is(err, aiolib.ErrNotFound) {
		writeError(w, http.StatusNotFound, "not_found", "no validated release found to blocklist")
		return
	}
	if err != nil {
		h.log.Warn("aiolib lookup release for blocklist", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load validated release")
		return
	}

	if d := h.aiolibDeps(); d != nil && d.Blocklist != nil {
		if err := d.Blocklist.MarkBad(ctx, rel.ReleaseID, in.Reason); err != nil {
			h.log.Warn("aiolib blocklist mark bad", "release_id", rel.ReleaseID, "err", err)
			writeError(w, http.StatusInternalServerError, "internal", "failed to record blocklist entry")
			return
		}
	}
	if err := st.SetReleaseStatus(ctx, rel.ID, aiolib.ReleaseDecayed); err != nil {
		h.log.Warn("aiolib mark release decayed on blocklist", "release_id", rel.ReleaseID, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to update release status")
		return
	}
	rel.Status = aiolib.ReleaseDecayed

	released := h.aiolibReleaseDeferredForKey(ctx, st, rel.CatalogKey)
	job, created, err := st.Enqueue(ctx, rel.CatalogKey, rel.Season, rel.Episode, aiolib.ReasonDecayReplace, 0)
	if err != nil {
		h.log.Warn("aiolib enqueue replacement on blocklist", "catalog_key", key, "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to enqueue replacement")
		return
	}
	if created || released > 0 {
		h.aiolibWakeWorker()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"blocklisted_release_id": rel.ReleaseID,
		"reason":                 in.Reason,
		"release":                toValidatedReleaseView(rel),
		"queued":                 toQueueItemView(job),
		"created":                created,
	})
}

// GET /api/library/activity
func (h *Handler) handleAIOLibActivity(w http.ResponseWriter, r *http.Request) {
	st, ok := h.aiolibRequireStore(w)
	if !ok {
		return
	}
	stateFilter := strings.TrimSpace(r.URL.Query().Get("state"))
	if !validQueueState(stateFilter) {
		writeValidationError(w, []FieldError{{Field: "state", Message: "invalid queue state filter"}})
		return
	}

	limit, offset, vErrs := parseActivityPaging(r)
	if len(vErrs) > 0 {
		writeValidationError(w, vErrs)
		return
	}

	ctx := r.Context()
	stateCounts, err := st.QueueStateCounts(ctx)
	if err != nil {
		h.log.Warn("aiolib activity queue counts", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load validation queue")
		return
	}
	counts := map[string]int{
		aiolib.QueueQueued:  0,
		aiolib.QueueRunning: 0,
		aiolib.QueueFailed:  0,
		aiolib.QueueDone:    0,
	}
	for k, v := range stateCounts {
		counts[k] = v
	}
	queue, queueTotal, err := st.ListQueuePage(ctx, stateFilter, limit, offset, counts)
	if err != nil {
		h.log.Warn("aiolib activity list queue", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load validation queue")
		return
	}
	failedJobs, _, err := st.ListQueuePage(ctx, aiolib.QueueFailed, aiolibActivityDefaultLimit, 0, counts)
	if err != nil {
		h.log.Warn("aiolib activity list failed jobs", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load validation queue")
		return
	}

	budgets, err := h.aiolibBudgetViews(ctx, st)
	if err != nil {
		h.log.Warn("aiolib activity budgets", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load indexer budgets")
		return
	}

	releaseCounts, err := st.ReleaseStatusCounts(ctx)
	if err != nil {
		h.log.Warn("aiolib activity release counts", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load validated releases")
		return
	}
	decayedRels, err := st.ListRecentReleasesByStatus(ctx, aiolib.ReleaseDecayed, aiolibActivityDefaultLimit)
	if err != nil {
		h.log.Warn("aiolib activity list decayed releases", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load validated releases")
		return
	}
	failedRels, err := st.ListRecentReleasesByStatus(ctx, aiolib.ReleaseFailed, aiolibActivityDefaultLimit)
	if err != nil {
		h.log.Warn("aiolib activity list failed releases", "err", err)
		writeError(w, http.StatusInternalServerError, "internal", "failed to load validated releases")
		return
	}
	keySet := make(map[int64]struct{}, len(queue)+len(failedJobs)+len(decayedRels)+len(failedRels))
	addKey := func(k int64) {
		if k > 0 {
			keySet[k] = struct{}{}
		}
	}
	for _, q := range queue {
		addKey(q.CatalogKey)
	}
	for _, q := range failedJobs {
		addKey(q.CatalogKey)
	}
	for _, rel := range decayedRels {
		addKey(rel.CatalogKey)
	}
	for _, rel := range failedRels {
		addKey(rel.CatalogKey)
	}
	pageKeys := make([]int64, 0, len(keySet))
	for k := range keySet {
		pageKeys = append(pageKeys, k)
	}
	monitorsByKey, err := st.ListMonitorsByKeys(ctx, pageKeys)
	if err != nil {
		h.log.Warn("aiolib activity monitors batch", "err", err)
		monitorsByKey = nil
	}
	storedTitles := h.aiolibStoredTitlesBatch(ctx, pageKeys)
	resolveTitle := func(k int64) (string, int) {
		var title string
		var year int
		if storedTitles != nil {
			if ct := storedTitles[core.RatingKey(k)]; ct != nil {
				title = strings.TrimSpace(ct.Title)
				year = ct.Year
			}
		}
		if m, ok := monitorsByKey[k]; ok {
			if title == "" {
				title = strings.TrimSpace(m.Title)
			}
			if year == 0 {
				year = m.Year
			}
		}
		return title, year
	}

	queueViews := toQueueItemViews(queue)
	for i := range queueViews {
		queueViews[i].Title, queueViews[i].Year = resolveTitle(queueViews[i].CatalogKey)
	}
	failedJobViews := toQueueItemViews(failedJobs)
	for i := range failedJobViews {
		failedJobViews[i].Title, failedJobViews[i].Year = resolveTitle(failedJobViews[i].CatalogKey)
	}
	decayed := make([]aiolibValidatedReleaseView, 0, len(decayedRels))
	for _, rel := range decayedRels {
		v := toValidatedReleaseView(rel)
		v.Title, v.Year = resolveTitle(v.CatalogKey)
		decayed = append(decayed, v)
	}
	failed := make([]aiolibValidatedReleaseView, 0, len(failedRels))
	for _, rel := range failedRels {
		v := toValidatedReleaseView(rel)
		v.Title, v.Year = resolveTitle(v.CatalogKey)
		failed = append(failed, v)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"queue":          queueViews,
		"queue_counts":   counts,
		"queue_total":    queueTotal,
		"queue_limit":    limit,
		"queue_offset":   offset,
		"queue_has_more": offset+len(queue) < queueTotal,
		"release_counts": releaseCounts,
		"budgets":        budgets,
		"decayed":        decayed,
		"failed":         failed,
		"failed_jobs":    failedJobViews,
	})
}

const (
	aiolibActivityDefaultLimit = 100
	aiolibActivityMaxLimit     = 500
)

// parseActivityPaging reads the optional limit and offset query parameters
// for the activity queue page. limit defaults to 100 and is capped at 500.
func parseActivityPaging(r *http.Request) (limit, offset int, errs []FieldError) {
	limit = aiolibActivityDefaultLimit
	q := r.URL.Query()
	if v := strings.TrimSpace(q.Get("limit")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			errs = append(errs, FieldError{Field: "limit", Message: "limit must be a positive integer"})
		} else {
			limit = min(n, aiolibActivityMaxLimit)
		}
	}
	if v := strings.TrimSpace(q.Get("offset")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			errs = append(errs, FieldError{Field: "offset", Message: "offset must be a non-negative integer"})
		} else {
			offset = n
		}
	}
	return limit, offset, errs
}

func (h *Handler) aiolibBudgetViews(ctx context.Context, st *aiolib.Store) ([]aiolibBudgetView, error) {
	d := h.aiolibDeps()
	if d != nil && d.Worker != nil {
		statuses, err := d.Worker.BudgetStatus(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]aiolibBudgetView, 0, len(statuses))
		for _, b := range statuses {
			out = append(out, toBudgetView(b))
		}
		return out, nil
	}
	reserve := h.aiolibInteractiveReserve()
	defaultCap := h.aiolibDefaultDailyCap()
	if d != nil && d.Indexers != nil {
		indexers := d.Indexers.Indexers()
		out := make([]aiolibBudgetView, 0, len(indexers))
		for _, idx := range indexers {
			u, err := st.BudgetFor(ctx, idx.Name())
			if err != nil {
				return nil, err
			}
			capVal := idx.DailyCap()
			if capVal <= 0 {
				capVal = defaultCap
			}
			var bgLimit, bgRemaining int
			if capVal > 0 {
				bgLimit = aiolib.BackgroundLimit(capVal, reserve)
				remByShare := max(0, bgLimit-u.BackgroundCalls)
				remByTotal := max(0, capVal-u.BackgroundCalls-u.InteractiveCalls)
				bgRemaining = min(remByShare, remByTotal)
			}
			out = append(out, aiolibBudgetView{
				Indexer:             idx.Name(),
				DayUTC:              u.DayUTC,
				DailyCap:            capVal,
				BackgroundLimit:     bgLimit,
				BackgroundCalls:     u.BackgroundCalls,
				InteractiveCalls:    u.InteractiveCalls,
				BackgroundRemaining: bgRemaining,
				InteractiveReserve:  reserve,
			})
		}
		return out, nil
	}
	usages, err := st.ListBudgets(ctx)
	if err != nil {
		return nil, err
	}
	cfgCaps := make(map[string]int)
	if h.deps.Config != nil {
		for _, ix := range h.deps.Config.Get().Indexers {
			if ix.DailyLimit <= 0 {
				continue
			}
			if ix.Name != "" {
				cfgCaps[ix.Name] = ix.DailyLimit
			}
			if ix.ID != "" {
				cfgCaps[ix.ID] = ix.DailyLimit
			}
		}
	}
	out := make([]aiolibBudgetView, 0, len(usages))
	for _, u := range usages {
		capVal := cfgCaps[u.Indexer]
		if capVal <= 0 {
			capVal = defaultCap
		}
		var bgLimit, bgRemaining int
		if capVal > 0 {
			bgLimit = aiolib.BackgroundLimit(capVal, reserve)
			remByShare := max(0, bgLimit-u.BackgroundCalls)
			remByTotal := max(0, capVal-u.BackgroundCalls-u.InteractiveCalls)
			bgRemaining = min(remByShare, remByTotal)
		}
		out = append(out, aiolibBudgetView{
			Indexer:             u.Indexer,
			DayUTC:              u.DayUTC,
			DailyCap:            capVal,
			BackgroundLimit:     bgLimit,
			BackgroundCalls:     u.BackgroundCalls,
			InteractiveCalls:    u.InteractiveCalls,
			BackgroundRemaining: bgRemaining,
			InteractiveReserve:  reserve,
		})
	}
	return out, nil
}

func (h *Handler) aiolibMarkBad(ctx context.Context, releaseID, reason string) {
	d := h.aiolibDeps()
	if d == nil || d.Blocklist == nil || releaseID == "" {
		return
	}
	if err := d.Blocklist.MarkBad(ctx, releaseID, reason); err != nil {
		h.log.Warn("aiolib mark bad release", "release_id", releaseID, "reason", reason, "err", err)
	}
}

func findTargetRelease(ctx context.Context, st *aiolib.Store, mon aiolib.Monitor, season, episode int, profile, releaseID string) (aiolib.ValidatedRelease, error) {
	if releaseID != "" {
		rels, err := st.ListValidatedReleases(ctx, mon.CatalogKey)
		if err != nil {
			return aiolib.ValidatedRelease{}, err
		}
		for _, r := range rels {
			if r.ReleaseID == releaseID {
				return r, nil
			}
		}
		return aiolib.ValidatedRelease{}, aiolib.ErrNotFound
	}
	if profile == "" {
		profile = mon.QualityProfile
	}
	rel, err := st.GetValidatedRelease(ctx, mon.CatalogKey, season, episode, profile)
	if err == nil {
		return rel, nil
	}
	if !errors.Is(err, aiolib.ErrNotFound) {
		return aiolib.ValidatedRelease{}, err
	}
	// If no explicit profile matched, fall back to a matching (season, episode) release when unambiguous.
	if profile == "" {
		rels, lerr := st.ListValidatedReleases(ctx, mon.CatalogKey)
		if lerr != nil {
			return aiolib.ValidatedRelease{}, lerr
		}
		for _, r := range rels {
			if r.Season == season && r.Episode == episode {
				return r, nil
			}
		}
	}
	return aiolib.ValidatedRelease{}, aiolib.ErrNotFound
}

func aiolibReleaseID(r core.Release) string {
	if r.ID != "" {
		return r.ID
	}
	sum := sha256.Sum256([]byte(r.Indexer + "\x00" + r.GUID + "\x00" + r.Name))
	return hex.EncodeToString(sum[:16])
}

func dedupeAIOLibReleases(releases []core.Release) []core.Release {
	seen := make(map[string]int, len(releases))
	out := make([]core.Release, 0, len(releases))
	for _, r := range releases {
		key := aiolibReleaseDedupeKey(r)
		if idx, ok := seen[key]; ok {
			dup := r
			dup.Fallbacks = nil
			out[idx].Fallbacks = append(out[idx].Fallbacks, dup)
			continue
		}
		seen[key] = len(out)
		r.Fallbacks = append([]core.Release(nil), r.Fallbacks...)
		out = append(out, r)
	}
	return out
}

func aiolibReleaseDedupeKey(r core.Release) string {
	name := strings.ToLower(strings.TrimSpace(r.Name))
	if name == "" {
		return "id|" + aiolibReleaseID(r)
	}
	if r.Size > 0 {
		return fmt.Sprintf("%s|%d", name, r.Size)
	}
	return name
}
