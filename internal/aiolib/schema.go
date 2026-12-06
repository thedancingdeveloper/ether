// Package aiolib holds Ether's AIO Library: monitored titles, pre-validated
// releases, the background validation queue and per-indexer API budgets.
//
// Migrations live under their own store component ("aio_library") so their
// version numbers never collide with upstream components.
package aiolib

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	store.Register("aio_library", 1, schemaV1)
	store.Register("aio_library", 2, schemaV2)
	store.Register("aio_library", 3, schemaV3)
	store.Register("aio_library", 4, schemaV4)
	store.Register("aio_library", 5, schemaV5)
	store.Register("aio_library", 6, schemaV6)
	store.Register("aio_library", 7, schemaV7)
}

// schemaV1 is standard SQLite DDL; internal/store translates it for PostgreSQL.
const schemaV1 = `
CREATE TABLE library_monitors (
	catalog_key INTEGER PRIMARY KEY,
	media_type TEXT NOT NULL,
	tmdb_id INTEGER NOT NULL,
	tvdb_id INTEGER NOT NULL DEFAULT 0,
	monitor_mode TEXT NOT NULL,
	monitor_specials INTEGER NOT NULL DEFAULT 0,
	quality_profile TEXT NOT NULL DEFAULT '',
	added_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX library_monitors_media ON library_monitors(media_type);
CREATE TABLE library_episode_monitors (
	catalog_key INTEGER NOT NULL,
	season INTEGER NOT NULL,
	episode INTEGER NOT NULL,
	monitored INTEGER NOT NULL DEFAULT 1,
	air_date INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (catalog_key, season, episode)
);
CREATE TABLE validated_releases (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	catalog_key INTEGER NOT NULL,
	season INTEGER NOT NULL DEFAULT 0,
	episode INTEGER NOT NULL DEFAULT 0,
	release_id TEXT NOT NULL,
	release_title TEXT NOT NULL,
	indexer TEXT NOT NULL,
	quality_profile TEXT NOT NULL,
	size_bytes INTEGER NOT NULL DEFAULT 0,
	nzb_blob_key TEXT NOT NULL,
	status TEXT NOT NULL,
	par2_repairable INTEGER NOT NULL DEFAULT 0,
	probe_json TEXT NOT NULL DEFAULT '',
	head_blob_key TEXT NOT NULL DEFAULT '',
	tail_blob_key TEXT NOT NULL DEFAULT '',
	checked_at INTEGER NOT NULL,
	next_check_at INTEGER NOT NULL,
	check_stage INTEGER NOT NULL DEFAULT 0,
	UNIQUE (catalog_key, season, episode, quality_profile)
);
CREATE INDEX validated_releases_due ON validated_releases(status, next_check_at);
CREATE TABLE validation_queue (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	catalog_key INTEGER NOT NULL,
	season INTEGER NOT NULL DEFAULT 0,
	episode INTEGER NOT NULL DEFAULT 0,
	reason TEXT NOT NULL,
	state TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	not_before INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE INDEX validation_queue_claim ON validation_queue(state, not_before, id);
CREATE INDEX validation_queue_target ON validation_queue(catalog_key, season, episode);
CREATE TABLE indexer_budget_usage (
	indexer TEXT NOT NULL,
	day_utc TEXT NOT NULL,
	background_calls INTEGER NOT NULL DEFAULT 0,
	interactive_calls INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (indexer, day_utc)
);
`

const schemaV2 = `
ALTER TABLE validation_queue ADD COLUMN sort_date INTEGER NOT NULL DEFAULT 0;
CREATE INDEX validation_queue_claim_newest ON validation_queue(state, not_before, sort_date DESC, season DESC, episode DESC, id DESC);
`

const schemaV3 = `
UPDATE validation_queue
SET sort_date = COALESCE(
	(SELECT lem.air_date FROM library_episode_monitors lem
	 WHERE lem.catalog_key = validation_queue.catalog_key
	   AND lem.season = validation_queue.season
	   AND lem.episode = validation_queue.episode
	   AND lem.air_date <> 0),
	0
)
WHERE sort_date = 0 AND (season > 0 OR episode > 0);
CREATE INDEX IF NOT EXISTS validation_queue_claim_prioritized ON validation_queue(state, reason, not_before, sort_date DESC, season DESC, episode DESC, id DESC);
`

const schemaV4 = `
ALTER TABLE library_monitors ADD COLUMN title TEXT NOT NULL DEFAULT '';
ALTER TABLE library_monitors ADD COLUMN year INTEGER NOT NULL DEFAULT 0;
`

