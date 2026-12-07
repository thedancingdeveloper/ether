package aiolib

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// ErrNotFound is returned when a requested row does not exist.
var ErrNotFound = errors.New("aiolib: not found")

// Store is the typed access layer for the aio_library tables.
type Store struct {
	db                 *sql.DB
	now                func() time.Time
	hasCatalog         atomic.Bool
	sortBackfilled     atomic.Bool
	claimMu            sync.Mutex
	lastClaimMediaType string
}

// NewStore wraps a migrated database. now may be nil (time.Now).
func NewStore(db *sql.DB, now func() time.Time) (*Store, error) {
	if db == nil {
		return nil, errors.New("aiolib: database required")
	}
	if now == nil {
		now = time.Now
	}
	return &Store{db: db, now: now}, nil
}

func (s *Store) unix() int64 { return s.now().Unix() }

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ---- monitors ----

const monitorCols = `catalog_key, media_type, tmdb_id, tvdb_id, title, year, monitor_mode, monitor_specials, quality_profile, added_at, updated_at, arr_ownership, arr_has_file`

// monitorInsertCols omits the Arr state columns, which only SetArrState writes.
const monitorInsertCols = `catalog_key, media_type, tmdb_id, tvdb_id, title, year, monitor_mode, monitor_specials, quality_profile, added_at, updated_at`

type scanner interface{ Scan(dest ...any) error }

func scanMonitor(r scanner) (Monitor, error) {
	var m Monitor
	var specials, hasFile int
	err := r.Scan(&m.CatalogKey, &m.MediaType, &m.TMDBID, &m.TVDBID, &m.Title, &m.Year, &m.MonitorMode, &specials, &m.QualityProfile, &m.AddedAt, &m.UpdatedAt, &m.ArrOwnership, &hasFile)
	m.MonitorSpecials = specials != 0
	m.ArrHasFile = hasFile != 0
	return m, err
}

// UpsertMonitor inserts or updates a monitor. AddedAt is preserved on update;
// an empty MonitorMode defaults to latest_season for shows and all for movies.
func (s *Store) UpsertMonitor(ctx context.Context, m Monitor) (Monitor, error) {
	if m.MediaType != MediaMovie && m.MediaType != MediaShow {
		return Monitor{}, fmt.Errorf("aiolib: invalid media type %q", m.MediaType)
	}
	if m.MonitorMode == "" {
		if m.MediaType == MediaShow {
			m.MonitorMode = DefaultMonitorMode
		} else {
			m.MonitorMode = ModeAll
		}
	}
	if !ValidMode(m.MonitorMode) {
		return Monitor{}, fmt.Errorf("aiolib: invalid monitor mode %q", m.MonitorMode)
	}
	now := s.unix()
	_, err := s.db.ExecContext(ctx, `INSERT INTO library_monitors(`+monitorInsertCols+`) VALUES(?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(catalog_key) DO UPDATE SET media_type=excluded.media_type, tmdb_id=excluded.tmdb_id, tvdb_id=excluded.tvdb_id,
 title=CASE WHEN excluded.title<>'' THEN excluded.title ELSE library_monitors.title END,
 year=CASE WHEN excluded.year>0 THEN excluded.year ELSE library_monitors.year END,
 monitor_mode=excluded.monitor_mode, monitor_specials=excluded.monitor_specials, quality_profile=excluded.quality_profile, updated_at=excluded.updated_at`,
		m.CatalogKey, m.MediaType, m.TMDBID, m.TVDBID, strings.TrimSpace(m.Title), m.Year, m.MonitorMode, b2i(m.MonitorSpecials), m.QualityProfile, now, now)
	if err != nil {
		return Monitor{}, err
	}
	return s.GetMonitor(ctx, m.CatalogKey)
}

// GetMonitor returns the monitor for catalogKey or ErrNotFound.
func (s *Store) GetMonitor(ctx context.Context, catalogKey int64) (Monitor, error) {
	m, err := scanMonitor(s.db.QueryRowContext(ctx, `SELECT `+monitorCols+` FROM library_monitors WHERE catalog_key=?`, catalogKey))
	if errors.Is(err, sql.ErrNoRows) {
		return Monitor{}, ErrNotFound
	}
	return m, err
}

// MonitorFilter narrows ListMonitors; zero fields match everything.
type MonitorFilter struct {
	MediaType      string
	QualityProfile string
}

