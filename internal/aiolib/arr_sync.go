package aiolib

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultArrSyncTick     = time.Minute
	defaultArrSyncInterval = time.Hour
)

// ArrSyncSourceConfig describes one resolved Sonarr or Radarr v3 sync source
// for the background scheduler. APIKey is never logged.
type ArrSyncSourceConfig struct {
	ID             string
	Type           string
	Name           string
	URL            string
	APIKey         string
	Enabled        bool
	Interval       time.Duration
	QualityProfile string
	QueueSearch    bool
}

// ArrSyncSourceStatus records the latest background sync outcome for a source.
type ArrSyncSourceStatus struct {
	ID                   string     `json:"id"`
	Type                 string     `json:"type"`
	LastSyncAt           *time.Time `json:"last_sync_at,omitempty"`
	LastSuccessAt        *time.Time `json:"last_success_at,omitempty"`
	LastError            string     `json:"last_error,omitempty"`
	LastFetched          int        `json:"last_fetched,omitempty"`
	LastImported         int        `json:"last_imported,omitempty"`
	LastCreated          int        `json:"last_created,omitempty"`
	LastUpdated          int        `json:"last_updated,omitempty"`
	LastEpisodesImported int        `json:"last_episodes_imported,omitempty"`
	LastQueued           int        `json:"last_queued,omitempty"`
}

// ArrSyncDeps holds dependencies for ArrSyncScheduler.
type ArrSyncDeps struct {
	Store       *Store
	Sources     func() []ArrSyncSourceConfig
	HTTPClient  *http.Client
	IDResolver  ArrIDResolver
	WakeWorker  func()
	OnSynced    func(ctx context.Context, src ArrSyncSourceConfig, res ArrImportResult)
	OnReconcile func(ctx context.Context, sources []ArrSyncSourceConfig)
}

// ArrSyncOptions tunes ArrSyncScheduler behavior.
type ArrSyncOptions struct {
	Now          func() time.Time
	TickInterval time.Duration
	Logger       *slog.Logger
}

// ArrSyncScheduler periodically syncs monitored titles from enabled Sonarr and
// Radarr v3 sources into Ether's AIO Library.
type ArrSyncScheduler struct {
	deps   ArrSyncDeps
	now    func() time.Time
	tick   time.Duration
	log    *slog.Logger
	wakeCh chan struct{}

	mu     sync.RWMutex
	status map[string]ArrSyncSourceStatus
}

// NewArrSyncScheduler constructs a background Sonarr/Radarr sync scheduler.
func NewArrSyncScheduler(deps ArrSyncDeps, opts ArrSyncOptions) (*ArrSyncScheduler, error) {
	if deps.Store == nil {
		return nil, errors.New("aiolib: arr sync scheduler requires store")
	}
	if deps.Sources == nil {
		return nil, errors.New("aiolib: arr sync scheduler requires sources provider")
	}
	now := opts.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	tick := opts.TickInterval
	if tick <= 0 {
		tick = defaultArrSyncTick
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	return &ArrSyncScheduler{
		deps:   deps,
		now:    now,
		tick:   tick,
		log:    log,
		wakeCh: make(chan struct{}, 1),
		status: make(map[string]ArrSyncSourceStatus),
	}, nil
}

// Wake requests an immediate due-check on the scheduler loop.
func (s *ArrSyncScheduler) Wake() {
	if s == nil {
		return
	}
	select {
	case s.wakeCh <- struct{}{}:
	default:
	}
}

// Run executes the periodic sync loop until ctx is canceled.
func (s *ArrSyncScheduler) Run(ctx context.Context) error {
	ticker := time.NewTicker(s.tick)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.wakeCh:
			s.SyncDue(ctx)
		case <-ticker.C:
			s.SyncDue(ctx)
		}
	}
}

