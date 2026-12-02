package aiolib

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/schedule"
)

const (
	// RecheckStage0Interval is the delay before the first periodic re-check
	// after initial validation (1 day).
	RecheckStage0Interval = 24 * time.Hour

	// RecheckStage1Interval is the delay after passing Stage 0 (7 days).
	RecheckStage1Interval = 7 * 24 * time.Hour

	// RecheckStage2Interval is the steady-state delay for Stage 2+ (30 days).
	RecheckStage2Interval = 30 * 24 * time.Hour

	// DefaultRecheckInterval is how often Run wakes via internal/schedule to
	// scan for due releases when idle.
	DefaultRecheckInterval = 15 * time.Minute

	// DefaultRecheckPlaybackBackoff is how long Run waits after yielding to
	// active playback before checking again.
	DefaultRecheckPlaybackBackoff = 30 * time.Second

	// DefaultRecheckConcurrency is the default maximum number of releases
	// verified concurrently during a pass. Kept low so periodic re-STAT sweeps
	// never saturate NNTP playback connections.
	DefaultRecheckConcurrency = 1

	// DefaultRecheckBatchSize caps how many due releases (and queued recheck
	// jobs) are processed per scheduled pass.
	DefaultRecheckBatchSize = 50

	// DefaultRecheckRetryDelay is the backoff applied when a queued on-demand
	// recheck job fails with a transient error.
	DefaultRecheckRetryDelay = 5 * time.Minute

	// DefaultRecheckMaxAttempts caps retries for transient errors on queued
	// on-demand recheck jobs.
	DefaultRecheckMaxAttempts = 3
)

// ErrPlaybackActive is returned when a background re-check yields to live
// playback traffic.
var ErrPlaybackActive = errors.New("aiolib: yielding re-check to active playback")

// RecheckInterval returns the decaying re-check cadence for checkStage:
//   - Stage 0 -> 1 day
//   - Stage 1 -> 7 days
//   - Stage 2+ -> 30 days
func RecheckInterval(checkStage int) time.Duration {
	switch {
	case checkStage <= 0:
		return RecheckStage0Interval
	case checkStage == 1:
		return RecheckStage1Interval
	default:
		return RecheckStage2Interval
	}
}

// NextRecheckSchedule advances currentStage after a passing re-check and
// returns the next stage and next scheduled check timestamp.
func NextRecheckSchedule(currentStage int, now time.Time) (nextStage int, nextCheckAt time.Time) {
	if currentStage < 0 {
		currentStage = 0
	}
	nextStage = currentStage + 1
	return nextStage, now.Add(RecheckInterval(nextStage))
}

// NZBLoader reads stored .nzb payloads by their validated_releases.nzb_blob_key.
// *BlobCacheNZBStore and *DurableNZBStore implement NZBLoader directly.
type NZBLoader interface {
	GetNZB(ctx context.Context, blobKey string) ([]byte, error)
}

// GetNZB reads a stored .nzb payload from the blobcache namespace.
func (s *BlobCacheNZBStore) GetNZB(ctx context.Context, blobKey string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(blobKey) == "" {
		return nil, ErrNotFound
	}
	src, err := s.ns.Open(blobcache.Ref(blobKey))
	if err != nil {
		if errors.Is(err, blobcache.ErrNotFound) {
			return nil, fmt.Errorf("%w: %w", ErrNotFound, err)
		}
		return nil, err
	}
	defer src.Close()
	data, err := io.ReadAll(src)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return data, nil
}

// GetNZB reads a stored .nzb payload from the durable blob store.
func (s *DurableNZBStore) GetNZB(ctx context.Context, blobKey string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(blobKey) == "" {
		return nil, ErrNotFound
	}
	src, err := s.store.Open(s.namespace, blobcache.Ref(blobKey))
	if err != nil {
		if errors.Is(err, blobcache.ErrNotFound) {
			return nil, fmt.Errorf("%w: %w", ErrNotFound, err)
		}
		return nil, err
	}
	defer src.Close()
	data, err := io.ReadAll(src)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return data, nil
}

// QueueWaker nudges the background validation queue worker when replacement
// jobs are enqueued. *QueueWorker satisfies QueueWaker directly.
type QueueWaker interface {
	Wake()
}

// ---- store helpers for re-check scheduling ----

