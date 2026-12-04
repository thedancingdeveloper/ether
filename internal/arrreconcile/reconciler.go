// Package arrreconcile moves the playback copy of a Sonarr/Radarr title from
// local disk to Ether's validated Usenet stream, and back again when the
// stream decays and cannot be replaced.
//
// It is an opt-in, self-contained module. It reads the AIO Library only
// through public aiolib APIs (ReadyEntries, GetMonitor, ListEpisodeMonitors,
// HasReadyRelease, ListQueueByKey) and changes Sonarr/Radarr only through
// their v3 HTTP APIs. Nothing in aiolib calls into it: decay is detected by
// polling the slot's ready release and its decay_replace queue jobs, so the
// core needs no hook.
//
// A pass (Reconciler.Run) does two things:
//
//   - Retirement. For each ready slot exposed on /webdav/ready whose Arr app
//     holds a disk file older than MinAge, whose title is not keep-local, it
//     optionally asks Plex to scan the WebDAV path, then unmonitors the
//     episode or movie, then deletes the disk file. Oldest files go first and
//     at most DailyCap slots are retired per UTC day.
//   - Fail-back. For each slot it retired, when the slot has no ready release
//     and no decay_replace job is still queued or running (the replacement
//     search found no healthy candidate), it re-monitors the item and starts
//     EpisodeSearch or MoviesSearch so the Arr app restores a disk copy.
//
// DryRun (the default) plans and reports actions without calling any
// mutating endpoint or writing state. Every step is checked against the Arr
// app's current state before it runs and recorded in the StateStore after,
// so a pass interrupted at any point is safe to repeat.
package arrreconcile

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/aiolib"
)

// Defaults for Config.
const (
	DefaultMinAge   = 21 * 24 * time.Hour
	DefaultDailyCap = 25
)

// Config controls a Reconciler. The zero value with DryRun unset is not
// used directly: construct with New, which turns DryRun on unless
// DisableDryRun is set.
type Config struct {
	// DisableDryRun lets the reconciler mutate Sonarr/Radarr. Dry run is the
	// default so that enabling the module is never destructive by accident.
	DisableDryRun bool
	// MinAge is how long a disk file must have existed in the Arr app before
	// it may be retired ("hot on disk, cold on Ether"). Zero uses
	// DefaultMinAge.
	MinAge time.Duration
	// DailyCap bounds retirements per UTC day. Zero uses DefaultDailyCap;
	// negative disables retirement entirely (fail-back still runs).
	DailyCap int

	Sonarr *ArrClient // nil skips TV
	Radarr *ArrClient // nil skips movies
	// PMS, when set, is asked to scan the slot's WebDAV path before the disk
	// copy is touched, so Plex merges the streamed version into the item.
	PMS *PMSClient
	// PMSPath maps a slot to the Plex library section and the path Plex
	// sees for its /webdav/ready file. Required for the PMS scan; when nil,
	// or when it returns an empty path, the scan is skipped.
	PMSPath func(aiolib.ReadyEntry) (sectionID int, path string)

	Now func() time.Time
}

// Source is the AIO Library view the reconciler needs. *aiolib.Library
// satisfies it through LibrarySource.
type Source interface {
	ReadyEntries(ctx context.Context) ([]aiolib.ReadyEntry, error)
	GetMonitor(ctx context.Context, catalogKey int64) (aiolib.Monitor, error)
	ListEpisodeMonitors(ctx context.Context, catalogKey int64, onlyMonitored bool) ([]aiolib.EpisodeMonitor, error)
	HasReadyRelease(ctx context.Context, catalogKey int64, season, episode int, profile string) (bool, error)
	ListQueueByKey(ctx context.Context, catalogKey int64) ([]aiolib.QueueItem, error)
}

// LibrarySource adapts an *aiolib.Library to Source.
type LibrarySource struct{ *aiolib.Library }

