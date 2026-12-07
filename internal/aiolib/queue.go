package aiolib

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/nzb"
)

const (
	// DefaultInteractiveReserve is the fraction of each indexer's daily API
	// limit held back strictly for interactive / play-time searches (20%).
	DefaultInteractiveReserve = 0.20

	// DefaultIndexerDailyCap is the fallback daily API limit used when an
	// indexer does not configure or report a cap. Zero means unlimited
	// (uncapped) unless explicitly configured by the user.
	DefaultIndexerDailyCap = 0

	// DefaultMaxCandidates is the maximum number of ranked candidates fetched
	// and validated per queue job before marking the job failed.
	DefaultMaxCandidates = 5

	// DefaultMaxAttempts is the retry cap for transient errors before a job
	// transitions to failed.
	DefaultMaxAttempts = 3

	// DefaultPollInterval is how often Run polls validation_queue when idle.
	DefaultPollInterval = 5 * time.Second

	// DefaultRetryDelay is the backoff applied on transient job errors.
	DefaultRetryDelay = 5 * time.Minute

	// DefaultStaleTimeout is how long a running job may sit untouched before
	// startup recovery moves it back to queued.
	DefaultStaleTimeout = 15 * time.Minute

	// DefaultInitialRecheckInterval is the initial next_check_at offset for a
	// newly validated release (stage 0 -> 1 day).
	DefaultInitialRecheckInterval = 24 * time.Hour

	// DefaultConnectionsPerWorker is the assumed NNTP connection footprint per
	// concurrent validation job (matching usenet.Fetcher.StatStream's 4 STAT
	// connections per batch).
	DefaultConnectionsPerWorker = 4

	// DefaultMaxQueueConcurrency caps dynamically sized parallel validation
	// workers so misconfigured pools cannot spawn unbounded goroutines.
	DefaultMaxQueueConcurrency = 24

	// DefaultMaxValidationConcurrency caps the dynamically sized Usenet
	// validation stage when MaxConcurrency is not set explicitly. Far more
	// parallel validations than this starve each other of provider
	// connections and run into CandidateTimeout.
	DefaultMaxValidationConcurrency = 16

	// DefaultHostBusyDeferDelay is how long a job waits when an indexer's
	// per-host limiter refuses a call. No attempt is consumed.
	DefaultHostBusyDeferDelay = 15 * time.Second

	// DefaultPacedRetryWindow is how long a job waits for a paced indexer
	// (one with a requests-per-minute limit) to free a turn before it is
	// deferred as host busy.
	DefaultPacedRetryWindow = 30 * time.Second
)

// ReasonPriority returns the numeric priority rank of a validation_queue
// reason (lower values run first):
// manual (0) > decay_replace (1) > aired (2) > initial (3) > recheck (4).
func ReasonPriority(reason string) int {
	switch reason {
	case ReasonManual:
		return 0
	case ReasonDecayReplace:
		return 1
	case ReasonAired:
		return 2
	case ReasonInitial:
		return 3
	case ReasonRecheck:
		return 4
	default:
		return 5
	}
}

func (s *Store) preferredMediaOrder(ctx context.Context) (first, second string) {
	var runningMovie, runningShow int
	rows, err := s.db.QueryContext(ctx, `SELECT COALESCE(lm.media_type, ''), COUNT(*)
FROM validation_queue vq
LEFT JOIN library_monitors lm ON lm.catalog_key = vq.catalog_key
WHERE vq.state=?
GROUP BY COALESCE(lm.media_type, '')`, QueueRunning)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var mt string
			var cnt int
			if rows.Scan(&mt, &cnt) == nil {
				switch mt {
				case MediaMovie:
					runningMovie = cnt
				case MediaShow:
					runningShow = cnt
				}
			}
		}
	}

	if runningMovie < runningShow {
		return MediaMovie, MediaShow
	}
	if runningShow < runningMovie {
		return MediaShow, MediaMovie
	}

	s.claimMu.Lock()
	last := s.lastClaimMediaType
	s.claimMu.Unlock()
	if last == MediaMovie {
		return MediaShow, MediaMovie
	}
	return MediaMovie, MediaShow
}

// ClaimNextPrioritized atomically claims the highest-priority runnable queued
// job (not_before <= now), ordering by manual > decay_replace > aired >
// initial > recheck, then balancing across media_type (movie vs show) so
// libraries scan in parallel, then newest-first by release/air date with
// fallback season DESC, episode DESC, id DESC. Returns ErrNotFound when no
// runnable job is available.
func (s *Store) ClaimNextPrioritized(ctx context.Context) (QueueItem, error) {
	s.backfillCatalogSortDates(ctx)
	now := s.unix()
	const query = `SELECT vq.id, COALESCE(lm.media_type, '') FROM validation_queue vq
LEFT JOIN library_monitors lm ON lm.catalog_key = vq.catalog_key
WHERE vq.state=? AND vq.not_before<=?
ORDER BY CASE vq.reason
	WHEN ? THEN 0
	WHEN ? THEN 1
	WHEN ? THEN 2
	WHEN ? THEN 3
	WHEN ? THEN 4
	ELSE 5
END ASC,
CASE COALESCE(lm.media_type, '')
	WHEN ? THEN 0
	WHEN ? THEN 1
	ELSE 2
END ASC,
CASE WHEN vq.sort_date<>0 THEN 0 ELSE 1 END ASC,
vq.sort_date DESC,
vq.season DESC, vq.episode DESC, vq.id DESC
LIMIT 1`

	for i := 0; i < 5; i++ {
		firstMedia, secondMedia := s.preferredMediaOrder(ctx)
		var id int64
		var mediaType string
		err := s.db.QueryRowContext(ctx, query,
			QueueQueued, now,
			ReasonManual, ReasonDecayReplace, ReasonAired, ReasonInitial, ReasonRecheck,
			firstMedia, secondMedia,
		).Scan(&id, &mediaType)
		if errors.Is(err, sql.ErrNoRows) {
			return QueueItem{}, ErrNotFound
		}
		if err != nil {
			return QueueItem{}, err
		}
		res, err := s.db.ExecContext(ctx,
			`UPDATE validation_queue SET state=?, last_error='', attempts=attempts+1, updated_at=? WHERE id=? AND state=?`,
			QueueRunning, now, id, QueueQueued)
		if err != nil {
			return QueueItem{}, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return QueueItem{}, err
		} else if n == 1 {
			if mediaType != "" {
				s.claimMu.Lock()
				s.lastClaimMediaType = mediaType
				s.claimMu.Unlock()
			}
			return s.GetQueueItem(ctx, id)
		}
	}
	return QueueItem{}, ErrNotFound
}

// Defer moves a running job back to queued with not_before set to notBefore
// without consuming a retry attempt (used for budget exhaustion and graceful
// shutdown).
func (s *Store) Defer(ctx context.Context, id int64, cause string, notBefore int64) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE validation_queue
SET state=?, last_error=?, not_before=?, attempts=CASE WHEN attempts>0 THEN attempts-1 ELSE 0 END, updated_at=?
WHERE id=? AND state=?`,
		QueueQueued, cause, notBefore, s.unix(), id, QueueRunning)
	return affected(res, err)
}

// TryReserveBackgroundCapped atomically reserves one background API call for
// indexer today if doing so stays strictly within BOTH the background share
// (BackgroundLimit(dailyCap, interactiveReserve)) AND the total daily cap
// (background_calls + interactive_calls < dailyCap). This ensures background
// work never consumes the interactive reserve and never pushes total usage
// past dailyCap after interactive searches.
func (s *Store) TryReserveBackgroundCapped(ctx context.Context, indexer string, dailyCap int, interactiveReserve float64) (bool, error) {
	if indexer == "" {
		return false, errors.New("aiolib: indexer required")
	}
	if dailyCap <= 0 {
		// Uncapped / unlimited: record usage without refusing.
		_, err := s.db.ExecContext(ctx, `INSERT INTO indexer_budget_usage(indexer,day_utc,background_calls,interactive_calls) VALUES(?,?,1,0)
ON CONFLICT(indexer,day_utc) DO UPDATE SET background_calls=indexer_budget_usage.background_calls+1`,
			indexer, DayUTC(s.now()))
		return err == nil, err
	}
	bgLimit := BackgroundLimit(dailyCap, interactiveReserve)
	if bgLimit <= 0 {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `INSERT INTO indexer_budget_usage(indexer,day_utc,background_calls,interactive_calls) VALUES(?,?,1,0)