// GetValidatedReleaseByID returns a validated release by primary key, or
// ErrNotFound.
func (s *Store) GetValidatedReleaseByID(ctx context.Context, id int64) (ValidatedRelease, error) {
	v, err := scanRelease(s.db.QueryRowContext(ctx, `SELECT `+releaseCols+` FROM validated_releases WHERE id=?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return ValidatedRelease{}, ErrNotFound
	}
	return v, err
}

// ListReadyReleasesForTarget returns all status='ready' releases for a given
// (catalog_key, season, episode) across quality profiles.
func (s *Store) ListReadyReleasesForTarget(ctx context.Context, catalogKey int64, season, episode int) ([]ValidatedRelease, error) {
	return s.queryReleases(ctx,
		`SELECT `+releaseCols+` FROM validated_releases WHERE catalog_key=? AND season=? AND episode=? AND status=? ORDER BY quality_profile, id`,
		catalogKey, season, episode, ReleaseReady)
}

func (s *Store) listDueReleasesAt(ctx context.Context, nowUnix int64, limit int) ([]ValidatedRelease, error) {
	if limit <= 0 {
		limit = DefaultRecheckBatchSize
	}
	return s.queryReleases(ctx,
		`SELECT `+releaseCols+` FROM validated_releases WHERE status=? AND next_check_at>0 AND next_check_at<=? ORDER BY next_check_at, id LIMIT ?`,
		ReleaseReady, nowUnix, limit)
}

// recordRecheckChecked atomically updates a validated release's check metadata
// only if its primary key and release_id still match, avoiding clobbering a
// newer replacement written concurrently.
func (s *Store) recordRecheckChecked(ctx context.Context, id int64, releaseID, status string, par2Repairable bool, stage int, checkedAt, nextCheckAt int64) error {
	if status != ReleaseReady && status != ReleaseDecayed && status != ReleaseFailed {
		return fmt.Errorf("aiolib: invalid release status %q", status)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE validated_releases SET status=?, par2_repairable=?, check_stage=?, checked_at=?, next_check_at=? WHERE id=? AND release_id=?`,
		status, b2i(par2Repairable), stage, checkedAt, nextCheckAt, id, releaseID)
	return affected(res, err)
}

// ClaimNextRecheck atomically claims the oldest runnable queued recheck job
// (reason='recheck', not_before <= now) from validation_queue. Returns
// ErrNotFound when none is runnable.
func (s *Store) ClaimNextRecheck(ctx context.Context) (QueueItem, error) {
	return s.claimNextRecheckAt(ctx, s.unix())
}

func (s *Store) claimNextRecheckAt(ctx context.Context, nowUnix int64) (QueueItem, error) {
	for i := 0; i < 5; i++ {
		var id int64
		err := s.db.QueryRowContext(ctx,
			`SELECT id FROM validation_queue WHERE state=? AND reason=? AND not_before<=? ORDER BY not_before, id LIMIT 1`,
			QueueQueued, ReasonRecheck, nowUnix).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return QueueItem{}, ErrNotFound
		}
		if err != nil {
			return QueueItem{}, err
		}
		res, err := s.db.ExecContext(ctx,
			`UPDATE validation_queue SET state=?, last_error='', attempts=attempts+1, updated_at=? WHERE id=? AND state=?`,
			QueueRunning, nowUnix, id, QueueQueued)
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

// ---- recheck scheduler ----

// RecheckOutcome classifies the result of re-verifying one validated release.
type RecheckOutcome string

const (
	RecheckOutcomePassed  RecheckOutcome = "passed"
	RecheckOutcomeDecayed RecheckOutcome = "decayed"
	RecheckOutcomeYielded RecheckOutcome = "yielded"
	RecheckOutcomeSkipped RecheckOutcome = "skipped"
	RecheckOutcomeError   RecheckOutcome = "error"
)

// RecheckResult describes the outcome of verifying a single validated release.
type RecheckResult struct {
	ValidatedID       int64
	CatalogKey        int64
	Season            int
	Episode           int
	ReleaseID         string
	QualityProfile    string
	Outcome           RecheckOutcome
	Verdict           *Verdict
	CheckStage        int
	CheckedAt         int64
	NextCheckAt       int64
	PAR2Repairable    bool
	Blocklisted       bool
	ReplacementQueued bool
	ReplacementJobID  int64
	Reason            string
	Err               error
}

// PassSummary aggregates the outcomes of one RecheckScheduler.RunPass sweep.
type PassSummary struct {
	OnDemandJobs int
	Checked      int
	Passed       int
	Decayed      int
	Skipped      int
	Errors       int
	Yielded      bool
	HasMore      bool
	Results      []RecheckResult
}

// RecheckDeps groups the dependencies of RecheckScheduler.
type RecheckDeps struct {
	Store          *Store
	Validator      ReleaseValidator
	NZBLoader      NZBLoader
	Blocklist      ReleaseBlocklist // optional; recommended in production (*resolver.Service)
	PlaybackActive func() bool      // optional; when true, background re-checks yield to playback
	QueueWaker     QueueWaker       // optional; nudged when decay_replace jobs are enqueued (*QueueWorker)
}

// RecheckOptions configures RecheckScheduler. Zero fields take defaults.
type RecheckOptions struct {
	// PollInterval is how often Run scans for due releases via internal/schedule.
	// Defaults to DefaultRecheckInterval (15m).
	PollInterval time.Duration
	// PlaybackBackoff is how long Run waits after yielding to active playback
	// before checking again. Defaults to DefaultRecheckPlaybackBackoff (30s).
	PlaybackBackoff time.Duration
	// Concurrency bounds how many releases are re-checked simultaneously during
	// a scheduled pass. Defaults to DefaultRecheckConcurrency (1).
	Concurrency int
	// BatchSize caps how many due releases (and queued on-demand recheck jobs)
	// are processed per pass. Defaults to DefaultRecheckBatchSize (50).
	BatchSize int
	// StageIntervals optionally overrides the decaying cadence indexed by
	// check_stage (the final element repeats for higher stages). Empty defaults
	// to [1d, 7d, 30d].
	StageIntervals []time.Duration
	// RetryDelay is the backoff applied when a queued on-demand recheck job
	// encounters a transient error. Defaults to DefaultRecheckRetryDelay (5m).
	RetryDelay time.Duration
	// MaxAttempts caps transient retries for queued on-demand recheck jobs.
	// Defaults to DefaultRecheckMaxAttempts (3).
	MaxAttempts int
	// Now overrides the clock. Nil inherits deps.Store's clock (or time.Now).
	Now func() time.Time
	// Logger overrides the logger. Nil uses slog.Default().
	Logger *slog.Logger
}

// RecheckScheduler periodically re-verifies ready validated_releases on a
// decaying cadence (1d -> 7d -> 30d) and handles on-demand re-check requests
// from playback misses or the UI "Re-verify now" action.
//
// When a release decays beyond PAR2 repair, RecheckScheduler marks it decayed,
// records its release_id in resolver_bad, and enqueues a decay_replace job in
// validation_queue.
type RecheckScheduler struct {
	store          *Store
	validator      ReleaseValidator
	nzbLoader      NZBLoader
	blocklist      ReleaseBlocklist
	playbackActive func() bool
	queueWaker     QueueWaker
	opts           RecheckOptions
	log            *slog.Logger
	wakeCh         chan struct{}

	mu       sync.Mutex
	inFlight map[int64]struct{}
}

// NewRecheckScheduler validates dependencies and constructs a RecheckScheduler.
func NewRecheckScheduler(deps RecheckDeps, opts RecheckOptions) (*RecheckScheduler, error) {
	if deps.Store == nil {
		return nil, errors.New("aiolib: store required")
	}
	if deps.Validator == nil {
		return nil, errors.New("aiolib: release validator required")
	}
	if deps.NZBLoader == nil {
		return nil, errors.New("aiolib: nzb loader required")
	}
	for i, d := range opts.StageIntervals {
		if d <= 0 {
			return nil, fmt.Errorf("aiolib: stage interval %d must be positive", i)
		}
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultRecheckInterval
	}
	if opts.PlaybackBackoff <= 0 {
		opts.PlaybackBackoff = DefaultRecheckPlaybackBackoff
	}
	if opts.Concurrency <= 0 {
		opts.Concurrency = DefaultRecheckConcurrency
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = DefaultRecheckBatchSize
	}
	if opts.RetryDelay <= 0 {
		opts.RetryDelay = DefaultRecheckRetryDelay
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = DefaultRecheckMaxAttempts
	}
	if opts.Now == nil {
		if deps.Store.now != nil {
			opts.Now = deps.Store.now
		} else {
			opts.Now = time.Now
		}
	}
	if len(opts.StageIntervals) > 0 {
		opts.StageIntervals = append([]time.Duration(nil), opts.StageIntervals...)
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	return &RecheckScheduler{
		store:          deps.Store,
		validator:      deps.Validator,
		nzbLoader:      deps.NZBLoader,
		blocklist:      deps.Blocklist,
		playbackActive: deps.PlaybackActive,
		queueWaker:     deps.QueueWaker,
		opts:           opts,
		log:            log,
		wakeCh:         make(chan struct{}, 1),
		inFlight:       make(map[int64]struct{}),
	}, nil
}

// Wake nudges a running RecheckScheduler loop to check for due releases or
// queued on-demand recheck jobs immediately.
func (s *RecheckScheduler) Wake() {
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// EnqueueRecheck enqueues an on-demand re-check job (for example after a
// playback miss or UI "Re-verify now") and wakes a running scheduler loop.
func (s *RecheckScheduler) EnqueueRecheck(ctx context.Context, catalogKey int64, season, episode int) (QueueItem, bool, error) {
	item, created, err := s.store.Enqueue(ctx, catalogKey, season, episode, ReasonRecheck, 0)
	if err != nil {
		return QueueItem{}, false, err
	}
	s.Wake()
	return item, created, nil
}

// Run loops under internal/schedule wall-clock deadlines, draining queued
// on-demand recheck jobs and periodic due releases until ctx is cancelled.
func (s *RecheckScheduler) Run(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		summary, err := s.RunPass(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.log.Warn("aiolib: recheck pass failed", "err", err)
		}
		if summary.Yielded {
			if !s.wait(ctx, s.opts.PlaybackBackoff) {
				return ctx.Err()
			}
			continue
		}
		if summary.HasMore && err == nil {
			continue
		}
		if !s.wait(ctx, s.opts.PollInterval) {
			return ctx.Err()
		}
	}
}

// wait sleeps for interval using internal/schedule wall-clock deadlines so
// suspended hosts catch up promptly, while waking immediately on Wake() or
// context cancellation.
func (s *RecheckScheduler) wait(ctx context.Context, interval time.Duration) bool {
	d := schedule.New(s.opts.Now(), interval)
	for ctx.Err() == nil {
		left := d.Remaining(s.opts.Now())
		if left == 0 {
			return true
		}
		t := time.NewTimer(min(left, schedule.MaxWait))
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-s.wakeCh:
			t.Stop()
			return ctx.Err() == nil
		case <-t.C:
		}
	}
	return false
}

// RunPass runs one scheduled pass: first draining queued on-demand recheck jobs
// (up to BatchSize) and then checking due ready releases (up to BatchSize) with
// up to Concurrency parallel verifications. It yields immediately when playback
// is active and respects ctx cancellation.
func (s *RecheckScheduler) RunPass(ctx context.Context) (PassSummary, error) {
	if err := ctx.Err(); err != nil {
		return PassSummary{}, err
	}
	started := s.opts.Now()
	if s.isPlaybackActive() {
		s.log.Debug("aiolib: recheck pass yielded; playback active")
		return PassSummary{Yielded: true}, nil
	}
	s.log.Debug("aiolib: recheck pass started",
		"concurrency", s.opts.Concurrency,
		"batch_size", s.opts.BatchSize,
	)

	var (
		summary PassSummary
		mu      sync.Mutex
	)
	defer func() {
		s.log.Debug("aiolib: recheck pass completed",
			"on_demand_jobs", summary.OnDemandJobs,
			"checked", summary.Checked,
			"passed", summary.Passed,
			"decayed", summary.Decayed,
			"skipped", summary.Skipped,
			"errors", summary.Errors,
			"yielded", summary.Yielded,
			"has_more", summary.HasMore,
			"duration", s.opts.Now().Sub(started),
		)
	}()

	// Phase 1: queued on-demand recheck jobs (playback misses / UI Re-verify now).
	jobCount, jobMore, jobYielded, jobErr := s.runQueuedRechecks(ctx, &summary, &mu)
	summary.OnDemandJobs = jobCount
	if jobYielded {
		summary.Yielded = true
		return summary, ctx.Err()
	}
	if jobErr != nil {
		return summary, jobErr
	}
	if err := ctx.Err(); err != nil {
		return summary, err
	}
	if s.isPlaybackActive() {
		summary.Yielded = true
		return summary, nil
	}

	// Phase 2: periodic due ready releases.
	due, err := s.store.listDueReleasesAt(ctx, s.opts.Now().Unix(), s.opts.BatchSize)
	if err != nil {
		return summary, err
	}
	s.log.Debug("aiolib: recheck due releases selected",
		"due_count", len(due),
		"on_demand_jobs", jobCount,
	)
	if len(due) == 0 {
		summary.HasMore = jobMore && summary.Errors == 0
		return summary, nil
	}

	dueYielded, dueErr := s.runDueBatch(ctx, due, &summary, &mu)
	if dueYielded {
		summary.Yielded = true
	}
	if dueErr != nil {
		return summary, dueErr
	}
	if !summary.Yielded && summary.Errors == 0 && (jobMore || len(due) == s.opts.BatchSize) {
		summary.HasMore = true
	}
	return summary, nil
}

// RecheckRelease synchronously runs a full STAT + PAR2 re-check on rel and
// applies the pass (cadence advance) or decay (mark decayed + blocklist +
// enqueue decay_replace) state transitions. Intended for direct on-demand
// callers such as the UI "Re-verify now" action or playback-miss handlers.
func (s *RecheckScheduler) RecheckRelease(ctx context.Context, rel ValidatedRelease) (RecheckResult, error) {
	if err := ctx.Err(); err != nil {
		return RecheckResult{}, err
	}
	return s.recheckOne(ctx, rel, true, false)
}

// RecheckSlot looks up a specific (catalogKey, season, episode, profile)
// validated release and synchronously re-verifies it.
func (s *RecheckScheduler) RecheckSlot(ctx context.Context, catalogKey int64, season, episode int, profile string) (RecheckResult, error) {
	if err := ctx.Err(); err != nil {
		return RecheckResult{}, err
	}
	rel, err := s.store.GetValidatedRelease(ctx, catalogKey, season, episode, profile)
	if err != nil {
		return RecheckResult{}, err
	}
	return s.recheckOne(ctx, rel, true, false)
}

// RecheckTarget synchronously re-verifies all ready validated releases for
// (catalogKey, season, episode) across quality profiles.
func (s *RecheckScheduler) RecheckTarget(ctx context.Context, catalogKey int64, season, episode int) ([]RecheckResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	rels, err := s.store.ListReadyReleasesForTarget(ctx, catalogKey, season, episode)
	if err != nil {
		return nil, err
	}
	results := make([]RecheckResult, 0, len(rels))
	for _, rel := range rels {
		if err := ctx.Err(); err != nil {
			return results, err
		}
		res, rerr := s.recheckOne(ctx, rel, true, false)
		results = append(results, res)
		if rerr != nil && ctx.Err() != nil {
			return results, ctx.Err()
		}
	}
	return results, nil
}

func (s *RecheckScheduler) runQueuedRechecks(ctx context.Context, summary *PassSummary, mu *sync.Mutex) (processed int, hasMore bool, yielded bool, retErr error) {
	workers := min(s.opts.Concurrency, s.opts.BatchSize)

	var (
		claimed    atomic.Int64
		doneCount  atomic.Int64
		hitYield   atomic.Bool
		firstErrMu sync.Mutex
		firstErr   error
	)
	setErr := func(err error) {
		if err == nil {
			return
		}
		firstErrMu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		firstErrMu.Unlock()
	}

	runWorker := func() {
		for {
			if ctx.Err() != nil {
				setErr(ctx.Err())
				return
			}
			if s.isPlaybackActive() {
				hitYield.Store(true)
				return
			}
			n := claimed.Add(1)
			if int(n) > s.opts.BatchSize {
				claimed.Add(-1)
				return
			}
			job, err := s.store.claimNextRecheckAt(ctx, s.opts.Now().Unix())
			if errors.Is(err, ErrNotFound) {
				claimed.Add(-1)
				return
			}
			if err != nil {
				claimed.Add(-1)
				setErr(err)
				return
			}
			results, jobYielded, jerr := s.processQueuedRecheckJob(ctx, job)
			if len(results) > 0 {
				mu.Lock()
				for _, r := range results {
					recordPassResult(summary, r)
				}
				mu.Unlock()
			}
			if jobYielded {
				hitYield.Store(true)
				return
			}
			if jerr != nil {
				if ctx.Err() != nil {
					setErr(ctx.Err())
					return
				}
				s.log.Warn("aiolib: queued recheck job failed", "job_id", job.ID, "err", jerr)
				setErr(jerr)
				return
			}
			doneCount.Add(1)
		}
	}

	if workers <= 1 {
		runWorker()
	} else {
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				runWorker()
			}()
		}
		wg.Wait()
	}

	processed = int(doneCount.Load())
	yielded = hitYield.Load()
	hasMore = !yielded && firstErr == nil && processed >= s.opts.BatchSize
	return processed, hasMore, yielded, firstErr
}