// ListMonitors returns monitors ordered by catalog key.
func (s *Store) ListMonitors(ctx context.Context, f MonitorFilter) ([]Monitor, error) {
	q := `SELECT ` + monitorCols + ` FROM library_monitors`
	var where []string
	var args []any
	if f.MediaType != "" {
		where = append(where, "media_type=?")
		args = append(args, f.MediaType)
	}
	if f.QualityProfile != "" {
		where = append(where, "quality_profile=?")
		args = append(args, f.QualityProfile)
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	rows, err := s.db.QueryContext(ctx, q+" ORDER BY catalog_key", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Monitor
	for rows.Next() {
		m, err := scanMonitor(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// DeleteMonitor removes a monitor and all of its episode monitors, validated
// releases and queue items. It reports whether the monitor existed.

// ListMonitorsByKeys returns library_monitors rows for the given catalog keys,
// chunked to stay well under SQLite's bind-parameter limit.
func (s *Store) ListMonitorsByKeys(ctx context.Context, catalogKeys []int64) (map[int64]Monitor, error) {
	out := make(map[int64]Monitor, len(catalogKeys))
	if len(catalogKeys) == 0 {
		return out, nil
	}
	const chunkSize = 400
	for start := 0; start < len(catalogKeys); start += chunkSize {
		end := min(start+chunkSize, len(catalogKeys))
		chunk := catalogKeys[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, k := range chunk {
			args[i] = k
		}
		rows, err := s.db.QueryContext(ctx, `SELECT `+monitorCols+` FROM library_monitors WHERE catalog_key IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			m, err := scanMonitor(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			out[m.CatalogKey] = m
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Store) DeleteMonitor(ctx context.Context, catalogKey int64) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	for _, t := range []string{"library_episode_monitors", "validated_releases", "validation_queue", "library_monitor_tags", "search_candidate_history"} {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+t+` WHERE catalog_key=?`, catalogKey); err != nil {
			return false, err
		}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM library_monitors WHERE catalog_key=?`, catalogKey)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, tx.Commit()
}

// ---- episode monitors ----

// SetEpisodeMonitors upserts the given episode monitors.
func (s *Store) SetEpisodeMonitors(ctx context.Context, eps []EpisodeMonitor) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := setEpisodeMonitorsTx(ctx, tx, eps); err != nil {
		return err
	}
	return tx.Commit()
}

func setEpisodeMonitorsTx(ctx context.Context, tx *sql.Tx, eps []EpisodeMonitor) error {
	for _, e := range eps {
		if _, err := tx.ExecContext(ctx, `INSERT INTO library_episode_monitors(catalog_key,season,episode,monitored,air_date) VALUES(?,?,?,?,?)
ON CONFLICT(catalog_key,season,episode) DO UPDATE SET monitored=excluded.monitored, air_date=excluded.air_date`,
			e.CatalogKey, e.Season, e.Episode, b2i(e.Monitored), e.AirDate); err != nil {
			return err
		}
	}
	return nil
}

// ListEpisodeMonitors returns a title's episode monitors in season/episode
// order. onlyMonitored restricts to monitored episodes.
func (s *Store) ListEpisodeMonitors(ctx context.Context, catalogKey int64, onlyMonitored bool) ([]EpisodeMonitor, error) {
	q := `SELECT catalog_key,season,episode,monitored,air_date,has_file FROM library_episode_monitors WHERE catalog_key=?`
	if onlyMonitored {
		q += ` AND monitored<>0`
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY season, episode`, catalogKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []EpisodeMonitor
	for rows.Next() {
		var e EpisodeMonitor
		var mon, hasFile int
		if err := rows.Scan(&e.CatalogKey, &e.Season, &e.Episode, &mon, &e.AirDate, &hasFile); err != nil {
			return nil, err
		}
		e.Monitored = mon != 0
		e.HasFile = hasFile != 0
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListEpisodeMonitorsByKeys returns episode monitors for all requested catalog
// keys in batched queries, grouped by catalog_key in season/episode order.
func (s *Store) ListEpisodeMonitorsByKeys(ctx context.Context, catalogKeys []int64, onlyMonitored bool) (map[int64][]EpisodeMonitor, error) {
	out := make(map[int64][]EpisodeMonitor, len(catalogKeys))
	if len(catalogKeys) == 0 {
		return out, nil
	}
	const chunkSize = 5000
	for start := 0; start < len(catalogKeys); start += chunkSize {
		end := start + chunkSize
		if end > len(catalogKeys) {
			end = len(catalogKeys)
		}
		chunk := catalogKeys[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, k := range chunk {
			args[i] = k
		}
		q := `SELECT catalog_key,season,episode,monitored,air_date,has_file FROM library_episode_monitors WHERE catalog_key IN (` + placeholders + `)`
		if onlyMonitored {
			q += ` AND monitored<>0`
		}
		rows, err := s.db.QueryContext(ctx, q+` ORDER BY catalog_key, season, episode`, args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var e EpisodeMonitor
			var mon, hasFile int
			if err := rows.Scan(&e.CatalogKey, &e.Season, &e.Episode, &mon, &e.AirDate, &hasFile); err != nil {
				rows.Close()
				return nil, err
			}
			e.Monitored = mon != 0
			e.HasFile = hasFile != 0
			out[e.CatalogKey] = append(out[e.CatalogKey], e)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// ApplyMonitorMode expands the monitor's mode over the supplied episode list
// and stores the result, replacing the title's episode monitors.
func (s *Store) ApplyMonitorMode(ctx context.Context, catalogKey int64, eps []EpisodeInfo) ([]EpisodeMonitor, error) {
	m, err := s.GetMonitor(ctx, catalogKey)
	if err != nil {
		return nil, err
	}
	expanded, err := ExpandMonitorMode(catalogKey, m.MonitorMode, m.MonitorSpecials, eps, s.unix())
	if err != nil {
		return nil, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM library_episode_monitors WHERE catalog_key=?`, catalogKey); err != nil {
		return nil, err
	}
	if err := setEpisodeMonitorsTx(ctx, tx, expanded); err != nil {
		return nil, err
	}
	return expanded, tx.Commit()
}

// ---- validated releases ----

const releaseCols = `id, catalog_key, season, episode, release_id, release_title, indexer, quality_profile, size_bytes, nzb_blob_key, status, par2_repairable, probe_json, head_blob_key, tail_blob_key, checked_at, next_check_at, check_stage`

func scanRelease(r scanner) (ValidatedRelease, error) {
	var v ValidatedRelease
	var par2 int
	err := r.Scan(&v.ID, &v.CatalogKey, &v.Season, &v.Episode, &v.ReleaseID, &v.ReleaseTitle, &v.Indexer, &v.QualityProfile, &v.SizeBytes,
		&v.NZBBlobKey, &v.Status, &par2, &v.ProbeJSON, &v.HeadBlobKey, &v.TailBlobKey, &v.CheckedAt, &v.NextCheckAt, &v.CheckStage)
	v.PAR2Repairable = par2 != 0
	return v, err
}

// UpsertValidatedRelease stores a release in the (catalog_key, season,
// episode, quality_profile) slot, replacing whatever held it, and returns the
// stored row. An empty Status defaults to ready; a zero CheckedAt to now.
func (s *Store) UpsertValidatedRelease(ctx context.Context, v ValidatedRelease) (ValidatedRelease, error) {
	if v.ReleaseID == "" || v.NZBBlobKey == "" {
		return ValidatedRelease{}, errors.New("aiolib: release id and nzb blob key required")
	}
	if v.Status == "" {
		v.Status = ReleaseReady
	}
	if v.Status != ReleaseReady && v.Status != ReleaseDecayed && v.Status != ReleaseFailed {
		return ValidatedRelease{}, fmt.Errorf("aiolib: invalid release status %q", v.Status)
	}
	if v.CheckedAt == 0 {
		v.CheckedAt = s.unix()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO validated_releases(catalog_key,season,episode,release_id,release_title,indexer,quality_profile,size_bytes,nzb_blob_key,status,par2_repairable,probe_json,head_blob_key,tail_blob_key,checked_at,next_check_at,check_stage)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(catalog_key,season,episode,quality_profile) DO UPDATE SET release_id=excluded.release_id, release_title=excluded.release_title, indexer=excluded.indexer,
 size_bytes=excluded.size_bytes, nzb_blob_key=excluded.nzb_blob_key, status=excluded.status, par2_repairable=excluded.par2_repairable, probe_json=excluded.probe_json,
 head_blob_key=excluded.head_blob_key, tail_blob_key=excluded.tail_blob_key, checked_at=excluded.checked_at, next_check_at=excluded.next_check_at, check_stage=excluded.check_stage`,
		v.CatalogKey, v.Season, v.Episode, v.ReleaseID, v.ReleaseTitle, v.Indexer, v.QualityProfile, v.SizeBytes, v.NZBBlobKey, v.Status, b2i(v.PAR2Repairable),
		v.ProbeJSON, v.HeadBlobKey, v.TailBlobKey, v.CheckedAt, v.NextCheckAt, v.CheckStage)
	if err != nil {
		return ValidatedRelease{}, err
	}
	return s.GetValidatedRelease(ctx, v.CatalogKey, v.Season, v.Episode, v.QualityProfile)
}

// GetValidatedRelease looks a slot up, or returns ErrNotFound.
func (s *Store) GetValidatedRelease(ctx context.Context, catalogKey int64, season, episode int, profile string) (ValidatedRelease, error) {
	v, err := scanRelease(s.db.QueryRowContext(ctx, `SELECT `+releaseCols+` FROM validated_releases WHERE catalog_key=? AND season=? AND episode=? AND quality_profile=?`,
		catalogKey, season, episode, profile))
	if errors.Is(err, sql.ErrNoRows) {
		return ValidatedRelease{}, ErrNotFound
	}
	return v, err
}

// ReadyRelease is the resolver fast-path lookup: the slot's row only when its
// status is ready, otherwise ErrNotFound.
func (s *Store) ReadyRelease(ctx context.Context, catalogKey int64, season, episode int, profile string) (ValidatedRelease, error) {
	v, err := s.GetValidatedRelease(ctx, catalogKey, season, episode, profile)
	if err != nil {
		return v, err
	}
	if v.Status != ReleaseReady {
		return ValidatedRelease{}, ErrNotFound
	}
	return v, nil
}

// HasReadyRelease reports whether a ready validated_releases row already exists
// for the target slot. When profile is empty, any ready quality profile matches
// (since Arr sync sources without an explicit profile defer to the worker's
// default quality profile at validation time).
func (s *Store) HasReadyRelease(ctx context.Context, catalogKey int64, season, episode int, profile string) (bool, error) {
	var one int
	var err error
	if profile != "" {
		err = s.db.QueryRowContext(ctx,
			`SELECT 1 FROM validated_releases WHERE catalog_key=? AND season=? AND episode=? AND quality_profile=? AND status=? LIMIT 1`,
			catalogKey, season, episode, profile, ReleaseReady).Scan(&one)
	} else {
		err = s.db.QueryRowContext(ctx,
			`SELECT 1 FROM validated_releases WHERE catalog_key=? AND season=? AND episode=? AND status=? LIMIT 1`,
			catalogKey, season, episode, ReleaseReady).Scan(&one)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// HasRecentFailedInitial reports whether a ReasonInitial validation_queue job
// for the target slot failed permanently at or after since (unix seconds).
func (s *Store) HasRecentFailedInitial(ctx context.Context, catalogKey int64, season, episode int, since int64) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM validation_queue WHERE catalog_key=? AND season=? AND episode=? AND reason=? AND state=? AND updated_at>=? LIMIT 1`,
		catalogKey, season, episode, ReasonInitial, QueueFailed, since).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ListValidatedReleases returns a title's releases ordered by season,
// episode and profile.
func (s *Store) ListValidatedReleases(ctx context.Context, catalogKey int64) ([]ValidatedRelease, error) {
	return s.queryReleases(ctx, `SELECT `+releaseCols+` FROM validated_releases WHERE catalog_key=? ORDER BY season, episode, quality_profile`, catalogKey)
}

// ListValidatedReleasesByKeys returns validated releases for all requested
// catalog keys in batched queries, grouped by catalog_key in season, episode,
// and quality_profile order.
func (s *Store) ListValidatedReleasesByKeys(ctx context.Context, catalogKeys []int64) (map[int64][]ValidatedRelease, error) {
	out := make(map[int64][]ValidatedRelease, len(catalogKeys))
	if len(catalogKeys) == 0 {
		return out, nil
	}
	const chunkSize = 5000
	for start := 0; start < len(catalogKeys); start += chunkSize {
		end := start + chunkSize
		if end > len(catalogKeys) {
			end = len(catalogKeys)
		}
		chunk := catalogKeys[start:end]
		placeholders := strings.Repeat("?,", len(chunk))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(chunk))
		for i, k := range chunk {
			args[i] = k
		}
		rels, err := s.queryReleases(ctx, `SELECT `+releaseCols+` FROM validated_releases WHERE catalog_key IN (`+placeholders+`) ORDER BY catalog_key, season, episode, quality_profile`, args...)
		if err != nil {
			return nil, err
		}
		for _, r := range rels {
			out[r.CatalogKey] = append(out[r.CatalogKey], r)
		}
	}
	return out, nil
}

// ListDueReleases returns ready releases whose next_check_at has passed.
func (s *Store) ListDueReleases(ctx context.Context, limit int) ([]ValidatedRelease, error) {
	if limit <= 0 {
		limit = 100
	}
	return s.queryReleases(ctx, `SELECT `+releaseCols+` FROM validated_releases WHERE status=? AND next_check_at>0 AND next_check_at<=? ORDER BY next_check_at, id LIMIT ?`,
		ReleaseReady, s.unix(), limit)
}

func (s *Store) queryReleases(ctx context.Context, q string, args ...any) ([]ValidatedRelease, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ValidatedRelease
	for rows.Next() {
		v, err := scanRelease(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// SetReleaseStatus changes a release's status (e.g. ready to decayed).
func (s *Store) SetReleaseStatus(ctx context.Context, id int64, status string) error {
	if status != ReleaseReady && status != ReleaseDecayed && status != ReleaseFailed {
		return fmt.Errorf("aiolib: invalid release status %q", status)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE validated_releases SET status=? WHERE id=?`, status, id)
	return affected(res, err)
}

// RecordRecheck stamps a re-check result: the new status, stage and next
// check time (unix seconds).
func (s *Store) RecordRecheck(ctx context.Context, id int64, status string, stage int, nextCheckAt int64) error {
	if status != ReleaseReady && status != ReleaseDecayed && status != ReleaseFailed {
		return fmt.Errorf("aiolib: invalid release status %q", status)
	}
	res, err := s.db.ExecContext(ctx, `UPDATE validated_releases SET status=?, check_stage=?, checked_at=?, next_check_at=? WHERE id=?`,
		status, stage, s.unix(), nextCheckAt, id)
	return affected(res, err)
}

// DeleteValidatedRelease removes one release row.
func (s *Store) DeleteValidatedRelease(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM validated_releases WHERE id=?`, id)
	return affected(res, err)
}

func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- validation queue ----

const queueCols = `id, catalog_key, season, episode, reason, state, attempts, last_error, not_before, created_at, updated_at, sort_date`

func scanQueue(r scanner) (QueueItem, error) {
	var q QueueItem
	err := r.Scan(&q.ID, &q.CatalogKey, &q.Season, &q.Episode, &q.Reason, &q.State, &q.Attempts, &q.LastError, &q.NotBefore, &q.CreatedAt, &q.UpdatedAt, &q.SortDate)
	return q, err
}

func validReason(r string) bool {
	switch r {
	case ReasonInitial, ReasonAired, ReasonManual, ReasonRecheck, ReasonDecayReplace:
		return true
	}
	return false
}

func (s *Store) hasCatalogTitles(ctx context.Context) bool {
	if s.hasCatalog.Load() {
		return true
	}
	var one int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM catalog_titles LIMIT 1`).Scan(&one)
	if err == nil || errors.Is(err, sql.ErrNoRows) {
		s.hasCatalog.Store(true)
		return true
	}
	return false
}

func (s *Store) resolveSortDate(ctx context.Context, tx *sql.Tx, catalogKey int64, season, episode int, hasCatalog bool) int64 {
	if season > 0 || episode > 0 {
		var airDate int64
		if err := tx.QueryRowContext(ctx, `SELECT air_date FROM library_episode_monitors WHERE catalog_key=? AND season=? AND episode=?`, catalogKey, season, episode).Scan(&airDate); err == nil && airDate != 0 {
			return airDate
		}
	}
	if !hasCatalog {
		return 0
	}
	var releasedTS int64
	var year int
	var err error
	if season > 0 || episode > 0 {
		err = tx.QueryRowContext(ctx, `SELECT released_ts, year FROM catalog_titles WHERE show_key=? AND season=? AND episode=? AND type='episode' LIMIT 1`, catalogKey, season, episode).Scan(&releasedTS, &year)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT released_ts, year FROM catalog_titles WHERE key=?`, catalogKey).Scan(&releasedTS, &year)
	}
	if err != nil {
		return 0
	}
	if releasedTS != 0 {
		return releasedTS
	}
	if year > 0 {
		return time.Date(year, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
	}
	return 0
}

// backfillCatalogSortDates populates sort_date once for any legacy queued movie
// rows whose sort_date is still 0, using catalog_titles' primary key (key).
// Running this once avoids joining catalog_titles on every claim query.
func (s *Store) backfillCatalogSortDates(ctx context.Context) {
	if s.sortBackfilled.Load() {
		return
	}
	if !s.hasCatalogTitles(ctx) {
		return
	}
	if !s.sortBackfilled.CompareAndSwap(false, true) {
		return
	}
	_, _ = s.db.ExecContext(ctx, `UPDATE validation_queue
SET sort_date = COALESCE(
	(SELECT CASE
		WHEN ct.released_ts <> 0 THEN ct.released_ts
		WHEN ct.year > 0 THEN CAST((ct.year - 1970) AS BIGINT) * 31536000
		ELSE 0
	END
	FROM catalog_titles ct
	WHERE ct.key = validation_queue.catalog_key),
	0
)
WHERE state = ? AND sort_date = 0 AND season = 0 AND episode = 0`, QueueQueued)
}

// Enqueue adds a validation job for a title/episode. If a queued or running
// job already exists for the same target, that job is returned instead
// (created=false). notBefore is unix seconds, 0 for immediately.
func (s *Store) Enqueue(ctx context.Context, catalogKey int64, season, episode int, reason string, notBefore int64) (item QueueItem, created bool, err error) {
	return s.EnqueueWithSortDate(ctx, catalogKey, season, episode, reason, notBefore, 0)
}

// EnqueueWithSortDate is like Enqueue but records an explicit sortDate (unix
// seconds) when non-zero; otherwise sortDate is derived from episode air_date
// or catalog_titles release metadata when available.
func (s *Store) EnqueueWithSortDate(ctx context.Context, catalogKey int64, season, episode int, reason string, notBefore, sortDate int64) (item QueueItem, created bool, err error) {
	if !validReason(reason) {
		return QueueItem{}, false, fmt.Errorf("aiolib: invalid queue reason %q", reason)
	}
	hasCatalog := s.hasCatalogTitles(ctx)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return QueueItem{}, false, err
	}
	defer tx.Rollback()
	existing, err := scanQueue(tx.QueryRowContext(ctx, `SELECT `+queueCols+` FROM validation_queue WHERE catalog_key=? AND season=? AND episode=? AND state IN (?,?) ORDER BY id LIMIT 1`,
		catalogKey, season, episode, QueueQueued, QueueRunning))
	if err == nil {
		return existing, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return QueueItem{}, false, err
	}
	if sortDate == 0 {
		sortDate = s.resolveSortDate(ctx, tx, catalogKey, season, episode, hasCatalog)
	}
	now := s.unix()
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO validation_queue(catalog_key,season,episode,reason,state,attempts,last_error,not_before,created_at,updated_at,sort_date)
VALUES(?,?,?,?,?,0,'',?,?,?,?) RETURNING id`, catalogKey, season, episode, reason, QueueQueued, notBefore, now, now, sortDate).Scan(&id); err != nil {
		return QueueItem{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return QueueItem{}, false, err
	}
	item, err = s.GetQueueItem(ctx, id)
	return item, true, err
}

// GetQueueItem returns one queue row or ErrNotFound.
func (s *Store) GetQueueItem(ctx context.Context, id int64) (QueueItem, error) {
	q, err := scanQueue(s.db.QueryRowContext(ctx, `SELECT `+queueCols+` FROM validation_queue WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return QueueItem{}, ErrNotFound
	}
	return q, err
}

// ListQueue returns queue rows, optionally for one state, oldest first.
func (s *Store) ListQueue(ctx context.Context, state string) ([]QueueItem, error) {
	q := `SELECT ` + queueCols + ` FROM validation_queue`
	var args []any
	if state != "" {
		q += ` WHERE state=?`
		args = append(args, state)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueueItem
	for rows.Next() {
		it, err := scanQueue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// QueueStateCounts returns the number of queue rows per state using a single
// GROUP BY, without loading rows.
func (s *Store) QueueStateCounts(ctx context.Context) (map[string]int, error) {
	return s.groupCounts(ctx, `SELECT state, COUNT(*) FROM validation_queue GROUP BY state`)
}

// ReleaseStatusCounts returns the number of validated releases per status.
func (s *Store) ReleaseStatusCounts(ctx context.Context) (map[string]int, error) {
	return s.groupCounts(ctx, `SELECT status, COUNT(*) FROM validated_releases GROUP BY status`)
}

func (s *Store) groupCounts(ctx context.Context, q string) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]int)
	for rows.Next() {
		var k string
		var n int
		if err := rows.Scan(&k, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// queueStateOrder is the activity page's display priority.
var queueStateOrder = []string{QueueRunning, QueueQueued, QueueFailed, QueueDone}

// ListQueuePage returns one bounded page of queue rows. With a state filter
// only that state is paged; without one, rows are ordered running, queued,
// failed, done and each state is newest-updated first (updated_at DESC, id
// DESC). counts must be the per-state totals (QueueStateCounts); total is the
// number of rows matching the filter. limit is clamped to [1, 500] (default
// 100) and offset to >= 0.
func (s *Store) ListQueuePage(ctx context.Context, state string, limit, offset int, counts map[string]int) ([]QueueItem, int, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	if offset < 0 {
		offset = 0
	}
	states := queueStateOrder
	if state != "" {
		states = []string{state}
	}
	items := make([]QueueItem, 0, limit)
	total := 0
	skip := offset
	for _, st := range states {
		n := counts[st]
		total += n
		if len(items) >= limit {
			continue
		}
		if skip >= n {
			skip -= n
			continue
		}
		rows, err := s.db.QueryContext(ctx, `SELECT `+queueCols+` FROM validation_queue WHERE state=? ORDER BY updated_at DESC, id DESC LIMIT ? OFFSET ?`,
			st, limit-len(items), skip)
		if err != nil {
			return nil, 0, err
		}
		for rows.Next() {
			it, err := scanQueue(rows)
			if err != nil {
				rows.Close()
				return nil, 0, err
			}
			items = append(items, it)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, 0, err
		}
		rows.Close()
		skip = 0
	}
	return items, total, nil
}

// ListRecentReleasesByStatus returns up to limit monitored releases with the
// given status, newest check first.
func (s *Store) ListRecentReleasesByStatus(ctx context.Context, status string, limit int) ([]ValidatedRelease, error) {
	if limit <= 0 {
		limit = 100
	}
	return s.queryReleases(ctx, `SELECT `+releaseCols+` FROM validated_releases WHERE status=? AND catalog_key IN (SELECT catalog_key FROM library_monitors) ORDER BY checked_at DESC, id DESC LIMIT ?`, status, limit)
}

// ListQueueByKey returns validation_queue rows for a single catalog_key,
// using the validation_queue_target index instead of scanning the full table.
func (s *Store) ListQueueByKey(ctx context.Context, catalogKey int64) ([]QueueItem, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+queueCols+` FROM validation_queue WHERE catalog_key=? ORDER BY id`, catalogKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []QueueItem
	for rows.Next() {
		it, err := scanQueue(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ClaimNext atomically moves the newest runnable queued job (not_before has
// passed) to running, ordering newest-first by release/air date with fallback
// season DESC, episode DESC, id DESC. It returns ErrNotFound when nothing is
// runnable.
func (s *Store) ClaimNext(ctx context.Context) (QueueItem, error) {
	s.backfillCatalogSortDates(ctx)
	now := s.unix()
	const query = `SELECT id FROM validation_queue
WHERE state=? AND not_before<=?
ORDER BY CASE WHEN sort_date<>0 THEN 0 ELSE 1 END ASC, sort_date DESC, season DESC, episode DESC, id DESC
LIMIT 1`
	// The conditional UPDATE makes the claim safe against concurrent
	// claimers: only one wins a given row, the others retry on the next.
	for i := 0; i < 5; i++ {
		var id int64
		err := s.db.QueryRowContext(ctx, query, QueueQueued, now).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return QueueItem{}, ErrNotFound
		}
		if err != nil {
			return QueueItem{}, err
		}
		res, err := s.db.ExecContext(ctx, `UPDATE validation_queue SET state=?, last_error='', attempts=attempts+1, updated_at=? WHERE id=? AND state=?`, QueueRunning, now, id, QueueQueued)
		if err != nil {
			return QueueItem{}, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return QueueItem{}, err
		} else if n == 1 {
			return s.GetQueueItem(ctx, id)
		}
	}
	return QueueItem{}, ErrNotFound
}

// Ack marks a running job done.
func (s *Store) Ack(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE validation_queue SET state=?, last_error='', updated_at=? WHERE id=? AND state=?`, QueueDone, s.unix(), id, QueueRunning)
	return affected(res, err)
}

// Fail records a failed attempt on a running job. When attempts has reached
// maxAttempts (>0) the job becomes failed; otherwise it is requeued with
// not_before set to retryAt (unix seconds).
func (s *Store) Fail(ctx context.Context, id int64, cause string, retryAt int64, maxAttempts int) error {
	it, err := s.GetQueueItem(ctx, id)
	if err != nil {
		return err
	}
	if it.State != QueueRunning {
		return ErrNotFound
	}
	state := QueueQueued
	if maxAttempts > 0 && it.Attempts >= maxAttempts {
		state = QueueFailed
	}
	res, err := s.db.ExecContext(ctx, `UPDATE validation_queue SET state=?, last_error=?, not_before=?, updated_at=? WHERE id=? AND state=?`,
		state, cause, retryAt, s.unix(), id, QueueRunning)
	return affected(res, err)
}

// RequeueStale returns running jobs untouched since olderThan (unix seconds)
// to the queue, for recovery after a crash. It returns how many were moved.
func (s *Store) RequeueStale(ctx context.Context, olderThan int64) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE validation_queue SET state=?, updated_at=? WHERE state=? AND updated_at<?`, QueueQueued, s.unix(), QueueRunning, olderThan)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// PruneQueue deletes done jobs last updated before olderThan.
func (s *Store) PruneQueue(ctx context.Context, olderThan int64) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM validation_queue WHERE state=? AND updated_at<?`, QueueDone, olderThan)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ReleaseBudgetDeferred clears not_before and last_error on queued jobs
// previously deferred due to indexer background budget exhaustion so they
// become immediately runnable. It returns the number of released jobs.
func (s *Store) ReleaseBudgetDeferred(ctx context.Context) (int64, error) {
	return s.releaseBudgetDeferred(ctx, nil)
}

// foregroundOnlyFailure is the last_error core.ErrForegroundOnly leaves on
// jobs that an older queue worker failed before it could download an NZB.
const foregroundOnlyFailure = "background check cannot decide this source"

// RequeueForegroundOnlyFailed returns failed jobs whose only cause was
// core.ErrForegroundOnly to the queue with a fresh attempt count. It returns
// the number of requeued jobs.
func (s *Store) RequeueForegroundOnlyFailed(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE validation_queue
SET state=?, attempts=0, not_before=0, last_error='', updated_at=?
WHERE state=? AND last_error LIKE ?`, QueueQueued, s.unix(), QueueFailed, "%"+foregroundOnlyFailure+"%")
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// RequeueHostBusyFailed returns failed jobs whose cause was an indexer host
// limiter refusal or a candidate validation timeout (stored raw by older
// releases, humanized by newer ones) to the queue with a fresh attempt count.
// It returns the number of requeued jobs.
func (s *Store) RequeueHostBusyFailed(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE validation_queue
SET state=?, attempts=0, not_before=0, last_error='', updated_at=?
WHERE state=? AND (last_error LIKE '%indexer host busy%' OR last_error LIKE '%waiting for indexer (host busy)%'
 OR last_error LIKE '%candidate validation timed out%' OR last_error LIKE 'usenet check timed out%')`,
		QueueQueued, s.unix(), QueueFailed)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Requeue scopes accepted by RequeueJobs.
const (
	RequeueFailed   = "failed"
	RequeueDeferred = "deferred"
	RequeueAll      = "all"
)

// ErrInvalidRequeueScope is returned by RequeueJobs for an unknown scope.
var ErrInvalidRequeueScope = errors.New("aiolib: invalid requeue scope")

// ValidRequeueScope reports whether scope is accepted by RequeueJobs. The
// empty string means RequeueAll.
func ValidRequeueScope(scope string) bool {
	switch scope {
	case "", RequeueFailed, RequeueDeferred, RequeueAll:
		return true
	}
	return false
}

// RequeueJobs bulk-returns validation jobs to the runnable queue, for
// recovery after an indexer outage, auth misconfiguration or rate-limit ban.
// Scope RequeueFailed resets failed jobs to queued with a fresh attempt
// count; RequeueDeferred clears not_before on queued jobs deferred into the
// future; RequeueAll (or "") does both in one transaction. Callers should
// wake the queue worker afterwards. It returns the number of jobs changed.
func (s *Store) RequeueJobs(ctx context.Context, scope string) (int64, error) {
	if scope == "" {
		scope = RequeueAll
	}
	if !ValidRequeueScope(scope) {
		return 0, fmt.Errorf("%w: %q", ErrInvalidRequeueScope, scope)
	}
	now := s.unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	var total int64
	exec := func(q string, args ...any) error {
		res, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		total += n
		return nil
	}
	// Deferred jobs first, so failed jobs reset below (not_before=0) are
	// never counted twice.
	if scope == RequeueDeferred || scope == RequeueAll {
		if err := exec(`UPDATE validation_queue SET not_before=0, last_error='', updated_at=? WHERE state=? AND not_before>?`,
			now, QueueQueued, now); err != nil {
			return 0, err
		}
	}
	if scope == RequeueFailed || scope == RequeueAll {
		if err := exec(`UPDATE validation_queue SET state=?, attempts=0, not_before=0, last_error='', updated_at=? WHERE state=?`,
			QueueQueued, now, QueueFailed); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return total, nil
}

// CountDeferredQueued returns the number of queued jobs whose not_before is
// still in the future.
func (s *Store) CountDeferredQueued(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM validation_queue WHERE state=? AND not_before>?`, QueueQueued, s.unix()).Scan(&n)
	return n, err
}

// ReleaseBudgetDeferredForCatalogKey clears not_before and last_error on
// budget-deferred queued jobs for one catalog_key.
func (s *Store) ReleaseBudgetDeferredForCatalogKey(ctx context.Context, catalogKey int64) (int64, error) {
	return s.releaseBudgetDeferred(ctx, &catalogKey)
}

func (s *Store) releaseBudgetDeferred(ctx context.Context, catalogKey *int64) (int64, error) {
	query := `UPDATE validation_queue
SET not_before=0, last_error='', updated_at=?
WHERE state=? AND (last_error LIKE '%budget exhausted%' OR last_error LIKE '%budgeted indexers%' OR last_error LIKE '%over budget%')`
	args := []any{s.unix(), QueueQueued}
	if catalogKey != nil {
		query += ` AND catalog_key=?`
		args = append(args, *catalogKey)
	}
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ---- indexer budgets ----

// DayUTC formats t as the budget day key (YYYY-MM-DD, UTC).
func DayUTC(t time.Time) string { return t.UTC().Format("2006-01-02") }

// BackgroundLimit is the number of background calls allowed per day for an
// indexer with the given daily cap when interactiveReserve (0..1) of it is
// held back for interactive searches. A non-positive cap means no budget.
func BackgroundLimit(dailyCap int, interactiveReserve float64) int {
	if dailyCap <= 0 {
		return 0
	}
	if interactiveReserve < 0 {
		interactiveReserve = 0
	}
	if interactiveReserve > 1 {
		interactiveReserve = 1
	}
	reserved := int(float64(dailyCap)*interactiveReserve + 0.999999)
	if reserved > dailyCap {
		reserved = dailyCap
	}
	return dailyCap - reserved
}

// TryReserveBackground counts one background call against today's budget if
// that keeps background usage within limit. It is a single atomic statement,
// so concurrent callers cannot overshoot. It reports whether the call was
// granted.
func (s *Store) TryReserveBackground(ctx context.Context, indexer string, limit int) (bool, error) {
	if indexer == "" {
		return false, errors.New("aiolib: indexer required")
	}
	if limit <= 0 {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `INSERT INTO indexer_budget_usage(indexer,day_utc,background_calls,interactive_calls) VALUES(?,?,1,0)
ON CONFLICT(indexer,day_utc) DO UPDATE SET background_calls=indexer_budget_usage.background_calls+1
WHERE indexer_budget_usage.background_calls<? RETURNING background_calls`, indexer, DayUTC(s.now()), limit).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// RecordInteractive counts one interactive (play-time or manual) call.
// Interactive calls are never refused.
func (s *Store) RecordInteractive(ctx context.Context, indexer string) error {
	if indexer == "" {
		return errors.New("aiolib: indexer required")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO indexer_budget_usage(indexer,day_utc,background_calls,interactive_calls) VALUES(?,?,0,1)
ON CONFLICT(indexer,day_utc) DO UPDATE SET interactive_calls=indexer_budget_usage.interactive_calls+1`, indexer, DayUTC(s.now()))
	return err
}

// BudgetFor returns today's usage for an indexer (zero counts if none).
func (s *Store) BudgetFor(ctx context.Context, indexer string) (BudgetUsage, error) {
	u := BudgetUsage{Indexer: indexer, DayUTC: DayUTC(s.now())}
	err := s.db.QueryRowContext(ctx, `SELECT background_calls, interactive_calls FROM indexer_budget_usage WHERE indexer=? AND day_utc=?`, u.Indexer, u.DayUTC).
		Scan(&u.BackgroundCalls, &u.InteractiveCalls)
	if errors.Is(err, sql.ErrNoRows) {
		return u, nil
	}
	return u, err
}

// ListBudgets returns every indexer's usage for today, ordered by indexer.
func (s *Store) ListBudgets(ctx context.Context) ([]BudgetUsage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT indexer, day_utc, background_calls, interactive_calls FROM indexer_budget_usage WHERE day_utc=? ORDER BY indexer`, DayUTC(s.now()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BudgetUsage
	for rows.Next() {
		var u BudgetUsage
		if err := rows.Scan(&u.Indexer, &u.DayUTC, &u.BackgroundCalls, &u.InteractiveCalls); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// PruneBudgets deletes usage rows for days before the given day key.
func (s *Store) PruneBudgets(ctx context.Context, beforeDay string) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM indexer_budget_usage WHERE day_utc<?`, beforeDay)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