func (s LibrarySource) GetMonitor(ctx context.Context, k int64) (aiolib.Monitor, error) {
	return s.Store.GetMonitor(ctx, k)
}
func (s LibrarySource) ListEpisodeMonitors(ctx context.Context, k int64, only bool) ([]aiolib.EpisodeMonitor, error) {
	return s.Store.ListEpisodeMonitors(ctx, k, only)
}
func (s LibrarySource) HasReadyRelease(ctx context.Context, k int64, se, ep int, p string) (bool, error) {
	return s.Store.HasReadyRelease(ctx, k, se, ep, p)
}
func (s LibrarySource) ListQueueByKey(ctx context.Context, k int64) ([]aiolib.QueueItem, error) {
	return s.Store.ListQueueByKey(ctx, k)
}

// Action is one step a pass took or, in dry run, would take.
type Action struct {
	Slot   SlotKey
	Kind   string // see Action* constants
	DryRun bool
	Detail string
}

// Action kinds.
const (
	ActionPMSScan   = "pms_scan"
	ActionUnmonitor = "unmonitor"
	ActionDelete    = "delete_file"
	ActionRemonitor = "remonitor"
	ActionSearch    = "search"
	ActionRestored  = "restored"
)

// Report summarises a pass.
type Report struct {
	Actions []Action
	Skipped map[string]int // reason -> count
	Errors  []error
}

func (r *Report) skip(reason string) {
	if r.Skipped == nil {
		r.Skipped = map[string]int{}
	}
	r.Skipped[reason]++
}

// Skip reasons.
const (
	SkipKeepLocal  = "keep_local"
	SkipNoFile     = "no_disk_file"
	SkipTooNew     = "too_new"
	SkipDailyCap   = "daily_cap"
	SkipNoArr      = "arr_item_not_found"
	SkipNoClient   = "arr_not_configured"
	SkipNotTracked = "not_tracked"
)

// Reconciler runs retirement and fail-back passes.
type Reconciler struct {
	cfg   Config
	dry   bool
	src   Source
	state StateStore
}