// processQueuedRecheckJob executes one claimed validation_queue job with
// reason='recheck'. Because Store.Enqueue deduplicates against any queued or
// running job for the same (catalog_key, season, episode), this method acks
// the recheck job BEFORE enqueuing any decay_replace replacement job.
func (s *RecheckScheduler) processQueuedRecheckJob(ctx context.Context, job QueueItem) ([]RecheckResult, bool, error) {
	if err := ctx.Err(); err != nil {
		s.deferShutdown(job.ID)
		return nil, false, err
	}
	if s.isPlaybackActive() {
		_ = s.store.Defer(ctx, job.ID, ErrPlaybackActive.Error(), 0)
		return nil, true, nil
	}

	rels, err := s.store.ListReadyReleasesForTarget(ctx, job.CatalogKey, job.Season, job.Episode)
	if err != nil {
		if ctx.Err() != nil {
			s.deferShutdown(job.ID)
			return nil, false, ctx.Err()
		}
		retryAt := s.opts.Now().Add(s.opts.RetryDelay).Unix()
		_ = s.store.Fail(ctx, job.ID, err.Error(), retryAt, s.opts.MaxAttempts)
		return nil, false, err
	}
	if len(rels) == 0 {
		if aerr := s.store.Ack(ctx, job.ID); aerr != nil {
			return nil, false, aerr
		}
		return nil, false, nil
	}

	var (
		results      []RecheckResult
		anyDecayed   bool
		transientErr error
	)
	for _, rel := range rels {
		if err := ctx.Err(); err != nil {
			s.deferShutdown(job.ID)
			return results, false, err
		}
		if s.isPlaybackActive() {
			_ = s.store.Defer(ctx, job.ID, ErrPlaybackActive.Error(), 0)
			return results, true, nil
		}
		if !s.acquireInFlight(rel.ID) {
			results = append(results, RecheckResult{
				ValidatedID:    rel.ID,
				CatalogKey:     rel.CatalogKey,
				Season:         rel.Season,
				Episode:        rel.Episode,
				ReleaseID:      rel.ReleaseID,
				QualityProfile: rel.QualityProfile,
				Outcome:        RecheckOutcomeSkipped,
				Reason:         "already in flight",
			})
			continue
		}
		res, rerr := s.recheckOne(ctx, rel, false, true)
		s.releaseInFlight(rel.ID)

		if errors.Is(rerr, ErrPlaybackActive) || res.Outcome == RecheckOutcomeYielded {
			if ctx.Err() != nil {
				s.deferShutdown(job.ID)
				return results, false, ctx.Err()
			}
			_ = s.store.Defer(ctx, job.ID, ErrPlaybackActive.Error(), 0)
			return results, true, nil
		}
		if rerr != nil && ctx.Err() != nil {
			s.deferShutdown(job.ID)
			return results, false, ctx.Err()
		}
		results = append(results, res)
		if res.Outcome == RecheckOutcomeDecayed {
			anyDecayed = true
		}
		if res.Outcome == RecheckOutcomeError && transientErr == nil {
			transientErr = rerr
		}
	}

	if transientErr != nil && !anyDecayed {
		retryAt := s.opts.Now().Add(s.opts.RetryDelay).Unix()
		if ferr := s.store.Fail(ctx, job.ID, transientErr.Error(), retryAt, s.opts.MaxAttempts); ferr != nil {
			return results, false, ferr
		}
		return results, false, nil
	}

	// Ack before enqueuing decay_replace so Store.Enqueue does not deduplicate
	// against this still-running recheck row.
	if aerr := s.store.Ack(ctx, job.ID); aerr != nil {
		return results, false, aerr
	}
	if anyDecayed {
		qItem, created, qerr := s.store.Enqueue(ctx, job.CatalogKey, job.Season, job.Episode, ReasonDecayReplace, 0)
		if qerr != nil {
			return results, false, fmt.Errorf("enqueue decay_replace: %w", qerr)
		}
		for i := range results {
			if results[i].Outcome == RecheckOutcomeDecayed {
				results[i].ReplacementQueued = true
				results[i].ReplacementJobID = qItem.ID
			}
		}
		if created || qItem.State == QueueQueued {
			s.wakeQueue()
		}
	}
	return results, false, nil
}