// SyncDue inspects all configured sources and syncs those that are enabled and
// due according to their configured interval. Returns the number of sources
// attempted.
func (s *ArrSyncScheduler) SyncDue(ctx context.Context) int {
	sources := s.deps.Sources()
	if s.deps.OnReconcile != nil {
		s.deps.OnReconcile(ctx, sources)
	}
	if len(sources) == 0 {
		return 0
	}
	now := s.now().UTC()
	attempted := 0
	for _, src := range sources {
		if ctx.Err() != nil {
			break
		}
		if !src.Enabled {
			continue
		}
		if strings.TrimSpace(src.URL) == "" || strings.TrimSpace(src.APIKey) == "" {
			continue
		}
		interval := src.Interval
		if interval <= 0 {
			interval = defaultArrSyncInterval
		}
		key := arrSyncKey(src)
		s.mu.RLock()
		prev, ok := s.status[key]
		s.mu.RUnlock()
		if ok && prev.LastSyncAt != nil && now.Sub(*prev.LastSyncAt) < interval {
			s.log.Debug("aiolib: arr sync source not due",
				"source_id", key,
				"next_due_in", interval-now.Sub(*prev.LastSyncAt),
			)
			continue
		}
		attempted++
		_, _ = s.SyncSource(ctx, src)
	}
	s.log.Debug("aiolib: arr sync due check completed",
		"sources", len(sources),
		"attempted", attempted,
	)
	return attempted
}

// SyncSource runs one immediate sync for src and updates its recorded status.
func (s *ArrSyncScheduler) SyncSource(ctx context.Context, src ArrSyncSourceConfig) (ArrImportResult, error) {
	now := s.now().UTC()
	started := time.Now()
	key := arrSyncKey(src)
	appType := strings.ToLower(strings.TrimSpace(src.Type))
	s.log.Info("aiolib: arr ongoing sync started", "source_id", key, "type", appType)
	res, err := ImportFromArr(ctx, s.deps.Store, ArrImportRequest{
		Type:           src.Type,
		URL:            src.URL,
		APIKey:         src.APIKey,
		QualityProfile: src.QualityProfile,
		QueueSearch:    src.QueueSearch,
		DryRun:         false,
	}, ArrImportOptions{
		HTTPClient: s.deps.HTTPClient,
		IDResolver: s.deps.IDResolver,
		Logger:     s.log,
	})
	durMS := time.Since(started).Milliseconds()

	s.mu.Lock()
	st := s.status[key]
	st.ID = key
	st.Type = appType
	st.LastSyncAt = &now
	if err != nil {
		st.LastError = err.Error()
		s.status[key] = st
		s.mu.Unlock()
		s.log.Warn("aiolib arr ongoing sync failed",
			"source_id", key,
			"type", st.Type,
			"duration_ms", durMS,
			"err", err,
		)
		return ArrImportResult{}, err
	}
	st.LastSuccessAt = &now
	st.LastError = ""
	st.LastFetched = res.Fetched
	st.LastImported = res.Imported
	st.LastCreated = res.Created
	st.LastUpdated = res.Updated
	st.LastEpisodesImported = res.EpisodesImported
	st.LastQueued = res.Queued
	s.status[key] = st
	s.mu.Unlock()

	if src.QueueSearch && res.Queued > 0 && s.deps.WakeWorker != nil {
		s.deps.WakeWorker()
	}
	if s.deps.OnSynced != nil {
		s.deps.OnSynced(ctx, src, res)
	}
	s.log.Info("aiolib arr ongoing sync completed",
		"source_id", key,
		"type", st.Type,
		"fetched", res.Fetched,
		"imported", res.Imported,
		"created", res.Created,
		"updated", res.Updated,
		"episodes_imported", res.EpisodesImported,
		"queued", res.Queued,
		"skipped_unmonitored", res.SkippedUnmonitored,
		"skipped_missing_id", res.SkippedMissingID,
		"warnings", len(res.Warnings),
		"duration_ms", durMS,
	)
	return res, nil
}

// Status returns a copy of the latest recorded status for every synced source.
func (s *ArrSyncScheduler) Status() map[string]ArrSyncSourceStatus {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]ArrSyncSourceStatus, len(s.status))
	for k, v := range s.status {
		out[k] = v
	}
	return out
}

// ArrSyncKey returns the stable identifier for an Arr sync source.
func ArrSyncKey(src ArrSyncSourceConfig) string {
	return arrSyncKey(src)
}

func arrSyncKey(src ArrSyncSourceConfig) string {
	if id := strings.TrimSpace(src.ID); id != "" {
		return id
	}
	return strings.ToLower(strings.TrimSpace(src.Type)) + ":" + strings.TrimRight(strings.TrimSpace(src.URL), "/")
}