// New returns a Reconciler. DryRun is on unless cfg.DisableDryRun is set.
func New(cfg Config, src Source, state StateStore) *Reconciler {
	if cfg.MinAge == 0 {
		cfg.MinAge = DefaultMinAge
	}
	if cfg.DailyCap == 0 {
		cfg.DailyCap = DefaultDailyCap
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Reconciler{cfg: cfg, dry: !cfg.DisableDryRun, src: src, state: state}
}

// DryRun reports whether the reconciler only plans.
func (r *Reconciler) DryRun() bool { return r.dry }

type candidate struct {
	entry  aiolib.ReadyEntry
	slot   SlotKey
	client *ArrClient
	item   arrItem
}

// Run performs one fail-back pass, then one retirement pass.
func (r *Reconciler) Run(ctx context.Context) (Report, error) {
	var rep Report
	if err := r.failBack(ctx, &rep); err != nil {
		return rep, err
	}
	if err := r.retire(ctx, &rep); err != nil {
		return rep, err
	}
	return rep, nil
}

func (r *Reconciler) clientFor(mediaType string) (*ArrClient, string) {
	if mediaType == aiolib.MediaShow {
		return r.cfg.Sonarr, AppSonarr
	}
	return r.cfg.Radarr, AppRadarr
}

func (r *Reconciler) retire(ctx context.Context, rep *Report) error {
	if r.cfg.DailyCap < 0 {
		return nil
	}
	now := r.cfg.Now().UTC()
	entries, err := r.src.ReadyEntries(ctx)
	if err != nil {
		return fmt.Errorf("arrreconcile: ready entries: %w", err)
	}
	var cands []candidate
	for _, e := range entries {
		slot := SlotKey{CatalogKey: e.CatalogKey, Season: e.Season, Episode: e.Episode}
		if rec, ok, err := r.state.Get(slot); err != nil {
			return err
		} else if ok && rec.Phase != PhasePending {
			continue // already retired or restoring
		}
		mon, err := r.src.GetMonitor(ctx, e.CatalogKey)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Errorf("slot %s: monitor: %w", slot, err))
			continue
		}
		if !mon.MayRetireDiskCopy() {
			rep.skip(SkipKeepLocal)
			continue
		}
		hasFile, err := r.libraryHasFile(ctx, mon, e)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Errorf("slot %s: episode monitors: %w", slot, err))
			continue
		}
		cl, _ := r.clientFor(e.MediaType)
		if cl == nil {
			rep.skip(SkipNoClient)
			continue
		}
		rec, tracked, err := r.state.Get(slot)
		if err != nil {
			return err
		}
		if !hasFile && !tracked {
			rep.skip(SkipNoFile)
			continue
		}
		item, err := cl.lookup(ctx, mon, e)
		if errors.Is(err, errArrNotFound) {
			rep.skip(SkipNoArr)
			continue
		}
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Errorf("slot %s: %w", slot, err))
			continue
		}
		if tracked && rec.Phase == PhasePending {
			// Resume an interrupted retirement: the file may already be
			// gone, which is fine.
			if item.FileID == 0 {
				item.FileID = rec.FileID
			}
			cands = append(cands, candidate{entry: e, slot: slot, client: cl, item: item})
			continue
		}
		if !item.HasFile || item.FileID == 0 {
			rep.skip(SkipNoFile)
			continue
		}
		if item.FileAdded.IsZero() || now.Sub(item.FileAdded) < r.cfg.MinAge {
			rep.skip(SkipTooNew)
			continue
		}
		cands = append(cands, candidate{entry: e, slot: slot, client: cl, item: item})
	}
	// Coldest disk copies first, so the daily cap spends itself on the files
	// least likely to be watched from disk again.
	sort.SliceStable(cands, func(i, j int) bool {
		return cands[i].item.FileAdded.Before(cands[j].item.FileAdded)
	})
	day := now.Format("2006-01-02")
	used, err := r.state.RetiredOn(day)
	if err != nil {
		return err
	}
	for _, c := range cands {
		rec, tracked, err := r.state.Get(c.slot)
		if err != nil {
			return err
		}
		resuming := tracked && rec.Phase == PhasePending
		if !resuming && used >= r.cfg.DailyCap {
			rep.skip(SkipDailyCap)
			continue
		}
		if err := r.retireOne(ctx, c, day, rep); err != nil {
			rep.Errors = append(rep.Errors, fmt.Errorf("slot %s: %w", c.slot, err))
			continue
		}
		if !resuming {
			used++
		}
	}
	return nil
}

func (r *Reconciler) libraryHasFile(ctx context.Context, mon aiolib.Monitor, e aiolib.ReadyEntry) (bool, error) {
	if e.MediaType != aiolib.MediaShow {
		return mon.ArrHasFile, nil
	}
	eps, err := r.src.ListEpisodeMonitors(ctx, e.CatalogKey, false)
	if err != nil {
		return false, err
	}
	for _, ep := range eps {
		if ep.Season == e.Season && ep.Episode == e.Episode {
			return ep.HasFile, nil
		}
	}
	return false, nil
}

// retireOne runs the per-slot retirement steps in order: record intent,
// PMS scan, unmonitor, delete file, mark retired. Each step is skipped when
// the Arr app already reflects it.
func (r *Reconciler) retireOne(ctx context.Context, c candidate, day string, rep *Report) error {
	act := func(kind, detail string) {
		rep.Actions = append(rep.Actions, Action{Slot: c.slot, Kind: kind, DryRun: r.dry, Detail: detail})
	}
	_, app := r.clientFor(c.entry.MediaType)
	if !r.dry {
		if err := r.state.Put(Record{Slot: c.slot, App: app, ArrID: c.item.ID, SeriesID: c.item.SeriesID, FileID: c.item.FileID, Phase: PhasePending, Day: day, UpdatedAt: r.cfg.Now().Unix()}); err != nil {
			return err
		}
	}
	if r.cfg.PMS != nil && r.cfg.PMSPath != nil {
		if sec, p := r.cfg.PMSPath(c.entry); p != "" {
			act(ActionPMSScan, fmt.Sprintf("section %d %s", sec, p))
			if !r.dry {
				if err := r.cfg.PMS.ScanPath(ctx, sec, p); err != nil {
					return err
				}
			}
		}
	}
	if c.item.Monitored {
		act(ActionUnmonitor, "")
		if !r.dry {
			if err := c.client.setMonitored(ctx, c.item, false); err != nil {
				return err
			}
		}
	}
	if c.item.HasFile && c.item.FileID != 0 {
		act(ActionDelete, fmt.Sprintf("file %d", c.item.FileID))
		if !r.dry {
			if err := c.client.deleteFile(ctx, c.item); err != nil {
				return err
			}
		}
	}
	if r.dry {
		return nil
	}
	return r.state.Put(Record{Slot: c.slot, App: app, ArrID: c.item.ID, SeriesID: c.item.SeriesID, FileID: c.item.FileID, Phase: PhaseRetired, Day: day, UpdatedAt: r.cfg.Now().Unix()})
}