func (s *RecheckScheduler) runDueBatch(ctx context.Context, due []ValidatedRelease, summary *PassSummary, mu *sync.Mutex) (yielded bool, retErr error) {
	workers := min(s.opts.Concurrency, len(due))
	var (
		nextIdx  atomic.Int64
		hitYield atomic.Bool
		cancelMu sync.Mutex
		cancelEr error
	)
	setCancel := func(err error) {
		if err == nil {
			return
		}
		cancelMu.Lock()
		if cancelEr == nil {
			cancelEr = err
		}
		cancelMu.Unlock()
	}

	runWorker := func() {
		for {
			if err := ctx.Err(); err != nil {
				setCancel(err)
				return
			}
			if s.isPlaybackActive() {
				hitYield.Store(true)
				return
			}
			idx := int(nextIdx.Add(1) - 1)
			if idx >= len(due) {
				return
			}
			rel := due[idx]
			if !s.acquireInFlight(rel.ID) {
				s.log.Debug("aiolib: recheck skipped; already in flight", "validated_id", rel.ID, "catalog_key", rel.CatalogKey, "release_id", rel.ReleaseID)
				mu.Lock()
				recordPassResult(summary, RecheckResult{
					ValidatedID:    rel.ID,
					CatalogKey:     rel.CatalogKey,
					Season:         rel.Season,
					Episode:        rel.Episode,
					ReleaseID:      rel.ReleaseID,
					QualityProfile: rel.QualityProfile,
					Outcome:        RecheckOutcomeSkipped,
					Reason:         "already in flight",
				})
				mu.Unlock()
				continue
			}
			res, err := s.recheckOne(ctx, rel, true, true)
			s.releaseInFlight(rel.ID)

			if errors.Is(err, ErrPlaybackActive) || res.Outcome == RecheckOutcomeYielded {
				if ctx.Err() != nil {
					setCancel(ctx.Err())
					return
				}
				hitYield.Store(true)
				return
			}
			if err != nil && ctx.Err() != nil {
				setCancel(ctx.Err())
				return
			}
			mu.Lock()
			recordPassResult(summary, res)
			mu.Unlock()
		}
	}

	if workers <= 1 {
		runWorker()
	} else {
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				runWorker()
			}()
		}
		wg.Wait()
	}

	return hitYield.Load(), cancelEr
}

