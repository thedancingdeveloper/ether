package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

const aiolibNZBNamespace = "aiolib-nzb"

// aiolibBackgroundEnv pauses the AIO Library background loops when set to "0".
const aiolibBackgroundEnv = "ETHER_AIOLIB_BACKGROUND"

// aiolibBackgroundEnabled reports whether the validation queue, recheck
// scheduler and RSS sync loops should run. Unset or any value other than "0"
// keeps them running.
func aiolibBackgroundEnabled(getenv func(string) string) bool {
	return strings.TrimSpace(getenv(aiolibBackgroundEnv)) != "0"
}

// startAIOLibBackground starts the AIO Library queue, recheck and RSS loops
// through start and returns the names of the loops it started. When
// ETHER_AIOLIB_BACKGROUND=0 it starts none of them and logs one line; the
// store, library, NZB store, Arr sync and admin API are unaffected.
func (a *App) startAIOLibBackground(ctx context.Context, getenv func(string) string, start func(func())) []string {
	if !aiolibBackgroundEnabled(getenv) {
		if a.log != nil {
			a.log.Info("aio library background loops disabled", "env", aiolibBackgroundEnv+"=0", "skipped", "queue,recheck,rss")
		}
		return nil
	}
	var started []string
	if a.aiolibQueue != nil {
		start(func() {
			a.cluster.RunAsLeader(ctx, "aio library validation queue", func(ctx context.Context) {
				a.healAIOLibMissingNZBs(ctx)
				_ = a.aiolibQueue.Run(ctx)
			})
		})
		started = append(started, "queue")
	}
	if a.aiolibRecheck != nil {
		start(func() {
			a.cluster.RunAsLeader(ctx, "aio library recheck scheduler", func(ctx context.Context) {
				_ = a.aiolibRecheck.Run(ctx)
			})
		})
		started = append(started, "recheck")
	}
	if a.aiolibRSS != nil {
		start(func() {
			a.cluster.RunAsLeader(ctx, "aio library rss sync", func(ctx context.Context) {
				_ = a.aiolibRSS.Run(ctx)
			})
		})
		started = append(started, "rss")
	}
	return started
}