// replacementExhausted reports whether a retired slot has lost its stream for
// good: no ready release, and no decay_replace (or other) validation job for
// the slot still queued or running. A slot with no job at all and no ready
// release also counts, since nothing will bring the stream back.
func (r *Reconciler) replacementExhausted(ctx context.Context, s SlotKey) (bool, error) {
	ready, err := r.src.HasReadyRelease(ctx, s.CatalogKey, s.Season, s.Episode, "")
	if err != nil || ready {
		return false, err
	}
	jobs, err := r.src.ListQueueByKey(ctx, s.CatalogKey)
	if err != nil {
		return false, err
	}
	for _, j := range jobs {
		if j.Season != s.Season || j.Episode != s.Episode {
			continue
		}
		if j.State == aiolib.QueueQueued || j.State == aiolib.QueueRunning {
			return false, nil
		}
	}
	return true, nil
}

func (r *Reconciler) failBack(ctx context.Context, rep *Report) error {
	recs, err := r.state.List()
	if err != nil {
		return err
	}
	for _, rec := range recs {
		if rec.Phase != PhaseRetired && rec.Phase != PhaseRestoring {
			continue
		}
		cl := r.cfg.Sonarr
		if rec.App == AppRadarr {
			cl = r.cfg.Radarr
		}
		if cl == nil {
			rep.skip(SkipNoClient)
			continue
		}
		act := func(kind, detail string) {
			rep.Actions = append(rep.Actions, Action{Slot: rec.Slot, Kind: kind, DryRun: r.dry, Detail: detail})
		}
		if rec.Phase == PhaseRestoring {
			// Done once the Arr app holds a file again.
			item, err := cl.get(ctx, rec)
			if err != nil {
				rep.Errors = append(rep.Errors, fmt.Errorf("slot %s: %w", rec.Slot, err))
				continue
			}
			if item.HasFile {
				act(ActionRestored, "")
				if !r.dry {
					if err := r.state.Delete(rec.Slot); err != nil {
						return err
					}
				}
			}
			continue
		}
		gone, err := r.replacementExhausted(ctx, rec.Slot)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Errorf("slot %s: %w", rec.Slot, err))
			continue
		}
		if !gone {
			continue
		}
		item, err := cl.get(ctx, rec)
		if err != nil {
			rep.Errors = append(rep.Errors, fmt.Errorf("slot %s: %w", rec.Slot, err))
			continue
		}
		if !item.Monitored {
			act(ActionRemonitor, "")
			if !r.dry {
				if err := cl.setMonitored(ctx, item, true); err != nil {
					rep.Errors = append(rep.Errors, fmt.Errorf("slot %s: %w", rec.Slot, err))
					continue
				}
			}
		}
		if !item.HasFile {
			act(ActionSearch, "")
			if !r.dry {
				if err := cl.search(ctx, item); err != nil {
					rep.Errors = append(rep.Errors, fmt.Errorf("slot %s: %w", rec.Slot, err))
					continue
				}
			}
		}
		if !r.dry {
			rec.Phase = PhaseRestoring
			rec.UpdatedAt = r.cfg.Now().Unix()
			if err := r.state.Put(rec); err != nil {
				return err
			}
		}
	}
	return nil
}