func (s *RecheckScheduler) recheckOne(ctx context.Context, rel ValidatedRelease, enqueueReplacement, yieldToPlayback bool) (RecheckResult, error) {
	started := s.opts.Now()
	res := RecheckResult{
		ValidatedID:    rel.ID,
		CatalogKey:     rel.CatalogKey,
		Season:         rel.Season,
		Episode:        rel.Episode,
		ReleaseID:      rel.ReleaseID,
		QualityProfile: rel.QualityProfile,
		CheckStage:     rel.CheckStage,
	}

	if err := ctx.Err(); err != nil {
		res.Outcome = RecheckOutcomeYielded
		res.Err = err
		return res, err
	}
	if yieldToPlayback && s.isPlaybackActive() {
		res.Outcome = RecheckOutcomeYielded
		res.Err = ErrPlaybackActive
		s.log.Debug("aiolib: recheck yielded; playback active",
			"validated_id", rel.ID,
			"catalog_key", rel.CatalogKey,
			"release_id", rel.ReleaseID,
		)
		return res, ErrPlaybackActive
	}

	nzbData, err := s.nzbLoader.GetNZB(ctx, rel.NZBBlobKey)
	if err != nil {
		if ctx.Err() != nil {
			res.Outcome = RecheckOutcomeYielded
			res.Err = ctx.Err()
			return res, ctx.Err()
		}
		if errors.Is(err, ErrNotFound) || errors.Is(err, blobcache.ErrNotFound) {
			// Local .nzb blob is missing (e.g. evicted): mark decayed and queue
			// replacement without blocklisting the upstream release_id.
			return s.applyDecay(ctx, rel, res, "stored nzb missing", false, enqueueReplacement)
		}
		res.Outcome = RecheckOutcomeError
		res.Reason = fmt.Sprintf("load nzb: %v", err)
		res.Err = err
		return res, err
	}

	valCtx := s.validationContext(ctx, yieldToPlayback)
	verdict, verr := s.validator.Validate(valCtx, nzbData)
	if ctx.Err() != nil {
		res.Outcome = RecheckOutcomeYielded
		res.Err = ctx.Err()
		return res, ctx.Err()
	}
	if errors.Is(verr, ErrPlaybackActive) {
		res.Outcome = RecheckOutcomeYielded
		res.Err = ErrPlaybackActive
		return res, ErrPlaybackActive
	}
	if verr != nil {
		if errors.Is(verr, nzb.ErrInvalid) {
			return s.applyDecay(ctx, rel, res, fmt.Sprintf("decayed: invalid nzb: %v", verr), true, enqueueReplacement)
		}
		// Transient NNTP/provider error: keep release ready so it retries later.
		s.log.Warn("aiolib: recheck transient error; will retry", "validated_id", rel.ID, "catalog_key", rel.CatalogKey, "release_id", rel.ReleaseID, "err", verr)
		res.Outcome = RecheckOutcomeError
		res.Reason = verr.Error()
		res.Err = verr
		return res, verr
	}

	res.Verdict = &verdict
	if verdict.Playable() {
		now := s.opts.Now()
		nextStage := max(0, rel.CheckStage) + 1
		nextCheckAt := now.Add(s.intervalForStage(nextStage)).Unix()
		repairable := verdict.Status == StatusRepairable

		if err := s.store.recordRecheckChecked(ctx, rel.ID, rel.ReleaseID, ReleaseReady, repairable, nextStage, now.Unix(), nextCheckAt); err != nil {
			if errors.Is(err, ErrNotFound) {
				s.log.Debug("aiolib: recheck skipped; release superseded or deleted", "validated_id", rel.ID, "catalog_key", rel.CatalogKey, "release_id", rel.ReleaseID)
				res.Outcome = RecheckOutcomeSkipped
				res.Reason = "release superseded or deleted"
				return res, nil
			}
			res.Outcome = RecheckOutcomeError
			res.Err = err
			return res, err
		}
		res.Outcome = RecheckOutcomePassed
		res.CheckStage = nextStage
		res.CheckedAt = now.Unix()
		res.NextCheckAt = nextCheckAt
		res.PAR2Repairable = repairable
		s.log.Debug("aiolib: recheck passed",
			"validated_id", rel.ID,
			"catalog_key", rel.CatalogKey,
			"release_id", rel.ReleaseID,
			"prev_stage", rel.CheckStage,
			"next_stage", nextStage,
			"next_check_at", nextCheckAt,
			"par2_repairable", repairable,
			"duration", s.opts.Now().Sub(started),
		)
		return res, nil
	}

	reason := strings.TrimSpace(verdict.Reason)
	if reason == "" {
		reason = string(verdict.Status)
	}
	if reason == "" {
		reason = "unrepairable"
	}
	return s.applyDecay(ctx, rel, res, "decayed: "+reason, true, enqueueReplacement)
}