// buildAIOLib constructs the AIO Library store, blobcache-backed NZB and probe
// namespaces, play-time fast-path/probe library, validator, queue worker,
// periodic recheck scheduler, and Newznab RSS syncer, and wires them into the
// resolver and playback manager.
func (a *App) buildAIOLib(_ context.Context, _ config.Config) error {
	now := parityClock()

	st, err := aiolib.NewStore(a.db, now)
	if err != nil {
		return fmt.Errorf("aiolib store: %w", err)
	}
	a.aiolibStore = st

	var (
		nzbStore     *aiolib.FileNZBStore
		probeCacher  *aiolib.ProbeCacher
		probeNS      *blobcache.Namespace
		probeDeleter aiolib.BlobDeleter
		nzbNS        *blobcache.Namespace
	)
	if a.mediaFiles != nil {
		// Legacy LRU namespace: read-only fallback for "blob:" keys written
		// before .nzb files moved to durable storage under the data dir.
		nzbNS = a.mediaFiles.Namespace(aiolibNZBNamespace, blobcache.Quota{})
	}
	if a.opts.DataDir != "" {
		nzbStore, err = aiolib.NewFileNZBStore(filepath.Join(a.opts.DataDir, "aiolib", "nzb"), nzbNS)
		if err != nil {
			return fmt.Errorf("aiolib nzb store: %w", err)
		}
		a.aiolibNZBStore = nzbStore
	}
	if a.mediaFiles != nil {

		if opener := playbackEngine(a); opener != nil {
			probeCacher, err = aiolib.NewProbeCacher(opener, a.mediaFiles, aiolib.ProbeCacheOptions{
				Namespace: aiolib.ProbeCacheNamespace,
				Now:       now,
			})
			if err != nil {
				return fmt.Errorf("aiolib probe cacher: %w", err)
			}
			a.aiolibProbeCacher = probeCacher
			probeNS = probeCacher.Namespace()
			if probeNS != nil {
				probeDeleter, err = aiolib.NewBlobCacheDeleter(probeNS)
				if err != nil {
					return fmt.Errorf("aiolib probe deleter: %w", err)
				}
			}
		}
	}

	var (
		loadNZB aiolib.NZBLoadFunc
		nzbs    aiolib.NZBPresence
	)
	if nzbStore != nil {
		loadNZB = nzbStore.GetNZB
		nzbs = nzbStore
	}
	a.aiolibLibrary = &aiolib.Library{
		Store:      st,
		Load:       loadNZB,
		ProbeBlobs: probeNS,
		NZBs:       nzbs,
	}

	if a.resolver != nil {
		a.resolver.SetValidatedLibrary(a.aiolibLibrary)
	}
	if a.playback != nil {
		a.playback.SetValidatedProbes(a.aiolibLibrary)
		a.playback.SetHeadTailCache(a.aiolibLibrary)
	}
	a.closers = append(a.closers, func() {
		if a.resolver != nil {
			a.resolver.SetValidatedLibrary(nil)
		}
		if a.playback != nil {
			a.playback.SetValidatedProbes(nil)
			a.playback.SetHeadTailCache(nil)
		}
	})

	if a.fetcher != nil {
		val, err := aiolib.NewValidator(a.fetcher, aiolib.ValidatorOptions{
			Now:               now,
			MaxSampleArticles: aiolib.DefaultMaxSampleArticles,
		})
		if err != nil {
			return fmt.Errorf("aiolib validator: %w", err)
		}
		a.aiolibValidator = val
	}

	var blocklist aiolib.ReleaseBlocklist
	if a.resolver != nil {
		blocklist = a.resolver
	}
	var prober aiolib.ReleaseProber
	if probeCacher != nil {
		prober = probeCacher
	}

	if a.indexers != nil && a.aiolibValidator != nil && nzbStore != nil {
		qw, err := aiolib.NewQueueWorker(aiolib.QueueWorkerDeps{
			Store:     st,
			Indexers:  aiolib.NewznabIndexerProvider(a.indexers),
			Validator: a.aiolibValidator,
			NZBStore:  nzbStore,
			Prober:    prober,
			Blocklist:   blocklist,
			Targets:     a.aiolibTargetResolver(),
			OnValidated: a.onAIOLibReleaseValidated,
		}, aiolib.QueueWorkerOptions{
			Now:    now,
			Logger: a.log.With("component", "aiolib-queue"),
		})
		if err != nil {
			return fmt.Errorf("aiolib queue worker: %w", err)
		}
		a.aiolibQueue = qw
	}

	if a.aiolibValidator != nil && nzbStore != nil {
		var waker aiolib.QueueWaker
		if a.aiolibQueue != nil {
			waker = a.aiolibQueue
		}
		rc, err := aiolib.NewRecheckScheduler(aiolib.RecheckDeps{
			Store:          st,
			Validator:      a.aiolibValidator,
			NZBLoader:      nzbStore,
			Blocklist:      blocklist,
			PlaybackActive: a.aiolibPlaybackActive,
			QueueWaker:     waker,
		}, aiolib.RecheckOptions{
			Now:    now,
			Logger: a.log.With("component", "aiolib-recheck"),
		})
		if err != nil {
			return fmt.Errorf("aiolib recheck scheduler: %w", err)
		}
		a.aiolibRecheck = rc
	}

	if a.indexers != nil && a.aiolibValidator != nil && nzbStore != nil {
		rss, err := aiolib.NewRSSSyncer(aiolib.RSSSyncDeps{
			Store:          st,
			Feeds:          aiolib.NewznabRSSProvider(a.indexers),
			Validator:      a.aiolibValidator,
			NZBStore:       nzbStore,
			NZBDeleter:     nzbStore,
			CacheBlobs:     probeDeleter,
			Prober:         prober,
			Blocklist:      blocklist,
			Metadata:       a.aiolibMetadataResolver(),
			Quality:        &appAIOLibQualityEvaluator{app: a},
			PlaybackActive: a.aiolibPlaybackActive,
		}, aiolib.RSSSyncOptions{
			Now:    now,
			Logger: a.log.With("component", "aiolib-rss"),
		})
		if err != nil {
			return fmt.Errorf("aiolib rss syncer: %w", err)
		}
		a.aiolibRSS = rss
	}

	if a.cfg != nil {
		if merged, err := config.MergeArrSyncFromEnv(a.cfg.Get().ArrSync, os.Getenv); err != nil {
			a.log.Warn("aiolib arr sync env configuration invalid", "err", err)
		} else if err := config.ValidateArrSync(merged, os.Getenv); err != nil {
			a.log.Warn("aiolib arr sync configuration invalid", "err", err)
		}
	}

	arrSync, err := aiolib.NewArrSyncScheduler(aiolib.ArrSyncDeps{
		Store: st,
		Sources: func() []aiolib.ArrSyncSourceConfig {
			if a.cfg == nil {
				return nil
			}
			merged, err := config.MergeArrSyncFromEnv(a.cfg.Get().ArrSync, os.Getenv)
			if err != nil {
				a.log.Warn("aiolib arr sync env merge failed", "err", err)
				merged = a.cfg.Get().ArrSync
			}
			out := make([]aiolib.ArrSyncSourceConfig, 0, len(merged.Sources))
			for _, src := range merged.Sources {
				out = append(out, aiolib.ArrSyncSourceConfig{
					ID:             src.ID,
					Type:           src.Type,
					Name:           src.Name,
					URL:            src.URL,
					APIKey:         src.ResolveAPIKey(os.Getenv),
					Enabled:        src.Enabled,
					Interval:       src.EffectiveInterval(),
					QualityProfile: src.QualityProfile,
					QueueSearch:    src.QueueSearch,
				})
			}
			return out
		},
		IDResolver: a.aiolibArrIDResolver(),
		WakeWorker: func() {
			if a.aiolibQueue != nil {
				a.aiolibQueue.Wake()
			}
		},
		OnSynced:    a.syncArrSourceLibrary,
		OnReconcile: a.reconcileArrSourceLibraries,
	}, aiolib.ArrSyncOptions{
		Now:    now,
		Logger: a.log.With("component", "aiolib-arr-sync"),
	})
	if err != nil {
		return fmt.Errorf("aiolib arr sync scheduler: %w", err)
	}
	a.aiolibArrSync = arrSync

	return nil
}

