package sessions

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// PlayingSubtitleSession identifies an authenticated playback session. It carries
// no media capability, provider secret or mutable source handle.
type PlayingSubtitleSession struct {
	Access                       frontend.SessionAccess
	ID, SourceID, SourceRevision string
	Item                         core.RatingKey
	Options                      core.DecideOptions
	ManualSubtitle               bool
	OnStartTrack                 func(core.StreamInfo)
	requireCurrent               bool
}

// CurrentSubtitleSession revalidates viewer/session policy and gets the current
// selected options. Call it from a worker, never while holding a database fence.
func (b *Broker) CurrentSubtitleSession(ctx context.Context, a frontend.SessionAccess, id string) (PlayingSubtitleSession, error) {
	return b.currentSubtitleSession(ctx, a, id, false, false)
}

// RevalidateSubtitleSession preserves the original worker's admission phase.
func (b *Broker) RevalidateSubtitleSession(ctx context.Context, start PlayingSubtitleSession) (PlayingSubtitleSession, error) {
	return b.currentSubtitleSession(ctx, start.Access, start.ID, start.OnStartTrack != nil, start.requireCurrent)
}

func (b *Broker) currentSubtitleSession(ctx context.Context, a frontend.SessionAccess, id string, atStart, requireCurrent bool) (PlayingSubtitleSession, error) {
	s, v, err := b.access(ctx, a, id)
	if err != nil {
		return PlayingSubtitleSession{}, err
	}
	if v.ID != s.public.ViewerID || !b.currentMediaPolicy(ctx, v, s) {
		return PlayingSubtitleSession{}, core.ErrUnauthorized
	}
	if requireCurrent && !b.isCurrentStartedSource(s) {
		return PlayingSubtitleSession{}, core.ErrSourceChanged
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil || ps.UserID != v.ID || ps.Key != s.public.Item || (ps.ViewerState != "playing" && !(atStart && ps.ViewerState == "")) {
		return PlayingSubtitleSession{}, core.ErrSourceChanged
	}
	revision := core.SourceRevision(ps)
	if revision == "" {
		return PlayingSubtitleSession{}, core.ErrSourceChanged
	}
	return PlayingSubtitleSession{Access: frontend.SessionAccess{Viewer: v, Device: s.public.Device, Protocol: s.public.Protocol}, ID: id, SourceID: s.playID, SourceRevision: revision, Item: s.public.Item, Options: s.opts, ManualSubtitle: s.manualSubtitle, requireCurrent: requireCurrent}, nil
}

// isCurrentStartedSource checks a session snapshot against the current owner.
func (b *Broker) isCurrentStartedSource(s *brokerSession) bool {
	return !s.live && !s.queued && !s.outgoing && s.format != "" &&
		b.owners.isCurrent("broker", s.public.ViewerID, s.clientID, s.public.Item, s.playbackID, s.playID)
}

func (s *brokerSession) matchesMediaSource(handle string, defaultSource bool) bool {
	if defaultSource {
		return s.versionHandle == "" && s.detailSource == ""
	}
	if handle == "" {
		return true
	}
	handle = normalizeVersionHandle(handle)
	return handle != "" && (handle == s.versionHandle || handle == s.detailSource)
}

// enqueueSubtitleWork performs no network or SQL. It runs once per source generation of a broker
// session after accepted playing telemetry; a full worker window defers to the
// next report. Source lifetime fencing belongs to the worker's exact lease.
func (b *Broker) enqueueSubtitleWork(s *brokerSession) {
	b.startSubtitleWork(s, frontend.SessionAccess{Viewer: &core.Viewer{ID: s.public.ViewerID}, Device: s.public.Device, Protocol: s.public.Protocol}, "", nil)
}

const startupSubtitleWait = 300 * time.Millisecond

// PreferredSubtitleAtStart waits briefly for the shared worker. The worker
// keeps its own session lifetime and quota if the response has to leave first.
func (b *Broker) PreferredSubtitleAtStart(ctx context.Context, a frontend.SessionAccess, id, revision string) (core.StreamInfo, bool) {
	if ctx.Err() != nil || a.Viewer == nil || a.Device.ID == "" || revision == "" || b.deps.OpenSubtitle == nil {
		return core.StreamInfo{}, false
	}
	b.mu.Lock()
	live := b.sessions[id]
	var s brokerSession
	if live != nil && !live.live && !live.queued && !live.manualSubtitle && live.format != "" &&
		live.public.ViewerID == a.Viewer.ID && live.public.Device.ID == a.Device.ID && live.public.Protocol == a.Protocol {
		s = *live
	}
	b.mu.Unlock()
	if s.autoSubtitleIdentity == nil {
		return core.StreamInfo{}, false
	}
	wait, cancel := context.WithTimeout(ctx, startupSubtitleWait)
	defer cancel()
	result := make(chan core.StreamInfo, 1)
	if !b.startSubtitleWork(&s, a, revision, result) {
		return core.StreamInfo{}, false
	}
	select {
	case track, ok := <-result:
		if !ok || wait.Err() != nil {
			return core.StreamInfo{}, false
		}
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.sessions[id] != live || live.autoSubtitleIdentity != s.autoSubtitleIdentity || live.playID != s.playID || live.manualSubtitle {
			return core.StreamInfo{}, false
		}
		live.startupSubtitleID = track.ExternalURL
		track.ExternalURL = ""
		// The encoder can already be rendering a fallback track. Keep its
		// selection in that case and offer the sidecar in the inventory.
		if !live.decision.BurnSubtitles {
			track.Default = true
			// The client's echo of the answer's default is routine telemetry.
			live.opts.SubtitleStream = track.Index
		}
		return track, true
	case <-wait.Done():
		return core.StreamInfo{}, false
	}
}

func (b *Broker) startSubtitleWork(s *brokerSession, access frontend.SessionAccess, revision string, result chan core.StreamInfo) bool {
	if b.deps.OnActualPlaying == nil {
		return false
	}
	atStart := result != nil
	epoch := uint64(1)
	if source, ok := b.deps.Playback.(interface{ SubtitleSourceEpoch(string) uint64 }); ok {
		epoch = source.SubtitleSourceEpoch(s.playID)
	}
	b.mu.Lock()
	current := b.sessions[s.public.ID]
	if b.closed || current == nil || current.autoSubtitleIdentity == nil || current.autoSubtitleIdentity != s.autoSubtitleIdentity || current.playID != s.playID || current.public.StartedAt != s.public.StartedAt || current.autoSubtitleQueued || epoch == 0 || current.autoSubtitleEpoch == epoch || (atStart && current.subtitleStartEpoch == epoch) || b.autoSubtitleRunning >= 2 {
		b.mu.Unlock()
		return false
	}
	ctx, cancel := context.WithCancel(context.Background())
	current.autoSubtitleQueued = true
	if atStart {
		current.subtitleStartEpoch = epoch
	} else {
		current.autoSubtitleEpoch = epoch
	}
	current.autoSubtitleCancel = cancel
	b.autoSubtitleRunning++
	b.autoSubtitleWG.Add(1)
	b.mu.Unlock()
	go func() {
		defer b.autoSubtitleWG.Done()
		if atStart {
			defer close(result)
		}
		defer cancel()
		defer func() {
			b.mu.Lock()
			b.autoSubtitleRunning--
			if live := b.sessions[s.public.ID]; live == current {
				live.autoSubtitleQueued = false
			}
			b.mu.Unlock()
		}()
		snapshot, err := b.currentSubtitleSession(ctx, access, s.public.ID, atStart, !atStart && revision != "")
		if err == nil && snapshot.SourceID == s.playID && (revision == "" || snapshot.SourceRevision == revision) {
			if atStart {
				snapshot.OnStartTrack = func(track core.StreamInfo) {
					result <- copyStream(track)
				}
			}
			b.deps.OnActualPlaying(ctx, b, snapshot)
		}
	}()
	return true
}