func (s *RecheckScheduler) applyDecay(ctx context.Context, rel ValidatedRelease, res RecheckResult, reason string, blocklist, enqueueReplacement bool) (RecheckResult, error) {
	nowUnix := s.opts.Now().Unix()
	if err := s.store.recordRecheckChecked(ctx, rel.ID, rel.ReleaseID, ReleaseDecayed, false, rel.CheckStage, nowUnix, 0); err != nil {
		if errors.Is(err, ErrNotFound) {
			res.Outcome = RecheckOutcomeSkipped
			res.Reason = "release superseded or deleted"
			return res, nil
		}
		res.Outcome = RecheckOutcomeError
		res.Err = err
		return res, err
	}

	res.Outcome = RecheckOutcomeDecayed
	res.CheckedAt = nowUnix
	res.NextCheckAt = 0
	res.PAR2Repairable = false
	res.Reason = reason

	if blocklist && s.blocklist != nil && rel.ReleaseID != "" {
		if berr := s.blocklist.MarkBad(ctx, rel.ReleaseID, reason); berr != nil {
			s.log.Warn("aiolib: failed to blocklist decayed release", "release_id", rel.ReleaseID, "reason", reason, "err", berr)
		} else {
			res.Blocklisted = true
		}
	}

	if enqueueReplacement {
		qItem, created, qerr := s.store.Enqueue(ctx, rel.CatalogKey, rel.Season, rel.Episode, ReasonDecayReplace, 0)
		if qerr != nil {
			res.Err = fmt.Errorf("enqueue decay_replace: %w", qerr)
			return res, res.Err
		}
		res.ReplacementQueued = true
		res.ReplacementJobID = qItem.ID
		if created || qItem.State == QueueQueued {
			s.wakeQueue()
		}
	}

	s.log.Debug("aiolib: recheck decayed",
		"validated_id", rel.ID,
		"catalog_key", rel.CatalogKey,
		"release_id", rel.ReleaseID,
		"check_stage", rel.CheckStage,
		"reason", reason,
		"blocklisted", res.Blocklisted,
		"replacement_queued", res.ReplacementQueued,
		"replacement_job_id", res.ReplacementJobID,
	)
	return res, nil
}