// aiolibAdminDeps builds the Admin HTTP API dependencies for /api/library/*
// (including the Sonarr/Radarr importer at POST /api/library/import/arr).
func (a *App) aiolibAdminDeps() *admin.AIOLibraryDeps {
	st := a.aiolibStore
	if st == nil && a.db != nil {
		var err error
		st, err = aiolib.NewStore(a.db, parityClock())
		if err != nil {
			a.log.Warn("aiolib: admin store unavailable", "err", err)
			return nil
		}
		a.aiolibStore = st
	}
	if st == nil {
		return nil
	}
	deps := &admin.AIOLibraryDeps{
		Store:         st,
		Worker:        a.aiolibQueue,
		Targets:       a.aiolibTargetResolver(),
		Episodes:      a.aiolibShowEpisodes,
		ArrIDResolver: a.aiolibArrIDResolver(),
		ArrSync:       a.aiolibArrSync,
		Now:           parityClock(),
	}
	if a.indexers != nil {
		deps.Indexers = aiolib.NewznabIndexerProvider(a.indexers)
	}
	if a.aiolibValidator != nil {
		deps.Validator = a.aiolibValidator
	}
	if a.aiolibNZBStore != nil {
		deps.NZBStore = a.aiolibNZBStore
		deps.NZBReader = a.aiolibNZBStore
	}
	if a.resolver != nil {
		deps.Blocklist = a.resolver
	}
	return deps
}

func (a *App) aiolibPlaybackActive() bool {
	if a.playback == nil {
		return false
	}
	if len(a.playback.Sessions()) > 0 {
		return true
	}
	if a.cache != nil && a.cache.Shared() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return len(a.playback.RemoteSessions(ctx)) > 0
	}
	return false
}

