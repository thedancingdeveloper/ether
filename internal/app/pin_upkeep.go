package app

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
)

// Preferred pins upkeep (config.Availability.PinUpkeep, off by default)
// checks once a day whether the debrid accounts still hold each preferred
// pin's torrent, and stores ready, missing or unknown for the Pinned page.
// It runs on the leader while nothing plays, reads only account torrent
// lists (debrid.Service.HeldTorrents) and publishes a pass only when it
// completed under the settings and leadership it started with: playback
// starting, the switch turned off, any settings change or a change of
// leader stops it before its next list request and discards it. It never
// adds a torrent, reads torrent info, blocklists, changes a pin or its
// status, or sends a pin or upkeep event.

const (
	pinUpkeepEvery = 24 * time.Hour   // at most one completed pass per day
	pinUpkeepTick  = 10 * time.Minute // how often the leader looks whether one is due
	pinUpkeepRetry = time.Hour        // wait after a pass whose result could not be saved
)

// errPinUpkeepStopped is a pass that playback, a settings change or a change
// of leader ended before it could publish.
var errPinUpkeepStopped = errors.New("preferred pin upkeep stopped")

type pinUpkeep struct {
	now      func() time.Time
	enabled  func() bool
	busy     func(context.Context) bool // playback on any node, or unknown
	revision func() uint64              // the settings generation
	epoch    func() int64               // this node's leadership epoch; 0 when not leading
	pins     func() []resolver.Pin
	last     func(context.Context) (time.Time, error)
	held     func(context.Context, []string) (map[string]string, error)
	save     func(context.Context, time.Time, map[string]resolver.PinUpkeep, func() error) error
	// notBefore holds back the next pass after a failed save (unix
	// nanoseconds). It lives in this process: a new leader may try at once.
	notBefore *atomic.Int64
}

// runPinUpkeep runs the pass while this node leads.
func (a *App) runPinUpkeep(ctx context.Context) {
	if a.debrid == nil || a.resolver == nil || a.playback == nil {
		return
	}
	u := pinUpkeep{
		now:       time.Now,
		enabled:   func() bool { return a.cfg.Get().Availability.PinUpkeep },
		busy:      func(ctx context.Context) bool { return playbackBusy(ctx, a.playback) },
		revision:  a.cfg.Generation,
		epoch:     a.cluster.Epoch,
		pins:      a.resolver.Pins,
		last:      a.resolver.LastPinUpkeep,
		held:      a.debrid.HeldTorrents,
		save:      a.resolver.SavePinUpkeep,
		notBefore: &a.pinUpkeepNotBefore,
	}
	t := time.NewTicker(pinUpkeepTick)
	defer t.Stop()
	for {
		if err := u.pass(ctx); err != nil && ctx.Err() == nil {
			a.log.Debug("preferred pin upkeep not saved", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// playbackSessions is the part of the playback manager the pass reads.
type playbackSessions interface {
	Sessions() []*core.PlaySession
	ReadRemoteSessions(context.Context) ([]*core.PlaySession, error)
}

// playbackBusy reports playback on this node or another one. Other nodes'
// sessions that cannot be read count as playback.
func playbackBusy(ctx context.Context, m playbackSessions) bool {
	if len(m.Sessions()) > 0 {
		return true
	}
	remote, err := m.ReadRemoteSessions(ctx)
	return err != nil || len(remote) > 0
}

// pass runs one upkeep pass when it is on, due and nothing plays.
func (u pinUpkeep) pass(ctx context.Context) error {
	if !u.enabled() || u.busy(ctx) || u.now().UnixNano() < u.notBefore.Load() {
		return nil
	}
	rev, epoch := u.revision(), u.epoch()
	if epoch == 0 {
		return nil
	}
	// current fails once anything the pass started with has changed; still
	// also fails while something plays. Both run before every list request
	// and before the save; current runs again inside the save.
	current := func() error {
		if ctx.Err() != nil || !u.enabled() || u.revision() != rev || u.epoch() != epoch {
			return errPinUpkeepStopped
		}
		return nil
	}
	still := func(ctx context.Context) error {
		if err := current(); err != nil {
			return err
		}
		if u.busy(ctx) {
			return errPinUpkeepStopped
		}
		return nil
	}
	last, err := u.last(ctx)
	if err != nil {
		return err
	}
	var hashes []string
	for _, p := range u.pins() {
		if h := resolver.UpkeepHash(p); h != "" && !slices.Contains(hashes, h) {
			hashes = append(hashes, h)
		}
	}
	if len(hashes) == 0 {
		if last.IsZero() {
			return nil
		}
		// No preferred torrent pins left: clear what earlier passes stored.
		return u.store(ctx, nil, still, current)
	}
	if !last.IsZero() && u.now().Sub(last) < pinUpkeepEvery {
		return nil
	}
	// Each account list page is a background call, and the pass stops
	// before any request once still fails.
	readCtx := core.WithBackgroundBudget(ctx, func(ctx context.Context, _, _ string, n int64) error {
		if n > 0 && still(ctx) != nil {
			return errors.Join(context.Canceled, errPinUpkeepStopped)
		}
		return nil
	})
	held, err := u.held(readCtx, hashes)
	if err != nil {
		return err
	}
	out := make(map[string]resolver.PinUpkeep, len(held))
	for h, s := range held {
		out[h] = resolver.PinUpkeep(s)
	}
	return u.store(ctx, out, still, current)
}

// store saves a completed pass if nothing changed since it started. A
// failed save holds back the next pass for pinUpkeepRetry.
func (u pinUpkeep) store(ctx context.Context, held map[string]resolver.PinUpkeep, still func(context.Context) error, current func() error) error {
	if err := still(ctx); err != nil {
		return err
	}
	err := u.save(ctx, u.now(), held, current)
	if err != nil && !errors.Is(err, errPinUpkeepStopped) {
		u.notBefore.Store(u.now().Add(pinUpkeepRetry).UnixNano())
	}
	return err
}