func (s *RecheckScheduler) validationContext(ctx context.Context, yieldToPlayback bool) context.Context {
	if !yieldToPlayback {
		if core.IsBackgroundCheck(ctx) {
			return ctx
		}
		return core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })
	}
	parent := ctx
	return core.WithBackgroundBudget(ctx, func(_ context.Context, resource, source string, amount int64) error {
		if amount > 0 && s.isPlaybackActive() {
			return ErrPlaybackActive
		}
		return core.SpendBackground(parent, resource, source, amount)
	})
}

func (s *RecheckScheduler) intervalForStage(stage int) time.Duration {
	if len(s.opts.StageIntervals) == 0 {
		return RecheckInterval(stage)
	}
	if stage <= 0 {
		return s.opts.StageIntervals[0]
	}
	if stage >= len(s.opts.StageIntervals) {
		return s.opts.StageIntervals[len(s.opts.StageIntervals)-1]
	}
	return s.opts.StageIntervals[stage]
}

func (s *RecheckScheduler) isPlaybackActive() bool {
	return s.playbackActive != nil && s.playbackActive()
}

func (s *RecheckScheduler) wakeQueue() {
	if s.queueWaker != nil {
		s.queueWaker.Wake()
	}
}

func (s *RecheckScheduler) deferShutdown(jobID int64) {
	dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.store.Defer(dctx, jobID, "", 0)
}

func (s *RecheckScheduler) acquireInFlight(id int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, busy := s.inFlight[id]; busy {
		return false
	}
	s.inFlight[id] = struct{}{}
	return true
}

func (s *RecheckScheduler) releaseInFlight(id int64) {
	s.mu.Lock()
	delete(s.inFlight, id)
	s.mu.Unlock()
}

func recordPassResult(summary *PassSummary, r RecheckResult) {
	summary.Results = append(summary.Results, r)
	switch r.Outcome {
	case RecheckOutcomePassed:
		summary.Checked++
		summary.Passed++
	case RecheckOutcomeDecayed:
		summary.Checked++
		summary.Decayed++
	case RecheckOutcomeSkipped:
		summary.Skipped++
	case RecheckOutcomeError:
		summary.Errors++
	case RecheckOutcomeYielded:
		summary.Yielded = true
	}
}