func (a *App) aiolibTargetResolver() aiolib.TargetResolver {
	return aiolib.TargetResolverFunc(func(ctx context.Context, job aiolib.QueueItem, mon *aiolib.Monitor) (aiolib.SearchTarget, error) {
		var req core.SearchRequest
		req.Season = job.Season
		req.Episode = job.Episode
		if mon != nil {
			req.IDs.TMDB = mon.TMDBID
			req.IDs.TVDB = mon.TVDBID
			if mon.MediaType == aiolib.MediaShow || job.Season > 0 || job.Episode > 0 {
				req.Type = core.TypeEpisode
			} else {
				req.Type = core.TypeMovie
			}
		} else if job.Season > 0 || job.Episode > 0 {
			req.Type = core.TypeEpisode
		} else {
			req.Type = core.TypeMovie
		}

		if a.catalog != nil && job.CatalogKey != 0 {
			key := core.RatingKey(job.CatalogKey)
			if title, err := a.catalog.Get(ctx, key); err == nil && title != nil {
				if req.Title == "" {
					req.Title = title.Title
				}
				if req.OriginalTitle == "" {
					req.OriginalTitle = title.OriginalTitle
				}
				if req.EnglishTitle == "" {
					req.EnglishTitle = title.EnglishTitle
				}
				if req.Year == 0 {
					req.Year = title.Year
				}
				if req.IDs.TMDB == 0 {
					req.IDs.TMDB = title.IDs.TMDB
				}
				if req.IDs.TVDB == 0 {
					req.IDs.TVDB = title.IDs.TVDB
				}
				if req.IDs.IMDB == "" {
					req.IDs.IMDB = title.IDs.IMDB
				}
				if title.Type == core.TypeShow || job.Season > 0 || job.Episode > 0 {
					req.Type = core.TypeEpisode
				} else if title.Type == core.TypeMovie {
					req.Type = core.TypeMovie
				}
			}
		}

		profile := ""
		if mon != nil {
			profile = strings.TrimSpace(mon.QualityProfile)
		}
		if profile == "" && a.cfg != nil {
			profile = strings.TrimSpace(a.cfg.Read().Quality.Default)
		}
		if req.Title == "" && req.IDs.TMDB == 0 && req.IDs.TVDB == 0 && req.IDs.IMDB == "" {
			return aiolib.SearchTarget{}, fmt.Errorf("monitor %d: %w", job.CatalogKey, aiolib.ErrNotFound)
		}
		return aiolib.SearchTarget{
			Request:        req,
			QualityProfile: profile,
		}, nil
	})
}

func (a *App) aiolibMetadataResolver() aiolib.MonitorMetadataResolver {
	return aiolib.MonitorMetadataResolverFunc(func(ctx context.Context, mon aiolib.Monitor) (aiolib.MonitorMetadata, error) {
		if a.catalog == nil || mon.CatalogKey == 0 {
			return aiolib.MonitorMetadata{}, aiolib.ErrNotFound
		}
		t, err := a.catalog.Get(ctx, core.RatingKey(mon.CatalogKey))
		if err != nil {
			if errors.Is(err, core.ErrNotFound) {
				return aiolib.MonitorMetadata{}, aiolib.ErrNotFound
			}
			return aiolib.MonitorMetadata{}, err
		}
		if t == nil {
			return aiolib.MonitorMetadata{}, aiolib.ErrNotFound
		}
		var alts []string
		for _, candidate := range append([]string{t.OriginalTitle, t.EnglishTitle}, t.AlternativeTitles...) {
			candidate = strings.TrimSpace(candidate)
			if candidate != "" && !strings.EqualFold(candidate, t.Title) {
				alts = append(alts, candidate)
			}
		}
		meta := aiolib.MonitorMetadata{
			Title:     t.Title,
			AltTitles: alts,
			Year:      t.Year,
			IMDBID:    t.IDs.IMDB,
		}
		if mon.MediaType == aiolib.MediaShow {
			if eps, err := a.catalog.Grandchildren(ctx, core.RatingKey(mon.CatalogKey)); err == nil && len(eps) > 0 {
				airDates := make(map[aiolib.EpisodeKey]string, len(eps))
				for _, ep := range eps {
					air := ep.EpisodeAirDate
					if air.IsZero() {
						air = ep.Released
					}
					if !air.IsZero() {
						airDates[aiolib.EpisodeKey{Season: ep.Season, Episode: ep.Episode}] = air.UTC().Format("2006-01-02")
					}
				}
				if len(airDates) > 0 {
					meta.AirDates = airDates
				}
			}
		}
		return meta, nil
	})
}

