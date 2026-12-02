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
	DefaultMaxQueueConcurrency = 128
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
	now := s.unix()
	joins, sortDateExpr := queueOrderClauses(s.hasCatalogTitles(ctx))
	query := `SELECT vq.id, COALESCE(lm.media_type, '') FROM validation_queue vq
LEFT JOIN library_monitors lm ON lm.catalog_key = vq.catalog_key
` + joins + `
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
CASE WHEN ` + sortDateExpr + `<>0 THEN 0 ELSE 1 END ASC,
` + sortDateExpr + ` DESC,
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
	// Concurrency sets an explicit parallel worker count. When <= 0,
	// concurrency is dynamically derived from available NNTP connections
	// (Connections.MaxConnections() / ConnectionsPerWorker), falling back to 1.
	Concurrency int
	// ConnectionsPerWorker is the NNTP connection budget assumed per parallel
	// worker when sizing dynamically. Defaults to DefaultConnectionsPerWorker (4).
	ConnectionsPerWorker int
	// MaxConcurrency caps the effective worker concurrency.
	// Defaults to DefaultMaxQueueConcurrency (128).
	MaxConcurrency int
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
	// Now overrides the clock. Nil inherits deps.Store's clock (or time.Now).
	Now func() time.Time
	// Logger overrides the logger. Nil uses slog.Default().
	Logger *slog.Logger
}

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
	var prefetchConns PrefetchCapacityProvider
	if conns != nil {
		if pp, ok := conns.(PrefetchCapacityProvider); ok {
			prefetchConns = pp
		}
	} else {
		if v, ok := deps.Validator.(*Validator); ok {
			if v.hasPrefetchCapacity() {
				prefetchConns = v
			}
		} else if pp, ok := deps.Validator.(PrefetchCapacityProvider); ok {
			prefetchConns = pp
		}
		if cp, ok := deps.Validator.(ConnectionCapacityProvider); ok {
			conns = cp
		}
	}
	return &QueueWorker{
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
		playbackActive: deps.PlaybackActive,
		onValidated:    deps.OnValidated,
		opts:           opts,
		log:            log,
		wakeCh:         make(chan struct{}, 1),
		budgetWarnLast: make(map[string]time.Time),
	}, nil
}

// TargetConcurrency returns the current desired number of parallel validation
// workers based on explicit configuration, primary-tier NNTP prefetch
// capacity (or total MaxConnections when PrefetchCapacityProvider is not
// implemented), and whether live playback is active.
func (w *QueueWorker) TargetConcurrency() int {
	limit := 1
	if w.opts.Concurrency > 0 {
		limit = w.opts.Concurrency
	} else if w.prefetchConns != nil {
		if conns := w.prefetchConns.PrefetchConnections(); conns > 0 {
			limit = conns / w.opts.ConnectionsPerWorker
		}
	} else if w.connections != nil {
		if conns := w.connections.MaxConnections(); conns > 0 {
			limit = conns / w.opts.ConnectionsPerWorker
		}
	}
	if limit < 1 {
		limit = 1
	}
	if limit > w.opts.MaxConcurrency {
		limit = w.opts.MaxConcurrency
	}
	if w.playbackActive != nil && w.playbackActive() {
		return 1
	}
	return limit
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
	var (
		rawReleases       []core.Release
		budgetExhaustions []budgetExhaustion
		lastSearchErr     error
	)
	for _, idx := range indexers {
		if err := ctx.Err(); err != nil {
			w.deferShutdown(job.ID)
			return res, err
		}
		name := idx.Name()
		idxByName[name] = idx
		capVal := w.effectiveCap(idx.DailyCap())
		ok, berr := w.store.TryReserveBackgroundCapped(ctx, name, capVal, w.opts.InteractiveReserve)
		if berr != nil {
			return w.failTransient(ctx, res, fmt.Sprintf("budget reserve %s: %v", name, berr))
		}
		if !ok {
			budgetExhaustions = addBudgetExhaustion(budgetExhaustions, name, budgetSourceAIOLibCap)
			w.log.Debug("aiolib: indexer background budget exhausted", "job_id", job.ID, "indexer", name, "budget_source", budgetSourceAIOLibCap)
			continue
		}
		searchStart := w.opts.Now()
		rels, serr := idx.Search(ctx, target.Request)
		searchDur := w.opts.Now().Sub(searchStart)
		if serr != nil {
			if ctx.Err() != nil {
				w.deferShutdown(job.ID)
				return res, ctx.Err()
			}
			if errors.Is(serr, core.ErrBudgetExhausted) {
				src := classifyBudgetSource(serr)
				budgetExhaustions = addBudgetExhaustion(budgetExhaustions, name, src)
				w.log.Debug("aiolib: indexer background budget exhausted", "job_id", job.ID, "indexer", name, "budget_source", src, "duration", searchDur)
				continue
			}
			w.log.Debug("aiolib: indexer search failed", "job_id", job.ID, "indexer", name, "duration", searchDur, "err", serr)
			lastSearchErr = serr
			continue
		}
		w.log.Debug("aiolib: indexer search completed",
			"job_id", job.ID,
			"indexer", name,
			"results", len(rels),
			"duration", searchDur,
		)
		for _, r := range rels {
			if r.Indexer == "" {
				r.Indexer = name
			}
			r.ID = releaseIDFor(r)
			rawReleases = append(rawReleases, r)
		}
	}

	if len(rawReleases) == 0 {
		if len(budgetExhaustions) > 0 {
			return w.deferBudgetExhausted(ctx, res, "indexer background budget exhausted", budgetExhaustions)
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
		if len(budgetExhaustions) > 0 {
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
	w.log.Debug("aiolib: validation candidates prepared",
		"job_id", job.ID,
		"raw", len(rawReleases),
		"deduped", len(merged),
		"ranked", len(ranked),
		"eligible", len(candidates),
		"skipped_blocked", skippedBlocked,
	)
	if len(candidates) == 0 {
		if len(budgetExhaustions) > 0 {
			return w.deferBudgetExhausted(ctx, res, "all searchable candidates blocklisted; remaining indexers over budget", budgetExhaustions)
		}
		return w.failPermanent(ctx, res, "all ranked candidates are blocklisted")
	}

	// Try ranked candidates in order up to MaxCandidates.
	var (
		tried            int
		budgetDeferred   bool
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
		fetchStart := w.opts.Now()
		nzbData, fetchedCopy, fetchState, fetchEx, ferr := w.fetchCandidateNZB(ctx, cand, idxByName)
		fetchDur := w.opts.Now().Sub(fetchStart)
		for _, ex := range fetchEx {
			budgetExhaustions = addBudgetExhaustion(budgetExhaustions, ex.Indexer, ex.Source)
		}
		switch fetchState {
		case fetchBudgetExhausted:
			budgetDeferred = true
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
		valStart := w.opts.Now()
		verdict, verr := w.validator.Validate(ctx, nzbData)
		valDur := w.opts.Now().Sub(valStart)
		if ctx.Err() != nil {
			w.deferShutdown(job.ID)
			return res, ctx.Err()
		}
		if verr != nil {
			if errors.Is(verr, nzb.ErrInvalid) {
				reason := fmt.Sprintf("invalid nzb: %v", verr)
				lastBadReason = reason
				w.log.Debug("aiolib: candidate rejected; invalid nzb",
					"job_id", job.ID,
					"release_id", cand.ID,
					"duration", valDur,
					"err", verr,
				)
				w.markBad(ctx, cand.ID, reason)
				continue
			}
			w.log.Debug("aiolib: candidate validation transient error",
				"job_id", job.ID,
				"release_id", cand.ID,
				"duration", valDur,
				"err", verr,
			)
			lastTransientErr = verr
			continue
		}
		if !verdict.Playable() {
			reason := strings.TrimSpace(verdict.Reason)
			if reason == "" {
				reason = string(verdict.Status)
			}
			lastBadReason = reason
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
			w.markBad(ctx, cand.ID, reason)
			continue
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
			pr, perr := w.prober.Probe(ctx, fetchedCopy, nzbData, verdict)
			probeDur := w.opts.Now().Sub(probeStart)
			if ctx.Err() != nil {
				w.deferShutdown(job.ID)
				return res, ctx.Err()
			}
			if perr != nil {
				if errors.Is(perr, ErrProbeRejected) || IsProbeRejection(perr) {
					reason := perr.Error()
					lastBadReason = reason
					w.log.Debug("aiolib: candidate rejected; probe failed",
						"job_id", job.ID,
						"release_id", cand.ID,
						"duration", probeDur,
						"err", perr,
					)
					w.markBad(ctx, cand.ID, reason)
					continue
				}
				w.log.Debug("aiolib: candidate probe transient error",
					"job_id", job.ID,
					"release_id", cand.ID,
					"duration", probeDur,
					"err", perr,
				)
				lastTransientErr = perr
				continue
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

	res.CandidatesTried = tried
	if budgetDeferred || (len(budgetExhaustions) > 0 && tried == 0) {
		return w.deferBudgetExhausted(ctx, res, "indexer background budget exhausted", budgetExhaustions)
	}
	if lastTransientErr != nil {
		return w.failTransient(ctx, res, lastTransientErr.Error())
	}
	if len(budgetExhaustions) > 0 {
		return w.deferBudgetExhausted(ctx, res, "candidates from available indexers failed; remaining indexers over budget", budgetExhaustions)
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
		capVal := w.effectiveCap(idx.DailyCap())
		allowed, berr := w.store.TryReserveBackgroundCapped(ctx, idx.Name(), capVal, w.opts.InteractiveReserve)
		if berr != nil {
			lastErr = berr
			continue
		}
		if !allowed {
			exhaustions = addBudgetExhaustion(exhaustions, idx.Name(), budgetSourceAIOLibCap)
			continue
		}
		data, err := idx.FetchNZB(ctx, rel)
		if err == nil {
			return data, rel, fetchOK, exhaustions, nil
		}
		if ctx.Err() != nil {
			return nil, rel, fetchCanceled, exhaustions, ctx.Err()
		}
		if errors.Is(err, core.ErrBudgetExhausted) {
			exhaustions = addBudgetExhaustion(exhaustions, idx.Name(), classifyBudgetSource(err))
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
	Indexer string
	Source  string
}

func classifyBudgetSource(err error) string {
	switch {
	case errors.Is(err, newznab.ErrSpeculativeShare):
		return budgetSourceSpeculativeShare
	case errors.Is(err, newznab.ErrIndexerPaused):
		return budgetSourceNewznabPaused
	default:
		return budgetSourceNewznabDailyCap
	}
}

func addBudgetExhaustion(list []budgetExhaustion, indexer, source string) []budgetExhaustion {
	for _, ex := range list {
		if ex.Indexer == indexer && ex.Source == source {
			return list
		}
	}
	return append(list, budgetExhaustion{Indexer: indexer, Source: source})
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
	if err := w.store.Fail(ctx, res.Job.ID, reason, 0, 1); err != nil {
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
	if err := w.store.Fail(ctx, res.Job.ID, reason, retryAt, w.opts.MaxAttempts); err != nil {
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