// schemaV5 records Sonarr/Radarr ownership state: the owner tag resolved for
// the title and whether the Arr app currently holds a file on disk.
const schemaV5 = `
ALTER TABLE library_monitors ADD COLUMN arr_ownership TEXT NOT NULL DEFAULT '';
ALTER TABLE library_monitors ADD COLUMN arr_has_file INTEGER NOT NULL DEFAULT 0;
ALTER TABLE library_episode_monitors ADD COLUMN has_file INTEGER NOT NULL DEFAULT 0;
`

// schemaV6 indexes the activity page's bounded queue and release reads so
// they page by recency without scanning or sorting whole tables.
const schemaV6 = `
CREATE INDEX IF NOT EXISTS validation_queue_state_recent ON validation_queue(state, updated_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS validated_releases_status_recent ON validated_releases(status, checked_at DESC, id DESC);
`

// schemaV7 keeps the ranked candidate list of the last indexer search per
// slot, so retries and decay replacements can try the runner-ups before
// searching the indexers again.
const schemaV7 = `
CREATE TABLE search_candidate_history (
	catalog_key INTEGER NOT NULL,
	season INTEGER NOT NULL DEFAULT 0,
	episode INTEGER NOT NULL DEFAULT 0,
	quality_profile TEXT NOT NULL DEFAULT '',
	candidates_json TEXT NOT NULL,
	searched_at INTEGER NOT NULL,
	PRIMARY KEY (catalog_key, season, episode, quality_profile)
);
CREATE INDEX search_candidate_history_searched ON search_candidate_history(searched_at);
`

// Media types.
const (
	MediaMovie = "movie"
	MediaShow  = "show"
)

// Monitor modes (Sonarr-style).
const (
	ModeLatestSeason = "latest_season"
	ModeAll          = "all"
	ModeFuture       = "future"
	ModeMissing      = "missing"
	ModeExisting     = "existing"
	ModeRecent       = "recent"
	ModePilot        = "pilot"
	ModeFirstSeason  = "first_season"
	ModeNone         = "none"
)

// DefaultMonitorMode is used when a show is added without an explicit mode.
const DefaultMonitorMode = ModeLatestSeason

// Validated release statuses.
const (
	ReleaseReady   = "ready"
	ReleaseDecayed = "decayed"
	ReleaseFailed  = "failed"
)

// Validation queue reasons.
const (
	ReasonInitial      = "initial"
	ReasonAired        = "aired"
	ReasonManual       = "manual"
	ReasonRecheck      = "recheck"
	ReasonDecayReplace = "decay_replace"
)

// Validation queue states.
const (
	QueueQueued  = "queued"
	QueueRunning = "running"
	QueueFailed  = "failed"
	QueueDone    = "done"
)

// Monitor is a row of library_monitors.
type Monitor struct {
	CatalogKey      int64
	MediaType       string
	TMDBID          int64
	TVDBID          int64
	Title           string
	Year            int
	MonitorMode     string
	MonitorSpecials bool
	QualityProfile  string
	AddedAt         int64
	UpdatedAt       int64
	// ArrOwnership is the Sonarr/Radarr ownership tag resolved at the last
	// sync (ArrOwnershipKeepLocal, ArrOwnershipEtherStream or empty). Only
	// SetArrState writes it; UpsertMonitor leaves it alone.
	ArrOwnership string
	// ArrHasFile reports whether Sonarr/Radarr held a file on disk for the
	// title at the last sync (any episode, for shows).
	ArrHasFile bool
}

// EpisodeMonitor is a row of library_episode_monitors.
type EpisodeMonitor struct {
	CatalogKey int64
	Season     int
	Episode    int
	Monitored  bool
	AirDate    int64 // unix seconds; 0 unknown
	// HasFile reports whether Sonarr held a file on disk for the episode at
	// the last sync. Only SetArrEpisodeMonitors writes it.
	HasFile bool
}

// ValidatedRelease is a row of validated_releases.
type ValidatedRelease struct {
	ID             int64
	CatalogKey     int64
	Season         int
	Episode        int
	ReleaseID      string
	ReleaseTitle   string
	Indexer        string
	QualityProfile string
	SizeBytes      int64
	NZBBlobKey     string
	Status         string
	PAR2Repairable bool
	ProbeJSON      string
	HeadBlobKey    string
	TailBlobKey    string
	CheckedAt      int64
	NextCheckAt    int64
	CheckStage     int
}

// QueueItem is a row of validation_queue.
type QueueItem struct {
	ID         int64
	CatalogKey int64
	Season     int
	Episode    int
	Reason     string
	State      string
	Attempts   int
	LastError  string
	NotBefore  int64
	CreatedAt  int64
	UpdatedAt  int64
	SortDate   int64
}

// BudgetUsage is a row of indexer_budget_usage.
type BudgetUsage struct {
	Indexer          string
	DayUTC           string
	BackgroundCalls  int
	InteractiveCalls int
}