func (a *App) aiolibShowEpisodes(ctx context.Context, catalogKey int64) ([]aiolib.EpisodeInfo, error) {
	if a.catalog == nil || catalogKey == 0 {
		return nil, nil
	}
	key := core.RatingKey(catalogKey)
	seen := make(map[aiolib.EpisodeKey]aiolib.EpisodeInfo)
	add := func(list []core.Title) {
		for _, ep := range list {
			ek := aiolib.EpisodeKey{Season: ep.Season, Episode: ep.Episode}
			if _, ok := seen[ek]; ok {
				continue
			}
			var airUnix int64
			if !ep.EpisodeAirDate.IsZero() {
				airUnix = ep.EpisodeAirDate.Unix()
			} else if !ep.Released.IsZero() {
				airUnix = ep.Released.Unix()
			}
			seen[ek] = aiolib.EpisodeInfo{
				Season:  ep.Season,
				Episode: ep.Episode,
				AirDate: airUnix,
			}
		}
	}
	if eps, err := a.catalog.Grandchildren(ctx, key); err == nil {
		add(eps)
	}
	if sched, err := a.catalog.ScheduledEpisodes(ctx, key); err == nil {
		add(sched)
	}
	if len(seen) == 0 {
		return nil, nil
	}
	out := make([]aiolib.EpisodeInfo, 0, len(seen))
	for _, info := range seen {
		out = append(out, info)
	}
	return out, nil
}

func (a *App) aiolibArrIDResolver() aiolib.ArrIDResolver {
	return func(ctx context.Context, mediaType string, tvdbID int64, imdbID string) (int64, int64, bool, error) {
		if a.catalog == nil {
			return 0, 0, false, nil
		}
		wantType := core.TypeMovie
		if mediaType == aiolib.MediaShow {
			wantType = core.TypeShow
		}
		if tvdbID > 0 {
			if t, err := a.catalog.ByExternalID(ctx, "tvdb", strconv.FormatInt(tvdbID, 10)); err == nil && t != nil && t.Type == wantType && t.Key.Valid() {
				return int64(t.Key), t.IDs.TMDB, true, nil
			}
		}
		if imdbID != "" {
			if t, err := a.catalog.ByExternalID(ctx, "imdb", imdbID); err == nil && t != nil && t.Type == wantType && t.Key.Valid() {
				return int64(t.Key), t.IDs.TMDB, true, nil
			}
		}
		return 0, 0, false, nil
	}
}

// appAIOLibQualityEvaluator reads Ether's live quality profiles from config on
// demand so RSS upgrades track config changes without restarting the server.
type appAIOLibQualityEvaluator struct {
	app *App
}

func (e *appAIOLibQualityEvaluator) snapshot() *aiolib.ProfileQualityEvaluator {
	policies := map[string]aiolib.QualityPolicy{}
	var fallback aiolib.QualityPolicy
	if e != nil && e.app != nil && e.app.cfg != nil {
		q := e.app.cfg.Read().Quality
		for _, p := range q.Profiles {
			pol := aiolib.QualityPolicy{Profile: p}
			policies[p.Name] = pol
			if q.Default != "" && strings.EqualFold(p.Name, q.Default) {
				fallback = pol
			}
		}
	}
	return aiolib.NewProfileQualityEvaluator(policies, fallback)
}

func (e *appAIOLibQualityEvaluator) Acceptable(profile string, candidate core.Release) bool {
	return e.snapshot().Acceptable(profile, candidate)
}

func (e *appAIOLibQualityEvaluator) BelowCutoff(profile string, existing aiolib.ValidatedRelease) bool {
	return e.snapshot().BelowCutoff(profile, existing)
}

func (e *appAIOLibQualityEvaluator) IsUpgrade(profile string, existing aiolib.ValidatedRelease, candidate core.Release) bool {
	return e.snapshot().IsUpgrade(profile, existing, candidate)
}

func (e *appAIOLibQualityEvaluator) Compare(profile string, a, b core.Release) int {
	return e.snapshot().Compare(profile, a, b)
}

// healAIOLibMissingNZBs decays ready releases whose .nzb is gone from both
// durable storage and the legacy cache and re-queues their slots, so
// releases lost to the old LRU cache self-heal at startup.
func (a *App) healAIOLibMissingNZBs(ctx context.Context) {
	if a.aiolibStore == nil || a.aiolibNZBStore == nil {
		return
	}
	sum, err := aiolib.HealMissingNZBs(ctx, a.aiolibStore, a.aiolibNZBStore)
	if err != nil {
		a.log.Warn("aiolib: heal missing nzbs", "err", err)
		return
	}
	if sum.Decayed > 0 {
		a.log.Info("aiolib: re-queued ready releases with missing nzbs", "checked", sum.Checked, "decayed", sum.Decayed, "enqueued", sum.Enqueued)
	}
}