ON CONFLICT(indexer,day_utc) DO UPDATE SET background_calls=indexer_budget_usage.background_calls+1
WHERE indexer_budget_usage.background_calls<? AND (indexer_budget_usage.background_calls+indexer_budget_usage.interactive_calls)<? RETURNING background_calls`,
		indexer, DayUTC(s.now()), bgLimit, dailyCap).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// SearchTarget holds the indexer search request and target quality profile for
// a validation_queue job.
type SearchTarget struct {
	Request        core.SearchRequest
	QualityProfile string
}

// TargetResolver maps a queue job (and its Monitor row when present) to a
// SearchTarget.
type TargetResolver interface {
	ResolveTarget(ctx context.Context, job QueueItem, mon *Monitor) (SearchTarget, error)
}

// TargetResolverFunc adapts a function to TargetResolver.
type TargetResolverFunc func(ctx context.Context, job QueueItem, mon *Monitor) (SearchTarget, error)

func (f TargetResolverFunc) ResolveTarget(ctx context.Context, job QueueItem, mon *Monitor) (SearchTarget, error) {
	return f(ctx, job, mon)
}

// BudgetedIndexer is one searchable Usenet indexer with a daily API call cap.
type BudgetedIndexer interface {
	Name() string
	DailyCap() int
	Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error)
	FetchNZB(ctx context.Context, rel core.Release) ([]byte, error)
}

// OptionalIndexer is implemented by indexers the owner marked optional:
// library indexing can finish without them when they are over budget or rate
// limited. An indexer that does not implement it is mandatory.
type OptionalIndexer interface {
	Optional() bool
}

// callChargedIndexer is implemented by indexers that report each real
// (uncached) network call through core.WithCallCharge. The queue charges the
// indexer's background budget from that callback, so cache hits and local
// pauses spend nothing. Other indexers are charged before each call.
type callChargedIndexer interface {
	ChargesOnAdmission() bool
}

// unlimitedIndexer is implemented by indexers whose owner turned off the
// local daily limit: the aiolib daily cap does not apply to them.
type unlimitedIndexer interface {
	UnlimitedDaily() bool
}

func indexerOptional(idx BudgetedIndexer) bool {
	o, ok := idx.(OptionalIndexer)
	return ok && o.Optional()
}

func indexerChargesOnAdmission(idx BudgetedIndexer) bool {
	c, ok := idx.(callChargedIndexer)
	return ok && c.ChargesOnAdmission()
}

// IndexerProvider returns the currently enabled Usenet indexers in priority
// order.
type IndexerProvider interface {
	Indexers() []BudgetedIndexer
}

type staticIndexers []BudgetedIndexer

func (s staticIndexers) Indexers() []BudgetedIndexer {
	return append([]BudgetedIndexer(nil), s...)
}

// StaticIndexers returns an IndexerProvider serving a fixed slice of indexers.
func StaticIndexers(indexers ...BudgetedIndexer) IndexerProvider {
	return staticIndexers(append([]BudgetedIndexer(nil), indexers...))
}

type newznabIndexer struct {
	client *newznab.Client
}

func (n newznabIndexer) Name() string  { return n.client.Name() }
func (n newznabIndexer) DailyCap() int { return n.client.DailyAPILimit() }

// Optional reports the owner's optional flag for the indexer.
func (n newznabIndexer) Optional() bool { return n.client.Config().Optional }

// ChargesOnAdmission marks newznab calls as charged only when the client
// admits an uncached network request.
func (n newznabIndexer) ChargesOnAdmission() bool { return true }

// UnlimitedDaily reports that the owner removed the local daily limit.
func (n newznabIndexer) UnlimitedDaily() bool { return n.client.Config().UnlimitedDailyLimit }

func (n newznabIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return n.client.Search(ctx, req)
}

func (n newznabIndexer) FetchNZB(ctx context.Context, rel core.Release) ([]byte, error) {
	return n.client.FetchNZB(ctx, rel)
}

type newznabProvider struct {
	mgr *newznab.Manager
}

// NewznabIndexerProvider wraps Ether's *newznab.Manager as an IndexerProvider,
// exposing all enabled Usenet (non-torrent) indexers in priority order.
func NewznabIndexerProvider(mgr *newznab.Manager) IndexerProvider {
	return newznabProvider{mgr: mgr}
}

func (p newznabProvider) Indexers() []BudgetedIndexer {
	if p.mgr == nil {
		return nil
	}
	clients := p.mgr.Clients()
	out := make([]BudgetedIndexer, 0, len(clients))
	for _, cl := range clients {
		cfg := cl.Config()
		if !cfg.Enabled || cfg.IsTorrent() {
			continue
		}
		out = append(out, newznabIndexer{client: cl})
	}
	return out
}

// CandidateRanker filters and ranks raw indexer search results best-first.
// In production this is wired to Ether's resolver ranking/scoring logic.
type CandidateRanker interface {
	Rank(ctx context.Context, target SearchTarget, releases []core.Release) ([]core.Release, error)
}

// CandidateRankerFunc adapts a function to CandidateRanker.
type CandidateRankerFunc func(ctx context.Context, target SearchTarget, releases []core.Release) ([]core.Release, error)

func (f CandidateRankerFunc) Rank(ctx context.Context, target SearchTarget, releases []core.Release) ([]core.Release, error) {
	return f(ctx, target, releases)
}

// DefaultRankCandidates filters out non-Usenet and password-flagged releases
// and sorts candidates stably by Score descending, Grabs descending, PubDate
// descending, then Size descending.
func DefaultRankCandidates(_ context.Context, _ SearchTarget, releases []core.Release) ([]core.Release, error) {
	out := make([]core.Release, 0, len(releases))
	for _, r := range releases {
		if r.Protocol != "" && r.Protocol != core.ProtocolUsenet {
			continue
		}
		if r.Password {
			continue
		}
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Score != b.Score {
			return a.Score > b.Score
		}
		if a.Grabs != b.Grabs {
			return a.Grabs > b.Grabs
		}
		if !a.PubDate.Equal(b.PubDate) {
			return a.PubDate.After(b.PubDate)
		}
		return a.Size > b.Size
	})
	return out, nil
}

// ReleaseBlocklist checks and records bad releases (backed by resolver_bad).
// *resolver.Service satisfies ReleaseBlocklist (and core.ReleaseBatchBlockChecker)
// directly.
type ReleaseBlocklist interface {
	ReleaseBlocked(ctx context.Context, releaseID string) (bool, error)
	MarkBad(ctx context.Context, releaseID string, reason string) error
}

// ReleaseValidator validates a raw .nzb document. *Validator satisfies this
// interface directly.
type ReleaseValidator interface {
	Validate(ctx context.Context, nzbData []byte) (Verdict, error)
}

// NZBStore persists validated .nzb payloads and returns the blob key stored in
// validated_releases.nzb_blob_key.
type NZBStore interface {
	PutNZB(ctx context.Context, releaseID string, nzbData []byte) (string, error)
}

// BlobCacheNZBStore stores validated .nzb files in a *blobcache.Namespace.
type BlobCacheNZBStore struct {
	ns *blobcache.Namespace
}

// NewBlobCacheNZBStore wraps a blobcache namespace as an NZBStore.
func NewBlobCacheNZBStore(ns *blobcache.Namespace) (*BlobCacheNZBStore, error) {
	if ns == nil {
		return nil, errors.New("aiolib: blobcache namespace required")
	}
	return &BlobCacheNZBStore{ns: ns}, nil
}

// PutNZB writes nzbData into the namespace and returns its content-addressed
// blob reference ("blob:<sha256>").
func (s *BlobCacheNZBStore) PutNZB(ctx context.Context, releaseID string, nzbData []byte) (string, error) {
	if len(nzbData) == 0 {
		return "", errors.New("aiolib: empty nzb payload")
	}
	key := ""
	if releaseID != "" {
		key = "nzb/" + releaseID
	}
	ref, err := s.ns.Put(ctx, key, bytes.NewReader(nzbData), int64(len(nzbData)))
	if err != nil {
		return "", err
	}
	return ref.String(), nil
}

// DurableNZBStore stores validated .nzb files in a *blobcache.DurableStore
// outside the LRU eviction cache.
type DurableNZBStore struct {
	store     *blobcache.DurableStore
	namespace string
}

// NewDurableNZBStore wraps a blobcache DurableStore as an NZBStore.
// namespace defaults to "aio_library" when empty.
func NewDurableNZBStore(store *blobcache.DurableStore, namespace string) (*DurableNZBStore, error) {
	if store == nil {
		return nil, errors.New("aiolib: durable blob store required")
	}
	if strings.TrimSpace(namespace) == "" {
		namespace = "aio_library"
	}
	return &DurableNZBStore{store: store, namespace: namespace}, nil
}

// PutNZB stages and promotes nzbData to durable storage and returns its
// "durable:<sha256>" reference.
func (s *DurableNZBStore) PutNZB(ctx context.Context, releaseID string, nzbData []byte) (string, error) {
	if len(nzbData) == 0 {
		return "", errors.New("aiolib: empty nzb payload")
	}
	up, err := s.store.BeginUpload(s.namespace, int64(len(nzbData)))
	if err != nil {
		return "", err
	}
	defer up.Close()
	name := "release.nzb"
	if releaseID != "" {
		name = releaseID + ".nzb"
	}
	staged, _, err := up.Stage(ctx, name, "application/x-nzb", bytes.NewReader(nzbData))
	if err != nil {
		return "", err
	}
	ref, err := s.store.Promote(s.namespace, staged)
	if err != nil {
		return "", err
	}
	return ref.String(), nil
}

// JobOutcome classifies the result of one QueueWorker job execution.
type JobOutcome string

const (
	OutcomeValidated JobOutcome = "validated"
	OutcomeDeferred  JobOutcome = "deferred"
	OutcomeRetried   JobOutcome = "retried"
	OutcomeFailed    JobOutcome = "failed"
)

// JobResult describes the outcome of processing one validation_queue job.
type JobResult struct {
	Job                      QueueItem
	Outcome                  JobOutcome
	Release                  *ValidatedRelease
	Verdict                  *Verdict
	CandidatesTried          int
	CandidatesSkippedBlocked int
	NotBefore                int64
	Reason                   string
}

// IndexerBudgetStatus summarizes today's API budget usage for one indexer.
// DailyCap == 0 means unlimited (uncapped).
type IndexerBudgetStatus struct {
	Indexer             string
	DayUTC              string
	DailyCap            int
	BackgroundLimit     int
	BackgroundCalls     int
	InteractiveCalls    int
	BackgroundRemaining int
	InteractiveReserve  float64
}

// QueueWorkerDeps groups the dependencies of QueueWorker.
type QueueWorkerDeps struct {
	Store          *Store
	Indexers       IndexerProvider
	Validator      ReleaseValidator
	NZBStore       NZBStore
	Prober         ReleaseProber              // optional; fetches head/tail & container probe before marking ready
	Blocklist      ReleaseBlocklist           // optional; recommended in production (*resolver.Service)
	Ranker         CandidateRanker            // optional; defaults to DefaultRankCandidates
	Targets        TargetResolver             // optional; defaults to Monitor-based target resolution
	Connections    ConnectionCapacityProvider // optional; dynamically scales worker concurrency (*usenet.Fetcher)
	PlaybackActive func() bool                // optional; throttles concurrency while live playback is active
	OnValidated    func(ctx context.Context, rel ValidatedRelease)
}

// QueueWorkerOptions configures QueueWorker. Zero values take sensible defaults.
type QueueWorkerOptions struct {
	// Concurrency sets an explicit search-stage worker count (jobs that
	// search indexers and download NZBs). When <= 0 it is
	// SearchStageFactor times the Usenet validation pool size.
	Concurrency int
	// ValidationConcurrency sets an explicit Usenet validation pool size
	// (Validate + Probe). When <= 0 it is derived from idle Usenet capacity
	// across tiers (ValidationConnections, else PrefetchConnections, else
	// MaxConnections) / ConnectionsPerWorker, falling back to 1.
	ValidationConcurrency int
	// PlaybackConcurrency caps each stage while live playback is active.
	// When <= 0 each stage scales to max(1, limit/4); playback itself is
	// protected at the Usenet layer (prefetch priority, reserved live slot
	// and immediate pare-back).
	PlaybackConcurrency int
	// ConnectionsPerWorker is the NNTP connection budget assumed per parallel
	// worker when sizing dynamically. Defaults to DefaultConnectionsPerWorker (4).
	ConnectionsPerWorker int
	// MaxConcurrency caps the effective worker concurrency.
	// Defaults to DefaultMaxQueueConcurrency (24). When unset, the dynamic
	// Usenet validation stage is also capped at DefaultMaxValidationConcurrency.
	MaxConcurrency int
	// HostBusyDeferDelay is how long a job is deferred, without consuming an
	// attempt, when an indexer host limiter is busy. Defaults to
	// DefaultHostBusyDeferDelay (15s).
	HostBusyDeferDelay time.Duration
	// PacedRetryWindow is how long a job keeps waiting for an indexer's
	// request pacing (its configured requests per minute) to free a turn
	// before it is deferred as host busy. Defaults to
	// DefaultPacedRetryWindow (30s); negative disables the wait.
	PacedRetryWindow time.Duration
	// defaultValidationCap is set when MaxConcurrency was defaulted.
	defaultValidationCap bool
	// InteractiveReserve is the fraction (0, 1] of each indexer's daily API
	// limit reserved strictly for interactive / play-time searches.
	// Defaults to DefaultInteractiveReserve (0.20).
	InteractiveReserve float64
	// DefaultDailyCap is used when an indexer reports DailyCap() <= 0.
	// Defaults to DefaultIndexerDailyCap (0 = unlimited).
	DefaultDailyCap int
	// MaxCandidates caps how many ranked candidates are fetched and validated
	// per job. Defaults to DefaultMaxCandidates (5).
	MaxCandidates int
	// MaxAttempts caps transient error retries before a job becomes failed.
	// Defaults to DefaultMaxAttempts (3).
	MaxAttempts int
	// PollInterval is how often Run polls for queued jobs when idle.
	// Defaults to DefaultPollInterval (5s).
	PollInterval time.Duration
	// RetryDelay is the backoff applied on transient job errors.
	// Defaults to DefaultRetryDelay (5m).
	RetryDelay time.Duration
	// BudgetDeferDelay overrides how long a job is deferred when indexer
	// background budgets are exhausted. Zero defers until next UTC midnight.
	BudgetDeferDelay time.Duration
	// StaleTimeout controls startup recovery of stale running jobs. Zero uses
	// DefaultStaleTimeout (15m); negative disables startup recovery.
	StaleTimeout time.Duration
	// InitialRecheckInterval sets next_check_at for newly validated releases.
	// Defaults to DefaultInitialRecheckInterval (24h).
	InitialRecheckInterval time.Duration
	// CandidateTimeout bounds one candidate's Usenet stage (Validate plus
	// Probe) so a stalled connection cannot hold a validation slot forever.
	// Defaults to DefaultCandidateTimeout (5m).
	CandidateTimeout time.Duration
	// CandidateHistoryTTL is how long the ranked candidates of an indexer
	// search stay usable for retries and replacements of the same slot.
	// Defaults to DefaultCandidateHistoryTTL (14 days).
	CandidateHistoryTTL time.Duration
	// Now overrides the clock. Nil inherits deps.Store's clock (or time.Now).
	Now func() time.Time
	// Logger overrides the logger. Nil uses slog.Default().
	Logger *slog.Logger
}

// DefaultCandidateTimeout is the default QueueWorkerOptions.CandidateTimeout.
const DefaultCandidateTimeout = 5 * time.Minute

// QueueWorker processes validation_queue jobs in priority order while
// enforcing per-indexer daily API budgets and interactive quota reservation.
type QueueWorker struct {
	store          *Store
	indexers       IndexerProvider
	validator      ReleaseValidator
	nzbStore       NZBStore
	prober         ReleaseProber
	blocklist      ReleaseBlocklist
	ranker         CandidateRanker
	targets        TargetResolver
	connections    ConnectionCapacityProvider
	prefetchConns  PrefetchCapacityProvider
	validConns     ValidationCapacityProvider
	validation     *stagePool
	jobsInFlight   atomic.Int64
	playbackActive func() bool
	onValidated    func(ctx context.Context, rel ValidatedRelease)
	opts           QueueWorkerOptions
	log            *slog.Logger
	wakeCh         chan struct{}
	budgetWarnMu   sync.Mutex
	budgetWarnLast map[string]time.Time
}

// NewQueueWorker validates dependencies and constructs a QueueWorker.
func NewQueueWorker(deps QueueWorkerDeps, opts QueueWorkerOptions) (*QueueWorker, error) {
	if deps.Store == nil {
		return nil, errors.New("aiolib: store required")
	}
	if deps.Indexers == nil {
		return nil, errors.New("aiolib: indexer provider required")
	}
	if deps.Validator == nil {
		return nil, errors.New("aiolib: release validator required")
	}
	if deps.NZBStore == nil {
		return nil, errors.New("aiolib: nzb store required")
	}
	if opts.ConnectionsPerWorker <= 0 {
		opts.ConnectionsPerWorker = DefaultConnectionsPerWorker
	}
	if opts.MaxConcurrency <= 0 {
		opts.MaxConcurrency = DefaultMaxQueueConcurrency
		opts.defaultValidationCap = true
	}
	if opts.HostBusyDeferDelay <= 0 {
		opts.HostBusyDeferDelay = DefaultHostBusyDeferDelay
	}
	if opts.PacedRetryWindow == 0 {
		opts.PacedRetryWindow = DefaultPacedRetryWindow
	}
	if opts.InteractiveReserve <= 0 {
		opts.InteractiveReserve = DefaultInteractiveReserve
	}
	if opts.InteractiveReserve > 1 {
		opts.InteractiveReserve = 1
	}
	if opts.DefaultDailyCap <= 0 {
		opts.DefaultDailyCap = DefaultIndexerDailyCap
	}
	if opts.MaxCandidates <= 0 {
		opts.MaxCandidates = DefaultMaxCandidates
	}
	if opts.MaxAttempts <= 0 {
		opts.MaxAttempts = DefaultMaxAttempts
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultPollInterval
	}
	if opts.RetryDelay <= 0 {
		opts.RetryDelay = DefaultRetryDelay
	}
	if opts.StaleTimeout == 0 {
		opts.StaleTimeout = DefaultStaleTimeout
	}
	if opts.InitialRecheckInterval <= 0 {
		opts.InitialRecheckInterval = DefaultInitialRecheckInterval
	}
	if opts.CandidateTimeout <= 0 {
		opts.CandidateTimeout = DefaultCandidateTimeout
	}
	if opts.CandidateHistoryTTL <= 0 {
		opts.CandidateHistoryTTL = DefaultCandidateHistoryTTL
	}
	if opts.Now == nil {
		if deps.Store.now != nil {
			opts.Now = deps.Store.now
		} else {
			opts.Now = time.Now
		}
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	ranker := deps.Ranker
	if ranker == nil {
		ranker = CandidateRankerFunc(DefaultRankCandidates)
	}
	conns := deps.Connections
	var (
		prefetchConns PrefetchCapacityProvider
		validConns    ValidationCapacityProvider
	)
	if conns != nil {
		if pp, ok := conns.(PrefetchCapacityProvider); ok {
			prefetchConns = pp
		}
		if vp, ok := conns.(ValidationCapacityProvider); ok {
			validConns = vp
		}
	} else {
		if v, ok := deps.Validator.(*Validator); ok {
			if v.hasPrefetchCapacity() {
				prefetchConns = v
			}
			if v.hasValidationCapacity() {
				validConns = v
			}
		} else {
			if pp, ok := deps.Validator.(PrefetchCapacityProvider); ok {
				prefetchConns = pp
			}
			if vp, ok := deps.Validator.(ValidationCapacityProvider); ok {
				validConns = vp
			}
		}
		if cp, ok := deps.Validator.(ConnectionCapacityProvider); ok {
			conns = cp
		}
	}
	w := &QueueWorker{
		store:          deps.Store,
		indexers:       deps.Indexers,
		validator:      deps.Validator,
		nzbStore:       deps.NZBStore,
		prober:         deps.Prober,
		blocklist:      deps.Blocklist,
		ranker:         ranker,
		targets:        deps.Targets,
		connections:    conns,
		prefetchConns:  prefetchConns,
		validConns:     validConns,
		playbackActive: deps.PlaybackActive,
		onValidated:    deps.OnValidated,
		opts:           opts,
		log:            log,
		wakeCh:         make(chan struct{}, 1),
		budgetWarnLast: make(map[string]time.Time),
	}
	w.validation = newStagePool(w.ValidationConcurrency)
	return w, nil
}

// SearchStageFactor is how many search-stage workers run per Usenet
// validation slot when Concurrency is not set: enough to keep the
// validation pool fed while indexer searches and NZB downloads are slow,
// and a bound on how many downloaded NZBs wait for a slot.
const SearchStageFactor = 2

// usenetWorkerCapacity sizes the Usenet validation stage from idle
// capacity across tiers (ValidationConnections), falling back to the
// top-tier prefetch budget and then total MaxConnections (whichever the
// provider implements first), divided by
// ConnectionsPerWorker and clamped to [1, MaxConcurrency]. It does not read
// the momentary playback pare-back; playback scaling is applied separately.
func (w *QueueWorker) usenetWorkerCapacity() int {
	// A capacity provider reporting 0 (no usable primary pool) clamps to 1
	// rather than falling through to a broader, oversubscribing figure.
	conns := 0
	switch {
	case w.validConns != nil:
		conns = w.validConns.ValidationConnections()
	case w.prefetchConns != nil:
		conns = w.prefetchConns.PrefetchConnections()
	case w.connections != nil:
		conns = w.connections.MaxConnections()
	}
	n := min(max(1, conns/w.opts.ConnectionsPerWorker), w.opts.MaxConcurrency)
	if w.opts.defaultValidationCap {
		n = min(n, DefaultMaxValidationConcurrency)
	}
	return n
}

// playbackScaled reduces limit while live playback is active: to
// PlaybackConcurrency when set, else max(1, limit/4).
func (w *QueueWorker) playbackScaled(limit int) int {
	if w.playbackActive == nil || !w.playbackActive() {
		return limit
	}
	if w.opts.PlaybackConcurrency > 0 {
		return min(limit, w.opts.PlaybackConcurrency)
	}
	return max(1, limit/4)
}

// TargetConcurrency returns the current desired number of jobs in flight
// (search, NZB download and Usenet validation stages together): explicit
// Concurrency, else SearchStageFactor times the Usenet validation pool,
// clamped to MaxConcurrency and scaled down (not to 1) during playback.
func (w *QueueWorker) TargetConcurrency() int {
	limit := w.opts.Concurrency
	if limit <= 0 {
		limit = w.usenetWorkerCapacity() * SearchStageFactor
	}
	limit = min(max(1, limit), w.opts.MaxConcurrency)
	return w.playbackScaled(limit)
}

// ValidationConcurrency returns the current Usenet validation pool size
// (Validate + Probe in flight): explicit ValidationConcurrency, else idle
// Usenet capacity / ConnectionsPerWorker, scaled down during playback.
func (w *QueueWorker) ValidationConcurrency() int {
	limit := w.opts.ValidationConcurrency
	if limit <= 0 {
		limit = w.usenetWorkerCapacity()
	}
	limit = min(max(1, limit), w.opts.MaxConcurrency)
	return w.playbackScaled(limit)
}

// QueueStageStats is a snapshot of jobs per pipeline stage.
type QueueStageStats struct {
	InFlight              int // jobs claimed and running
	Searching             int // jobs in search / NZB download (not waiting or validating)
	AwaitingValidation    int // jobs holding an NZB, queued for a Usenet slot
	Validating            int // jobs in Usenet Validate + Probe
	TargetConcurrency     int
	ValidationConcurrency int
}

// StageStats reports the current pipeline stage occupancy.
func (w *QueueWorker) StageStats() QueueStageStats {
	inUse, waiting := w.validation.stats()
	total := int(w.jobsInFlight.Load())
	return QueueStageStats{
		InFlight:              total,
		Searching:             max(0, total-inUse-waiting),
		AwaitingValidation:    waiting,
		Validating:            inUse,
		TargetConcurrency:     w.TargetConcurrency(),
		ValidationConcurrency: w.ValidationConcurrency(),
	}
}

// Wake nudges a running QueueWorker loop to check for queued jobs immediately.
func (w *QueueWorker) Wake() {
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

// ReleaseBudgetDeferred clears not_before and last_error on queued jobs
// previously deferred due to indexer background budget exhaustion and wakes the
// worker if any jobs were released.
func (w *QueueWorker) ReleaseBudgetDeferred(ctx context.Context) (int64, error) {
	n, err := w.store.ReleaseBudgetDeferred(ctx)
	if err == nil && n > 0 {
		w.Wake()
	}
	return n, err
}

// BackgroundLimitFor returns the background daily call allowance for an
// indexer with dailyCap under this worker's InteractiveReserve.
func (w *QueueWorker) BackgroundLimitFor(dailyCap int) int {
	return BackgroundLimit(w.effectiveCap(dailyCap), w.opts.InteractiveReserve)
}

func (w *QueueWorker) effectiveCap(dailyCap int) int {
	if dailyCap > 0 {
		return dailyCap
	}
	return w.opts.DefaultDailyCap
}

// BudgetStatus reports today's budget usage and remaining background allowance
// for every currently enabled indexer.
func (w *QueueWorker) BudgetStatus(ctx context.Context) ([]IndexerBudgetStatus, error) {
	indexers := w.indexers.Indexers()
	out := make([]IndexerBudgetStatus, 0, len(indexers))
	for _, idx := range indexers {
		name := idx.Name()
		u, err := w.store.BudgetFor(ctx, name)
		if err != nil {
			return nil, err
		}
		capVal := w.effectiveCap(idx.DailyCap())
		var bgLimit, bgRemaining int
		if capVal > 0 {
			bgLimit = BackgroundLimit(capVal, w.opts.InteractiveReserve)
			remByShare := max(0, bgLimit-u.BackgroundCalls)
			remByTotal := max(0, capVal-u.BackgroundCalls-u.InteractiveCalls)
			bgRemaining = min(remByShare, remByTotal)
		}
		out = append(out, IndexerBudgetStatus{
			Indexer:             name,
			DayUTC:              u.DayUTC,
			DailyCap:            capVal,
			BackgroundLimit:     bgLimit,
			BackgroundCalls:     u.BackgroundCalls,
			InteractiveCalls:    u.InteractiveCalls,
			BackgroundRemaining: bgRemaining,
			InteractiveReserve:  w.opts.InteractiveReserve,
		})
	}
	return out, nil
}

// recoverBacklogOnStartup self-heals jobs stranded by earlier releases: it
// requeues jobs that failed with core.ErrForegroundOnly, and releases
// budget-deferred jobs when an enabled indexer can take them now.
func (w *QueueWorker) recoverBacklogOnStartup(ctx context.Context) {
	// History older than the TTL is never read again.
	if _, err := w.store.PruneCandidateHistory(ctx, w.opts.Now().Add(-w.opts.CandidateHistoryTTL).Unix()); err != nil {
		w.log.Warn("aiolib: prune candidate history failed", "err", err)
	}
	if n, err := w.store.RequeueForegroundOnlyFailed(ctx); err != nil {
		w.log.Warn("aiolib: requeue foreground-only failures failed", "err", err)
	} else if n > 0 {
		w.log.Info("aiolib: requeued validation jobs failed by foreground-only refusal", "count", n)
	}
	if n, err := w.store.RequeueHostBusyFailed(ctx); err != nil {
		w.log.Warn("aiolib: requeue host-busy and timeout failures failed", "err", err)
	} else if n > 0 {
		w.log.Info("aiolib: requeued validation jobs failed by indexer host busy or candidate timeout", "count", n)
	}
	if !w.anyIndexerHasBackgroundBudget(ctx) {
		return
	}
	if n, err := w.store.ReleaseBudgetDeferred(ctx); err != nil {
		w.log.Warn("aiolib: release budget-deferred jobs failed", "err", err)
	} else if n > 0 {
		w.log.Info("aiolib: released budget-deferred validation jobs", "count", n)
	}
}

// anyIndexerHasBackgroundBudget reports whether an enabled indexer is
// unlimited, optional, or has background allowance left today.
func (w *QueueWorker) anyIndexerHasBackgroundBudget(ctx context.Context) bool {
	for _, idx := range w.indexers.Indexers() {
		if indexerOptional(idx) {
			return true
		}
		if u, ok := idx.(unlimitedIndexer); ok && u.UnlimitedDaily() {
			return true
		}
		capVal := w.effectiveCap(idx.DailyCap())
		if capVal <= 0 {
			return true
		}
		u, err := w.store.BudgetFor(ctx, idx.Name())
		if err != nil {
			continue
		}
		remByShare := BackgroundLimit(capVal, w.opts.InteractiveReserve) - u.BackgroundCalls
		remByTotal := capVal - u.BackgroundCalls - u.InteractiveCalls
		if remByShare > 0 && remByTotal > 0 {
			return true
		}
	}
	return false
}

// Run loops claiming and executing queued validation jobs in parallel (up to
// TargetConcurrency) until ctx is cancelled. On startup, if StaleTimeout > 0,
// it returns stale running jobs back to queued.
func (w *QueueWorker) Run(ctx context.Context) error {
	if w.opts.StaleTimeout > 0 {
		cutoff := w.opts.Now().Add(-w.opts.StaleTimeout).Unix()
		if n, err := w.store.RequeueStale(ctx, cutoff); err != nil {
			w.log.Warn("aiolib: requeue stale jobs failed", "err", err)
		} else if n > 0 {
			w.log.Info("aiolib: requeued stale validation jobs", "count", n)
		}
	}
	w.recoverBacklogOnStartup(ctx)
	defer w.registerGauges()()

	timer := time.NewTimer(w.opts.PollInterval)
	defer timer.Stop()

	summaryTicker := time.NewTicker(time.Minute)
	defer summaryTicker.Stop()

	doneCh := make(chan struct{}, w.opts.MaxConcurrency)
	var (
		wg        sync.WaitGroup
		inFlight  int
		processed atomic.Int64
		succeeded atomic.Int64
		failed    atomic.Int64
	)
	defer wg.Wait()

	logSummary := func() {
		p := processed.Swap(0)
		if p == 0 {
			return
		}
		s := succeeded.Swap(0)
		f := failed.Swap(0)
		st := w.StageStats()
		depth := -1
		if queued, err := w.store.ListQueue(ctx, QueueQueued); err == nil {
			depth = len(queued)
		}
		w.log.Info("aiolib: validation queue summary",
			"processed", p,
			"succeeded", s,
			"failed", f,
			"queue_depth", depth,
			"in_flight", inFlight,
			"target_concurrency", w.TargetConcurrency(),
			"validation_concurrency", w.ValidationConcurrency(),
			"awaiting_validation", st.AwaitingValidation,
			"validating", st.Validating,
		)
	}

	drainDone := func() {
		for {
			select {
			case <-doneCh:
				inFlight--
			default:
				return
			}
		}
	}

	for {
		drainDone()
		if err := ctx.Err(); err != nil {
			return err
		}

		limit := w.TargetConcurrency()
		queueEmpty := false
		for inFlight < limit {
			if err := ctx.Err(); err != nil {
				return err
			}
			job, err := w.store.ClaimNextPrioritized(ctx)
			if errors.Is(err, ErrNotFound) {
				queueEmpty = true
				break
			}
			if err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				w.log.Warn("aiolib: claim validation job error", "err", err)
				queueEmpty = true
				break
			}
			inFlight++
			w.log.Debug("aiolib: validation job claimed",
				"job_id", job.ID,
				"catalog_key", job.CatalogKey,
				"reason", job.Reason,
				"in_flight", inFlight,
				"target_concurrency", limit,
			)
			wg.Add(1)
			go func(j QueueItem) {
				defer wg.Done()
				defer func() { doneCh <- struct{}{} }()
				start := w.opts.Now()
				res, perr := w.processJob(ctx, j)
				dur := w.opts.Now().Sub(start)
				processed.Add(1)
				if perr == nil && res.Outcome == OutcomeValidated {
					succeeded.Add(1)
				} else {
					failed.Add(1)
				}
				w.log.Debug("aiolib: validation job completed",
					"job_id", j.ID,
					"catalog_key", j.CatalogKey,
					"reason", j.Reason,
					"outcome", res.Outcome,
					"failure_reason", res.Reason,
					"candidates_tried", res.CandidatesTried,
					"candidates_skipped_blocked", res.CandidatesSkippedBlocked,
					"duration", dur,
				)
				if perr != nil && ctx.Err() == nil {
					w.log.Warn("aiolib: queue job execution error", "job_id", j.ID, "err", perr)
				}
			}(job)
			drainDone()
			limit = w.TargetConcurrency()
		}

		select {
		case <-summaryTicker.C:
			logSummary()
		default:
		}

		if inFlight >= limit && !queueEmpty {
			// Backpressure: at target concurrency; wait for a worker to finish
			// or for a wake/poll signal in case available capacity increased.
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(w.opts.PollInterval)
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-doneCh:
				inFlight--
			case <-w.wakeCh:
			case <-timer.C:
			}
			continue
		}

		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(w.opts.PollInterval)
		if inFlight > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-doneCh:
				inFlight--
			case <-w.wakeCh:
			case <-timer.C:
			}
		} else {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-w.wakeCh:
			case <-timer.C:
			}
		}
	}
}

// RunOnce claims at most one highest-priority runnable job and executes it.
// worked is false when no runnable job is queued.
func (w *QueueWorker) RunOnce(ctx context.Context) (res JobResult, worked bool, err error) {
	if err := ctx.Err(); err != nil {
		return JobResult{}, false, err
	}
	job, err := w.store.ClaimNextPrioritized(ctx)
	if errors.Is(err, ErrNotFound) {
		return JobResult{}, false, nil
	}
	if err != nil {
		return JobResult{}, false, err
	}
	res, err = w.processJob(ctx, job)
	return res, true, err
}

func (w *QueueWorker) processJob(ctx context.Context, job QueueItem) (JobResult, error) {
	ctx, span := startJobSpan(ctx, job)
	res, err := w.runJob(ctx, job)
	finishJobSpan(span, res, err)
	return res, err
}

func (w *QueueWorker) runJob(ctx context.Context, job QueueItem) (JobResult, error) {
	w.jobsInFlight.Add(1)
	defer w.jobsInFlight.Add(-1)
	res := JobResult{Job: job}

	target, terminalErr, err := w.resolveTarget(ctx, job)
	if err != nil {
		if ctx.Err() != nil {
			w.deferShutdown(job.ID)
			return res, ctx.Err()
		}
		if terminalErr {
			return w.failPermanent(ctx, res, err.Error())
		}
		return w.failTransient(ctx, res, err.Error())
	}

	indexers := w.indexers.Indexers()
	if len(indexers) == 0 {
		return w.failPermanent(ctx, res, "no indexers configured")
	}

	// Search each enabled indexer whose background daily budget allows a call.
	w.log.Debug("aiolib: validation candidate search started",
		"job_id", job.ID,
		"catalog_key", job.CatalogKey,
		"season", job.Season,
		"episode", job.Episode,
		"media_type", target.Request.Type,
		"indexers", len(indexers),
	)
	idxByName := make(map[string]BudgetedIndexer, len(indexers))
	for _, idx := range indexers {
		idxByName[idx.Name()] = idx
	}

	// Runner-ups from the last search come first: a retry or a decay
	// replacement often needs only the next candidate, not another search.
	// Manual jobs always search fresh.
	if job.Reason != ReasonManual {
		hres, handled, herr := w.tryCandidateHistory(ctx, job, target, idxByName, res)
		if handled {
			return hres, herr
		}
	}

	var (
		rawReleases       []core.Release
		budgetExhaustions []budgetExhaustion
		searchedCount     int // indexers searched without hitting their budget
		lastSearchErr     error
		hostBusy          bool // an indexer search was refused by its host limiter
	)
	// Search every indexer concurrently. Results land in per-indexer slots
	// and merge in configured indexer order, so ranking stays deterministic.
	searchCtx := queueIndexerContext(ctx)
	outcomes := make([]indexerSearchOutcome, len(indexers))
	var swg sync.WaitGroup
	for i, idx := range indexers {
		swg.Add(1)
		go func(i int, idx BudgetedIndexer) {
			defer swg.Done()
			outcomes[i] = w.searchIndexer(searchCtx, job, idx, target.Request)
		}(i, idx)
	}
	swg.Wait()
	classify := func() {
		rawReleases, budgetExhaustions, searchedCount, lastSearchErr, hostBusy = nil, nil, 0, nil, false
		for _, o := range outcomes {
			switch {
			case o.budgetSource != "":
				budgetExhaustions = addBudgetExhaustion(budgetExhaustions, o.name, o.budgetSource, o.optional)
			case o.err != nil:
				searchedCount++
				lastSearchErr = o.err
				if errors.Is(o.err, core.ErrIndexerHostBusy) {
					hostBusy = true
				}
			default:
				searchedCount++
				rawReleases = append(rawReleases, o.releases...)
			}
		}
	}
	retryUntil := time.Now().Add(w.opts.PacedRetryWindow)
	for {
		if err := ctx.Err(); err != nil {
			w.deferShutdown(job.ID)
			return res, err
		}
		for _, o := range outcomes {
			if o.reserveErr != nil {
				return w.failTransient(ctx, res, fmt.Sprintf("budget reserve %s: %v", o.name, o.reserveErr))
			}
		}
		classify()
		if len(rawReleases) > 0 || !hostBusy || shouldDeferForBudget(budgetExhaustions, searchedCount) {
			break
		}
		// Nothing found yet, and only an indexer's request pacing stood in
		// the way: wait for its next free turn here rather than putting the
		// job back and churning the queue.
		wait, busy := pacedRetry(outcomes)
		if len(busy) == 0 || time.Now().Add(wait).After(retryUntil) {
			break
		}
		if !sleepCtx(ctx, wait) {
			continue // shutdown: handled at the top of the loop
		}
		for _, i := range busy {
			swg.Add(1)
			go func(i int) {
				defer swg.Done()
				outcomes[i] = w.searchIndexer(searchCtx, job, indexers[i], target.Request)
			}(i)
		}
		swg.Wait()
	}

	if len(rawReleases) == 0 {
		if shouldDeferForBudget(budgetExhaustions, searchedCount) {
			return w.deferBudgetExhausted(ctx, res, "indexer background budget exhausted", budgetExhaustions)
		}
		if hostBusy {
			return w.deferHostBusy(ctx, res, lastSearchErr)
		}
		if lastSearchErr != nil {
			return w.failTransient(ctx, res, fmt.Sprintf("indexer search failed: %v", lastSearchErr))
		}
		return w.failPermanent(ctx, res, "no releases found")
	}

	merged := dedupeReleases(rawReleases)
	ranked, err := w.ranker.Rank(ctx, target, merged)
	if err != nil {
		if ctx.Err() != nil {
			w.deferShutdown(job.ID)
			return res, ctx.Err()
		}
		return w.failTransient(ctx, res, fmt.Sprintf("rank candidates: %v", err))
	}
	if len(ranked) == 0 {
		if shouldDeferForBudget(budgetExhaustions, searchedCount) {
			return w.deferBudgetExhausted(ctx, res, "no ranked candidates from budgeted indexers", budgetExhaustions)
		}
		return w.failPermanent(ctx, res, "no eligible candidates after ranking")
	}

	// Filter out releases already present in resolver_bad.
	candidates, skippedBlocked, err := w.filterBlocked(ctx, ranked)
	if err != nil {
		if ctx.Err() != nil {
			w.deferShutdown(job.ID)
			return res, ctx.Err()
		}
		return w.failTransient(ctx, res, fmt.Sprintf("blocklist lookup: %v", err))
	}
	res.CandidatesSkippedBlocked = skippedBlocked
	w.rememberCandidates(ctx, job, target, candidates)
	w.log.Debug("aiolib: validation candidates prepared",
		"job_id", job.ID,
		"raw", len(rawReleases),
		"deduped", len(merged),
		"ranked", len(ranked),
		"eligible", len(candidates),
		"skipped_blocked", skippedBlocked,
	)
	if len(candidates) == 0 {
		if shouldDeferForBudget(budgetExhaustions, searchedCount) {
			return w.deferBudgetExhausted(ctx, res, "all searchable candidates blocklisted; remaining indexers over budget", budgetExhaustions)
		}
		return w.failPermanent(ctx, res, "all ranked candidates are blocklisted")
	}

	// Try ranked candidates in order up to MaxCandidates.
	st := candidateRun{exhaustions: budgetExhaustions}
	res, err = w.tryCandidates(ctx, job, target, candidates, idxByName, res, &st)
	if err != nil || !st.ranOut {
		return res, err
	}
	return w.finishCandidates(ctx, res, st)
}

// candidateRun carries what tryCandidates learned when no candidate passed.
type candidateRun struct {
	// ranOut is set when every candidate was tried or skipped without a pass;
	// otherwise tryCandidates returned a final result.
	ranOut           bool
	tried            int
	budgetDeferred   bool
	optionalSkipped  bool // a candidate's only copies sit on over-budget optional indexers
	lastBadReason    string
	lastTransientErr error
	exhaustions      []budgetExhaustion
}

// retryable reports whether the run stopped for a reason a fresh indexer
// search cannot fix: a transient error or an exhausted budget.
func (st candidateRun) retryable() bool {
	mandatory, _ := splitExhaustions(st.exhaustions)
	return st.budgetDeferred || st.optionalSkipped || st.lastTransientErr != nil || len(mandatory) > 0
}

// tryCandidates fetches and validates candidates in rank order, up to
// MaxCandidates. It returns a final result when a candidate passes or the job
// must stop; otherwise it sets st.ranOut and the caller decides what is next.
func (w *QueueWorker) tryCandidates(ctx context.Context, job QueueItem, target SearchTarget, candidates []core.Release, idxByName map[string]BudgetedIndexer, res JobResult, st *candidateRun) (JobResult, error) {
	budgetExhaustions := st.exhaustions
	var (
		tried            int
		budgetDeferred   bool
		optionalSkipped  bool // a candidate's only copies sit on over-budget optional indexers
		lastBadReason    string
		lastTransientErr error
	)
	for _, cand := range candidates {
		if tried >= w.opts.MaxCandidates {
			break
		}
		if err := ctx.Err(); err != nil {
			w.deferShutdown(job.ID)
			return res, err
		}

		cand.ID = releaseIDFor(cand)
		cctx, cspan := startCandidateSpan(ctx, cand.Indexer, tried)
		fetchStart := w.opts.Now()
		nzbData, fetchedCopy, fetchState, fetchEx, ferr := w.fetchCandidateNZB(cctx, cand, idxByName)
		fetchDur := w.opts.Now().Sub(fetchStart)
		recordCandidateStage(stageFetch, fetchOutcomeLabel(fetchState), fetchDur)
		if fetchState != fetchOK {
			cspan.end("fetch_" + fetchOutcomeLabel(fetchState))
		}
		for _, ex := range fetchEx {
			budgetExhaustions = addBudgetExhaustion(budgetExhaustions, ex.Indexer, ex.Source, ex.Optional)
		}
		switch fetchState {
		case fetchBudgetExhausted:
			if mandatory, _ := splitExhaustions(fetchEx); len(mandatory) > 0 {
				budgetDeferred = true
			} else {
				optionalSkipped = true
			}
			w.log.Debug("aiolib: candidate skipped; nzb fetch budget exhausted",
				"job_id", job.ID,
				"release_id", cand.ID,
				"indexer", cand.Indexer,
			)
			continue
		case fetchCanceled:
			w.deferShutdown(job.ID)
			return res, ctx.Err()
		case fetchNotFound:
			tried++
			reason := fmt.Sprintf("nzb unavailable: %v", ferr)
			lastBadReason = reason
			w.log.Debug("aiolib: candidate rejected; nzb unavailable",
				"job_id", job.ID,
				"release_id", cand.ID,
				"indexer", cand.Indexer,
				"duration", fetchDur,
				"err", ferr,
			)
			w.markBad(ctx, cand.ID, reason)
			continue
		case fetchTransientError:
			tried++
			lastTransientErr = ferr
			w.log.Debug("aiolib: candidate nzb fetch failed",
				"job_id", job.ID,
				"release_id", cand.ID,
				"indexer", cand.Indexer,
				"duration", fetchDur,
				"err", ferr,
			)
			continue
		}
		w.log.Debug("aiolib: candidate nzb fetched",
			"job_id", job.ID,
			"release_id", cand.ID,
			"indexer", fetchedCopy.Indexer,
			"nzb_bytes", len(nzbData),
			"duration", fetchDur,
		)

		tried++
		verdict, probeRes, outcome, cerr := w.validateCandidate(cctx, job, cand, fetchedCopy, nzbData)
		cspan.end(candidateOutcomeLabel(outcome))
		switch outcome {
		case candidateCanceled:
			w.deferShutdown(job.ID)
			return res, cerr
		case candidateBad:
			lastBadReason = cerr.Error()
			w.markBad(ctx, cand.ID, lastBadReason)
			continue
		case candidateTransient:
			lastTransientErr = cerr
			continue
		}

		// Passed validation: persist .nzb and upsert ready row in validated_releases.
		storedID := releaseIDFor(fetchedCopy)
		blobKey, perr := w.nzbStore.PutNZB(ctx, storedID, nzbData)
		if perr != nil {
			if ctx.Err() != nil {
				w.deferShutdown(job.ID)
				return res, ctx.Err()
			}
			res.CandidatesTried = tried
			return w.failTransient(ctx, res, fmt.Sprintf("store nzb blob: %v", perr))
		}
		now := w.opts.Now()
		vrel := ValidatedRelease{
			CatalogKey:     job.CatalogKey,
			Season:         job.Season,
			Episode:        job.Episode,
			ReleaseID:      storedID,
			ReleaseTitle:   fetchedCopy.Name,
			Indexer:        fetchedCopy.Indexer,
			QualityProfile: target.QualityProfile,
			SizeBytes:      fetchedCopy.Size,
			NZBBlobKey:     blobKey,
			Status:         ReleaseReady,
			PAR2Repairable: verdict.Status == StatusRepairable,
			CheckedAt:      now.Unix(),
			NextCheckAt:    now.Add(w.opts.InitialRecheckInterval).Unix(),
			CheckStage:     0,
		}
		probeRes.ApplyTo(&vrel)
		stored, uerr := w.store.UpsertValidatedRelease(ctx, vrel)
		if uerr != nil {
			res.CandidatesTried = tried
			return w.failTransient(ctx, res, fmt.Sprintf("upsert validated release: %v", uerr))
		}
		if aerr := w.store.Ack(ctx, job.ID); aerr != nil {
			return res, aerr
		}
		if w.onValidated != nil {
			w.onValidated(ctx, stored)
		}
		res.Outcome = OutcomeValidated
		res.Release = &stored
		res.Verdict = &verdict
		res.CandidatesTried = tried
		return res, nil
	}
	st.ranOut = true
	st.tried = tried
	st.budgetDeferred = budgetDeferred
	st.optionalSkipped = optionalSkipped
	st.lastBadReason = lastBadReason
	st.lastTransientErr = lastTransientErr
	st.exhaustions = budgetExhaustions
	res.CandidatesTried = tried
	return res, nil
}

// rememberCandidates stores the ranked, unblocked candidates of a fresh search
// so later attempts for the slot can reuse the runner-ups. A write failure only
// costs a future search, so it is logged and otherwise ignored.
func (w *QueueWorker) rememberCandidates(ctx context.Context, job QueueItem, target SearchTarget, candidates []core.Release) {
	if len(candidates) > MaxStoredCandidates {
		candidates = candidates[:MaxStoredCandidates]
	}
	stored := make([]core.Release, len(candidates))
	for i, c := range candidates {
		c.ID = releaseIDFor(c)
		stored[i] = c
	}
	if err := w.store.PutCandidateHistory(ctx, job.CatalogKey, job.Season, job.Episode, target.QualityProfile, stored); err != nil && ctx.Err() == nil {
		w.log.Warn("aiolib: failed to store candidate history", "job_id", job.ID, "err", err)
	}
}

// tryCandidateHistory tries the stored runner-ups for the job's slot without
// searching any indexer. It reports handled when the job reached a final
// result: a candidate passed, or a transient error or budget limit means a
// search would not help. When the history is absent, expired, blocklisted or
// exhausted it reports not handled and the caller searches the indexers.
func (w *QueueWorker) tryCandidateHistory(ctx context.Context, job QueueItem, target SearchTarget, idxByName map[string]BudgetedIndexer, res JobResult) (JobResult, bool, error) {
	stored, searchedAt, err := w.store.GetCandidateHistory(ctx, job.CatalogKey, job.Season, job.Episode, target.QualityProfile)
	if err != nil {
		if !errors.Is(err, ErrNotFound) && ctx.Err() == nil {
			w.log.Warn("aiolib: candidate history lookup failed", "job_id", job.ID, "err", err)
		}
		return res, false, nil
	}
	if age := w.opts.Now().Sub(time.Unix(searchedAt, 0)); age > w.opts.CandidateHistoryTTL {
		return res, false, nil
	}
	candidates, skipped, err := w.filterBlocked(ctx, stored)
	if err != nil {
		// The live path reports blocklist failures; don't fail the job here.
		return res, false, nil
	}
	if len(candidates) == 0 {
		return res, false, nil
	}
	res.CandidatesSkippedBlocked = skipped
	w.log.Debug("aiolib: trying stored candidates before searching",
		"job_id", job.ID,
		"stored", len(stored),
		"eligible", len(candidates),
	)
	st := candidateRun{}
	out, err := w.tryCandidates(ctx, job, target, candidates, idxByName, res, &st)
	if err != nil || !st.ranOut {
		return out, true, err
	}
	if st.retryable() {
		out, err = w.finishCandidates(ctx, out, st)
		return out, true, err
	}
	return res, false, nil
}

// finishCandidates turns a candidate run that found nothing into the job's
// final deferral or failure.
func (w *QueueWorker) finishCandidates(ctx context.Context, res JobResult, st candidateRun) (JobResult, error) {
	tried, budgetDeferred, optionalSkipped := st.tried, st.budgetDeferred, st.optionalSkipped
	lastBadReason, lastTransientErr, budgetExhaustions := st.lastBadReason, st.lastTransientErr, st.exhaustions
	res.CandidatesTried = tried
	mandatoryExhausted, _ := splitExhaustions(budgetExhaustions)
	if budgetDeferred || (len(mandatoryExhausted) > 0 && tried == 0) {
		return w.deferBudgetExhausted(ctx, res, "indexer background budget exhausted", budgetExhaustions)
	}
	if lastTransientErr != nil {
		if errors.Is(lastTransientErr, core.ErrIndexerHostBusy) {
			return w.deferHostBusy(ctx, res, lastTransientErr)
		}
		return w.failTransient(ctx, res, lastTransientErr.Error())
	}
	if len(mandatoryExhausted) > 0 {
		return w.deferBudgetExhausted(ctx, res, "candidates from available indexers failed; remaining indexers over budget", budgetExhaustions)
	}
	if optionalSkipped && lastBadReason == "" {
		// Only optional indexers could have served the NZB: retry on the
		// normal schedule rather than waiting for the next UTC day.
		return w.failTransient(ctx, res, formatBudgetDeferReason("optional indexer budget exhausted", budgetExhaustions))
	}
	reason := "candidates exhausted"
	if lastBadReason != "" {
		reason = fmt.Sprintf("candidates exhausted (last: %s)", lastBadReason)
	}
	return w.failPermanent(ctx, res, reason)
}

type fetchOutcome int

const (
	fetchOK fetchOutcome = iota
	fetchBudgetExhausted
	fetchNotFound
	fetchTransientError
	fetchCanceled
)

// fetchCandidateNZB tries to reserve background budget and download the .nzb
// for cand, falling back to any alternate indexer copies merged in
// cand.Fallbacks if the primary indexer has exhausted its budget or is absent.
func (w *QueueWorker) fetchCandidateNZB(ctx context.Context, cand core.Release, idxByName map[string]BudgetedIndexer) ([]byte, core.Release, fetchOutcome, []budgetExhaustion, error) {
	copies := make([]core.Release, 0, 1+len(cand.Fallbacks))
	copies = append(copies, cand)
	copies = append(copies, cand.Fallbacks...)

	var (
		exhaustions []budgetExhaustion
		anyNotFound bool
		lastErr     error
	)
	for _, rel := range copies {
		idx, ok := idxByName[rel.Indexer]
		if !ok {
			continue
		}
		optional := indexerOptional(idx)
		// The owner enabled this queue, so its NZB downloads are not
		// speculative grabs that a background context must refuse.
		fctx := core.WithSpeculativeGrabs(queueIndexerContext(ctx))
		var charge *callCharger
		if indexerChargesOnAdmission(idx) {
			charge = w.newCallCharger(idx)
			fctx = core.WithCallCharge(fctx, charge.charge)
		} else {
			allowed, berr := w.reserveBackground(ctx, idx)
			if berr != nil {
				lastErr = berr
				continue
			}
			if !allowed {
				exhaustions = addBudgetExhaustion(exhaustions, idx.Name(), budgetSourceAIOLibCap, optional)
				continue
			}
		}
		data, err := w.fetchPaced(fctx, idx, rel)
		if berr := charge.storeErr(); berr != nil {
			lastErr = berr
			continue
		}
		if err == nil {
			return data, rel, fetchOK, exhaustions, nil
		}
		if ctx.Err() != nil {
			return nil, rel, fetchCanceled, exhaustions, ctx.Err()
		}
		if errors.Is(err, core.ErrBudgetExhausted) {
			exhaustions = addBudgetExhaustion(exhaustions, idx.Name(), classifyBudgetSource(err), optional)
			continue
		}
		if errors.Is(err, core.ErrNotFound) {
			anyNotFound = true
			lastErr = err
			continue
		}
		lastErr = err
	}
	if len(exhaustions) > 0 {
		return nil, cand, fetchBudgetExhausted, exhaustions, core.ErrBudgetExhausted
	}
	if anyNotFound {
		return nil, cand, fetchNotFound, nil, lastErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("aiolib: indexer %q not available", cand.Indexer)
	}
	return nil, cand, fetchTransientError, nil, lastErr
}

func (w *QueueWorker) resolveTarget(ctx context.Context, job QueueItem) (target SearchTarget, terminal bool, err error) {
	var monPtr *Monitor
	mon, merr := w.store.GetMonitor(ctx, job.CatalogKey)
	switch {
	case merr == nil:
		monPtr = &mon
	case errors.Is(merr, ErrNotFound):
	default:
		return SearchTarget{}, false, merr
	}

	if w.targets != nil {
		t, err := w.targets.ResolveTarget(ctx, job, monPtr)
		if err != nil {
			return SearchTarget{}, errors.Is(err, ErrNotFound) || errors.Is(err, core.ErrNotFound), err
		}
		if t.QualityProfile == "" && monPtr != nil {
			t.QualityProfile = monPtr.QualityProfile
		}
		return t, false, nil
	}
	if monPtr == nil {
		return SearchTarget{}, true, fmt.Errorf("monitor %d: %w", job.CatalogKey, ErrNotFound)
	}
	req := core.SearchRequest{
		Type:    core.TypeMovie,
		IDs:     core.IDs{TMDB: monPtr.TMDBID, TVDB: monPtr.TVDBID},
		Season:  job.Season,
		Episode: job.Episode,
	}
	if monPtr.MediaType == MediaShow || job.Season > 0 || job.Episode > 0 {
		req.Type = core.TypeEpisode
	}
	return SearchTarget{
		Request:        req,
		QualityProfile: monPtr.QualityProfile,
	}, false, nil
}

func (w *QueueWorker) filterBlocked(ctx context.Context, ranked []core.Release) ([]core.Release, int, error) {
	if w.blocklist == nil {
		return ranked, 0, nil
	}
	ids := make([]string, 0, len(ranked))
	for _, r := range ranked {
		if id := releaseIDFor(r); id != "" {
			ids = append(ids, id)
		}
	}
	var blocked map[string]bool
	if batch, ok := w.blocklist.(core.ReleaseBatchBlockChecker); ok {
		var err error
		blocked, err = batch.ReleasesBlocked(ctx, ids)
		if err != nil {
			return nil, 0, err
		}
	} else {
		blocked = make(map[string]bool, len(ids))
		for _, id := range ids {
			if _, seen := blocked[id]; seen {
				continue
			}
			isBad, err := w.blocklist.ReleaseBlocked(ctx, id)
			if err != nil {
				return nil, 0, err
			}
			blocked[id] = isBad
		}
	}
	out := make([]core.Release, 0, len(ranked))
	skipped := 0
	for _, r := range ranked {
		if blocked[releaseIDFor(r)] {
			skipped++
			continue
		}
		out = append(out, r)
	}
	return out, skipped, nil
}

func (w *QueueWorker) markBad(ctx context.Context, releaseID, reason string) {
	if w.blocklist == nil || releaseID == "" {
		return
	}
	if err := w.blocklist.MarkBad(ctx, releaseID, reason); err != nil {
		w.log.Warn("aiolib: failed to mark bad release", "release_id", releaseID, "reason", reason, "err", err)
	}
}

const (
	budgetSourceAIOLibCap        = "aiolib daily cap"
	budgetSourceSpeculativeShare = "newznab speculative_share (discovery share)"
	budgetSourceNewznabPaused    = "newznab paused"
	budgetSourceNewznabDailyCap  = "newznab daily limit"

	defaultBudgetWarnInterval = 5 * time.Minute
)

type budgetExhaustion struct {
	Indexer  string
	Source   string
	Optional bool // the indexer is optional; it never defers a job by itself
}

// errAIOLibCap is the refusal the queue's call charge returns when aiolib's
// own daily cap for an indexer is spent.
var errAIOLibCap = fmt.Errorf("%s: %w", budgetSourceAIOLibCap, core.ErrBudgetExhausted)

// splitExhaustions separates mandatory from optional budget exhaustions.
func splitExhaustions(list []budgetExhaustion) (mandatory, optional []budgetExhaustion) {
	for _, ex := range list {
		if ex.Optional {
			optional = append(optional, ex)
		} else {
			mandatory = append(mandatory, ex)
		}
	}
	return mandatory, optional
}

// shouldDeferForBudget decides whether a job with no usable release waits for
// budget: when a mandatory indexer was over budget, or when nothing could be
// searched at all and an optional indexer was over budget.
func shouldDeferForBudget(exhaustions []budgetExhaustion, searched int) bool {
	mandatory, optional := splitExhaustions(exhaustions)
	return len(mandatory) > 0 || (searched == 0 && len(optional) > 0)
}

func classifyBudgetSource(err error) string {
	switch {
	case errors.Is(err, errAIOLibCap):
		return budgetSourceAIOLibCap
	case errors.Is(err, newznab.ErrSpeculativeShare):
		return budgetSourceSpeculativeShare
	case errors.Is(err, newznab.ErrIndexerPaused):
		return budgetSourceNewznabPaused
	default:
		return budgetSourceNewznabDailyCap
	}
}

func addBudgetExhaustion(list []budgetExhaustion, indexer, source string, optional bool) []budgetExhaustion {
	for _, ex := range list {
		if ex.Indexer == indexer && ex.Source == source {
			return list
		}
	}
	return append(list, budgetExhaustion{Indexer: indexer, Source: source, Optional: optional})
}

func formatBudgetDeferReason(baseReason string, exhaustions []budgetExhaustion) string {
	if len(exhaustions) == 0 {
		return baseReason
	}
	parts := make([]string, 0, len(exhaustions))
	for _, ex := range exhaustions {
		if ex.Indexer != "" {
			parts = append(parts, fmt.Sprintf("%s: %s", ex.Indexer, ex.Source))
		} else {
			parts = append(parts, ex.Source)
		}
	}
	return fmt.Sprintf("%s (%s)", baseReason, strings.Join(parts, ", "))
}

func (w *QueueWorker) shouldWarnBudget(indexer, source string, now time.Time) bool {
	key := indexer + "\x00" + source
	w.budgetWarnMu.Lock()
	defer w.budgetWarnMu.Unlock()
	if last, ok := w.budgetWarnLast[key]; ok && now.Sub(last) < defaultBudgetWarnInterval {
		return false
	}
	w.budgetWarnLast[key] = now
	return true
}

func (w *QueueWorker) deferBudgetExhausted(ctx context.Context, res JobResult, baseReason string, exhaustions []budgetExhaustion) (JobResult, error) {
	now := w.opts.Now()
	notBefore := w.budgetDeferUntil().Unix()
	reason := formatBudgetDeferReason(baseReason, exhaustions)
	if err := w.store.Defer(ctx, res.Job.ID, reason, notBefore); err != nil {
		return res, err
	}
	res.Outcome = OutcomeDeferred
	res.NotBefore = notBefore
	res.Reason = reason
	if len(exhaustions) == 0 {
		if w.shouldWarnBudget("", baseReason, now) {
			w.log.Warn("aiolib: indexer background budget exhausted; deferring validation job",
				"job_id", res.Job.ID,
				"catalog_key", res.Job.CatalogKey,
				"reason", reason,
				"not_before", notBefore,
			)
		}
	} else {
		for _, ex := range exhaustions {
			if w.shouldWarnBudget(ex.Indexer, ex.Source, now) {
				w.log.Warn("aiolib: indexer background budget exhausted; deferring validation job",
					"job_id", res.Job.ID,
					"catalog_key", res.Job.CatalogKey,
					"indexer", ex.Indexer,
					"budget_source", ex.Source,
					"not_before", notBefore,
				)
			}
		}
	}
	w.log.Debug("aiolib: validation job deferred",
		"job_id", res.Job.ID,
		"catalog_key", res.Job.CatalogKey,
		"reason", reason,
		"not_before", notBefore,
	)
	return res, nil
}

func (w *QueueWorker) deferShutdown(jobID int64) {
	// Best-effort return to queue on context cancellation.
	dctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = w.store.Defer(dctx, jobID, "", 0)
}

func (w *QueueWorker) failPermanent(ctx context.Context, res JobResult, reason string) (JobResult, error) {
	// job.Attempts is at least 1 after ClaimNextPrioritized, so maxAttempts=1
	// transitions running -> failed immediately.
	if err := w.store.Fail(ctx, res.Job.ID, humanizeQueueError(reason), 0, 1); err != nil {
		return res, err
	}
	res.Outcome = OutcomeFailed
	res.Reason = reason
	w.log.Debug("aiolib: validation job failed permanently",
		"job_id", res.Job.ID,
		"catalog_key", res.Job.CatalogKey,
		"reason", reason,
	)
	return res, nil
}

func (w *QueueWorker) failTransient(ctx context.Context, res JobResult, reason string) (JobResult, error) {
	retryAt := w.opts.Now().Add(w.opts.RetryDelay).Unix()
	if err := w.store.Fail(ctx, res.Job.ID, humanizeQueueError(reason), retryAt, w.opts.MaxAttempts); err != nil {
		return res, err
	}
	if res.Job.Attempts >= w.opts.MaxAttempts {
		res.Outcome = OutcomeFailed
	} else {
		res.Outcome = OutcomeRetried
		res.NotBefore = retryAt
	}
	res.Reason = reason
	w.log.Debug("aiolib: validation job failed transiently",
		"job_id", res.Job.ID,
		"catalog_key", res.Job.CatalogKey,
		"attempts", res.Job.Attempts,
		"max_attempts", w.opts.MaxAttempts,
		"outcome", res.Outcome,
		"not_before", res.NotBefore,
		"reason", reason,
	)
	return res, nil
}

// deferHostBusy returns a job to the queue shortly, without consuming an
// attempt, because an indexer's host limiter refused the call.
func (w *QueueWorker) deferHostBusy(ctx context.Context, res JobResult, cause error) (JobResult, error) {
	notBefore := w.opts.Now().Add(w.opts.HostBusyDeferDelay).Unix()
	reason := humanizeQueueError(cause.Error())
	if err := w.store.Defer(ctx, res.Job.ID, reason, notBefore); err != nil {
		return res, err
	}
	res.Outcome = OutcomeDeferred
	res.NotBefore = notBefore
	res.Reason = reason
	w.log.Debug("aiolib: indexer host busy; deferring validation job",
		"job_id", res.Job.ID,
		"catalog_key", res.Job.CatalogKey,
		"not_before", notBefore,
		"err", cause,
	)
	return res, nil
}

// humanizeQueueError turns a technical job failure into the short English
// message stored in validation_queue.last_error. The full error stays in the
// logs. Budget deferral reasons pass through unchanged so
// Store.ReleaseBudgetDeferred still matches them.
func humanizeQueueError(raw string) string {
	l := strings.ToLower(raw)
	has := func(subs ...string) bool {
		for _, sub := range subs {
			if strings.Contains(l, sub) {
				return true
			}
		}
		return false
	}
	switch {
	case has("budget exhausted", "budgeted indexers", "over budget"):
		return raw
	case has("indexer host busy"):
		return "Waiting for indexer (host busy)"
	case has("candidate validation timed out"):
		const marker = "timed out after "
		if i := strings.Index(l, marker); i >= 0 {
			rest := raw[i+len(marker):]
			if j := strings.IndexAny(rest, ":, "); j >= 0 {
				rest = rest[:j]
			}
			if d, err := time.ParseDuration(rest); err == nil {
				return "Usenet check timed out after " + formatShortDuration(d) + " (provider slow or busy)"
			}
		}
		return "Usenet check timed out (provider slow or busy)"
	case has("430 no such article", "article missing", "missing articles"):
		return "Release incomplete on Usenet (missing articles)"
	case has("native container probe failed", "probe failed", "invalid nzb"):
		return "Release failed media check (corrupt or unsupported)"
	case has("no releases found"):
		return "No releases found on indexers"
	case has("no eligible candidates after ranking"):
		return "No releases matched quality profile"
	case has("all ranked candidates are blocklisted"):
		return "All matching releases are blocklisted"
	}
	return raw
}

// formatShortDuration renders d without zero tails: 5m0s becomes 5m.
func formatShortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func (w *QueueWorker) budgetDeferUntil() time.Time {
	now := w.opts.Now()
	if w.opts.BudgetDeferDelay > 0 {
		return now.Add(w.opts.BudgetDeferDelay)
	}
	return nextUTCMidnight(now)
}

func nextUTCMidnight(now time.Time) time.Time {
	u := now.UTC()
	return time.Date(u.Year(), u.Month(), u.Day()+1, 0, 0, 0, 0, time.UTC)
}

func releaseIDFor(r core.Release) string {
	if r.ID != "" {
		return r.ID
	}
	sum := sha256.Sum256([]byte(r.Indexer + "\x00" + r.GUID + "\x00" + r.Name))
	return hex.EncodeToString(sum[:16])
}

func dedupeReleases(releases []core.Release) []core.Release {
	seen := make(map[string]int, len(releases))
	out := make([]core.Release, 0, len(releases))
	for _, r := range releases {
		key := releaseDedupeKey(r)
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

func releaseDedupeKey(r core.Release) string {
	name := strings.ToLower(strings.TrimSpace(r.Name))
	if name == "" {
		return "id|" + releaseIDFor(r)
	}
	if r.Size > 0 {
		return fmt.Sprintf("%s|%d", name, r.Size)
	}
	return name
}

// pacedRetry returns the indexers whose search was refused by request
// pacing with a retry hint, and the shortest hint. A host-busy refusal
// without a hint (the host limiter) leaves busy empty: the job is deferred
// as before.
func pacedRetry(outcomes []indexerSearchOutcome) (wait time.Duration, busy []int) {
	for i, o := range outcomes {
		if o.err == nil || !errors.Is(o.err, core.ErrIndexerHostBusy) {
			continue
		}
		hint, ok := newznab.PacedRetryAfter(o.err)
		if !ok {
			return 0, nil
		}
		if len(busy) == 0 || hint < wait {
			wait = hint
		}
		busy = append(busy, i)
	}
	return wait, busy
}

// sleepCtx waits for d or until ctx ends, reporting whether d passed.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// fetchPaced downloads rel from idx, waiting out request pacing refusals
// (each carries a hint for the next free turn) for up to
// PacedRetryWindow before giving up with the last refusal.
func (w *QueueWorker) fetchPaced(ctx context.Context, idx BudgetedIndexer, rel core.Release) ([]byte, error) {
	until := time.Now().Add(w.opts.PacedRetryWindow)
	for {
		data, err := idx.FetchNZB(ctx, rel)
		hint, paced := newznab.PacedRetryAfter(err)
		if !paced || time.Now().Add(hint).After(until) || !sleepCtx(ctx, hint) {
			return data, err
		}
	}
}

// queueIndexerContext tags the validation queue's indexer searches and NZB
// downloads as background analysis work, so newznab counts them as
// background (backgroundSearch): they take background host slots, leaving
// the last per-host slot to interactive and playback searches, and respect
// the 80% background / 20% playback reserve without being capped by
// newznab's 10% warmupShare discovery ceiling.
func queueIndexerContext(ctx context.Context) context.Context {
	return core.WithBackgroundAnalysis(ctx)
}

// indexerSearchOutcome is one indexer's share of a job's candidate search.
type indexerSearchOutcome struct {
	name         string
	optional     bool
	releases     []core.Release
	budgetSource string // non-empty when the indexer's budget is exhausted
	reserveErr   error  // budget store failure; fails the job transiently
	err          error  // search failure
}

// reserveBackground reserves one background call for idx under the aiolib
// daily cap. An indexer whose owner removed the local daily limit records
// usage but is never refused.
func (w *QueueWorker) reserveBackground(ctx context.Context, idx BudgetedIndexer) (bool, error) {
	capVal := w.effectiveCap(idx.DailyCap())
	if u, ok := idx.(unlimitedIndexer); ok && u.UnlimitedDaily() {
		capVal = 0
	}
	return w.store.TryReserveBackgroundCapped(ctx, idx.Name(), capVal, w.opts.InteractiveReserve)
}

// callCharger charges one indexer's background budget for each uncached call
// its client admits. A refusal surfaces as core.ErrBudgetExhausted from the
// call; a store failure is kept for the caller to fail the job.
type callCharger struct {
	w   *QueueWorker
	idx BudgetedIndexer
	mu  sync.Mutex
	err error
}

func (w *QueueWorker) newCallCharger(idx BudgetedIndexer) *callCharger {
	return &callCharger{w: w, idx: idx}
}

func (c *callCharger) charge(ctx context.Context, _, _ string) error {
	ok, err := c.w.reserveBackground(ctx, c.idx)
	if err != nil {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		return err
	}
	if !ok {
		return errAIOLibCap
	}
	return nil
}

// storeErr returns the budget store failure seen by charge, if any. A nil
// receiver (an indexer charged before the call) has none.
func (c *callCharger) storeErr() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// searchIndexer reserves one background call on idx and runs the search.
func (w *QueueWorker) searchIndexer(ctx context.Context, job QueueItem, idx BudgetedIndexer, req core.SearchRequest) (out indexerSearchOutcome) {
	ctx, span := startSearchSpan(ctx, idx.Name())
	defer func() { finishSearchSpan(span, out) }()
	return w.searchIndexerSpan(ctx, job, idx, req)
}

func (w *QueueWorker) searchIndexerSpan(ctx context.Context, job QueueItem, idx BudgetedIndexer, req core.SearchRequest) indexerSearchOutcome {
	name := idx.Name()
	out := indexerSearchOutcome{name: name, optional: indexerOptional(idx)}
	if err := ctx.Err(); err != nil {
		out.err = err
		return out
	}
	var charge *callCharger
	if indexerChargesOnAdmission(idx) {
		// Charged when the client admits an uncached call, not here.
		charge = w.newCallCharger(idx)
		ctx = core.WithCallCharge(ctx, charge.charge)
	} else {
		ok, berr := w.reserveBackground(ctx, idx)
		if berr != nil {
			if ctx.Err() != nil {
				out.err = ctx.Err()
				return out
			}
			out.reserveErr = berr
			return out
		}
		if !ok {
			out.budgetSource = budgetSourceAIOLibCap
			w.log.Debug("aiolib: indexer background budget exhausted", "job_id", job.ID, "indexer", name, "budget_source", budgetSourceAIOLibCap)
			return out
		}
	}
	searchStart := w.opts.Now()
	rels, serr := idx.Search(ctx, req)
	searchDur := w.opts.Now().Sub(searchStart)
	if berr := charge.storeErr(); berr != nil {
		if ctx.Err() != nil {
			out.err = ctx.Err()
			return out
		}
		out.reserveErr = berr
		return out
	}
	if serr != nil {
		if errors.Is(serr, core.ErrBudgetExhausted) && ctx.Err() == nil {
			out.budgetSource = classifyBudgetSource(serr)
			w.log.Debug("aiolib: indexer background budget exhausted", "job_id", job.ID, "indexer", name, "budget_source", out.budgetSource, "duration", searchDur)
			return out
		}
		if ctx.Err() == nil {
			w.log.Debug("aiolib: indexer search failed", "job_id", job.ID, "indexer", name, "duration", searchDur, "err", serr)
		}
		out.err = serr
		return out
	}
	w.log.Debug("aiolib: indexer search completed",
		"job_id", job.ID,
		"indexer", name,
		"results", len(rels),
		"duration", searchDur,
	)
	out.releases = make([]core.Release, 0, len(rels))
	for _, r := range rels {
		if r.Indexer == "" {
			r.Indexer = name
		}
		r.ID = releaseIDFor(r)
		out.releases = append(out.releases, r)
	}
	return out
}

type candidateOutcome int

const (
	candidatePassed candidateOutcome = iota
	candidateBad
	candidateTransient
	candidateCanceled
)

// validateCandidate runs the Usenet stage (Validate, then the optional
// Probe) for one downloaded NZB inside a slot of the dedicated validation
// pool. Jobs still searching or downloading NZBs never hold a slot, so slow
// indexers do not idle Usenet capacity; jobs holding an NZB wait here.
func (w *QueueWorker) validateCandidate(ctx context.Context, job QueueItem, cand, fetchedCopy core.Release, nzbData []byte) (Verdict, ProbeResult, candidateOutcome, error) {
	waitStart := w.opts.Now()
	release, err := w.validation.acquire(ctx)
	if err != nil {
		recordCandidateStage(stageSlotWait, candCanceled, w.opts.Now().Sub(waitStart))
		return Verdict{}, ProbeResult{}, candidateCanceled, err
	}
	recordCandidateStage(stageSlotWait, candOK, w.opts.Now().Sub(waitStart))
	defer release()

	candCtx, cancel := context.WithTimeout(ctx, w.opts.CandidateTimeout)
	defer cancel()

	valStart := w.opts.Now()
	verdict, verr := w.validator.Validate(candCtx, nzbData)
	valDur := w.opts.Now().Sub(valStart)
	recordCandidateStage(stageValidate, validateOutcomeLabel(ctx, candCtx, verdict, verr), valDur)
	if ctx.Err() != nil {
		return verdict, ProbeResult{}, candidateCanceled, ctx.Err()
	}
	if candCtx.Err() != nil {
		return verdict, ProbeResult{}, candidateTransient, candidateTimeoutErr(w.opts.CandidateTimeout, verr)
	}
	if verr != nil {
		if errors.Is(verr, nzb.ErrInvalid) {
			reason := fmt.Sprintf("invalid nzb: %v", verr)
			w.log.Debug("aiolib: candidate rejected; invalid nzb",
				"job_id", job.ID,
				"release_id", cand.ID,
				"duration", valDur,
				"err", verr,
			)
			return verdict, ProbeResult{}, candidateBad, errors.New(reason)
		}
		w.log.Debug("aiolib: candidate validation transient error",
			"job_id", job.ID,
			"release_id", cand.ID,
			"duration", valDur,
			"err", verr,
		)
		return verdict, ProbeResult{}, candidateTransient, verr
	}
	if !verdict.Playable() {
		reason := strings.TrimSpace(verdict.Reason)
		if reason == "" {
			reason = string(verdict.Status)
		}
		w.log.Debug("aiolib: candidate rejected; validation unplayable",
			"job_id", job.ID,
			"release_id", cand.ID,
			"status", verdict.Status,
			"reason", reason,
			"total_articles", verdict.TotalArticles,
			"missing_articles", verdict.MissingArticles,
			"missing_blocks", verdict.MissingBlocks,
			"recovery_blocks", verdict.RecoveryBlocks,
			"duration", valDur,
		)
		return verdict, ProbeResult{}, candidateBad, errors.New(reason)
	}
	w.log.Debug("aiolib: candidate validation passed",
		"job_id", job.ID,
		"release_id", cand.ID,
		"status", verdict.Status,
		"total_articles", verdict.TotalArticles,
		"missing_articles", verdict.MissingArticles,
		"missing_blocks", verdict.MissingBlocks,
		"recovery_blocks", verdict.RecoveryBlocks,
		"duration", valDur,
	)

	// Optional head/tail container probe before persisting ready row.
	var probeRes ProbeResult
	if w.prober != nil {
		probeStart := w.opts.Now()
		pr, perr := w.prober.Probe(candCtx, fetchedCopy, nzbData, verdict)
		probeDur := w.opts.Now().Sub(probeStart)
		recordCandidateStage(stageProbe, probeOutcomeLabel(ctx, candCtx, perr), probeDur)
		if ctx.Err() != nil {
			return verdict, ProbeResult{}, candidateCanceled, ctx.Err()
		}
		if candCtx.Err() != nil {
			return verdict, ProbeResult{}, candidateTransient, candidateTimeoutErr(w.opts.CandidateTimeout, perr)
		}
		if perr != nil {
			if errors.Is(perr, ErrProbeRejected) || IsProbeRejection(perr) {
				reason := perr.Error()
				w.log.Debug("aiolib: candidate rejected; probe failed",
					"job_id", job.ID,
					"release_id", cand.ID,
					"duration", probeDur,
					"err", perr,
				)
				return verdict, ProbeResult{}, candidateBad, errors.New(reason)
			}
			w.log.Debug("aiolib: candidate probe transient error",
				"job_id", job.ID,
				"release_id", cand.ID,
				"duration", probeDur,
				"err", perr,
			)
			return verdict, ProbeResult{}, candidateTransient, perr
		}
		probeRes = pr
		w.log.Debug("aiolib: candidate probe passed",
			"job_id", job.ID,
			"release_id", cand.ID,
			"head_bytes", probeRes.HeadBytes,
			"tail_bytes", probeRes.TailBytes,
			"duration", probeDur,
		)
	}

	return verdict, probeRes, candidatePassed, nil
}

// candidateTimeoutErr describes a candidate whose Usenet stage hit its
// per-candidate deadline; cause is whatever the stalled call returned.
func candidateTimeoutErr(d time.Duration, cause error) error {
	if cause == nil || errors.Is(cause, context.DeadlineExceeded) {
		return fmt.Errorf("candidate validation timed out after %s: %w", d, context.DeadlineExceeded)
	}
	return fmt.Errorf("candidate validation timed out after %s: %w", d, cause)
}
