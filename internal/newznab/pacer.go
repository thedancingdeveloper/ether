package newznab

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// MaxRequestsPerMinuteLimit is the highest per-indexer request pacing the
	// config accepts.
	MaxRequestsPerMinuteLimit = 600

	// maxBackgroundPaceWait bounds how long a background request may wait in
	// the pacer. A background caller whose turn would come later is refused
	// at once with core.ErrIndexerHostBusy, and one pushed back past the
	// bound by higher-priority work gives up with the same error. Neither
	// reaches the breaker.
	maxBackgroundPaceWait = 8 * time.Second

	// minPaceDeadlineHeadroom is the least time a background request must
	// still have before ctx's deadline when its turn comes.
	minPaceDeadlineHeadroom = 5 * time.Second
)

// PacedBusyError refuses a background request for which the indexer's
// request pacing has no free turn within the wait bound. It wraps
// core.ErrIndexerHostBusy, and RetryAfter says when a turn is likely free,
// so a background caller can wait for it instead of rescheduling blindly.
type PacedBusyError struct {
	RetryAfter time.Duration
}

func (e *PacedBusyError) Error() string {
	return core.ErrIndexerHostBusy.Error() + " (request pacing)"
}

func (e *PacedBusyError) Unwrap() error { return core.ErrIndexerHostBusy }

// PacedRetryAfter reports the retry hint of a request pacing refusal.
func PacedRetryAfter(err error) (time.Duration, bool) {
	var pe *PacedBusyError
	if errors.As(err, &pe) {
		return pe.RetryAfter, true
	}
	return 0, false
}

// paceClass orders waiters: a lower class is always sent first.
type paceClass int

const (
	// paceForeground is interactive and playback work. It is never refused
	// for queueing and waits at most one interval behind other foreground
	// requests, whatever background work is queued.
	paceForeground paceClass = iota
	// paceGrab is a background NZB or torrent download. It goes ahead of
	// background searches: a download is what feeds validation, and a
	// search whose candidates can never be fetched is wasted.
	paceGrab
	// paceSearch is every other background request.
	paceSearch
	paceClasses
)

type paceWaiter struct {
	class   paceClass
	ready   chan struct{}
	granted bool // under pacer.mu
}

// pacer spaces outbound requests to one indexer at least interval apart so
// a strict short-window rate limit is never tripped. Waiting requests are
// sent by class (foreground, then downloads, then background searches) and
// first come, first served within a class. A zero interval makes wait a
// no-op.
type pacer struct {
	mu       sync.Mutex
	interval time.Duration
	last     time.Time // when the most recent departure was granted
	queue    [paceClasses][]*paceWaiter
	timer    *time.Timer // armed while anyone waits
}

// setRate reconfigures the pacer for perMinute requests per minute;
// perMinute <= 0 disables pacing and lets every waiter go.
func (p *pacer) setRate(perMinute int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if perMinute <= 0 {
		p.interval = 0
		for cls := range p.queue {
			for _, w := range p.queue[cls] {
				w.granted = true
				close(w.ready)
			}
			p.queue[cls] = nil
		}
		if p.timer != nil {
			p.timer.Stop()
			p.timer = nil
		}
		return
	}
	// Round up: a truncated interval would fit perMinute+1 requests in a
	// minute.
	p.interval = (time.Minute + time.Duration(perMinute) - 1) / time.Duration(perMinute)
	if p.timer != nil {
		// Re-arm for the new spacing.
		p.timer.Stop()
		p.timer = nil
		p.armLocked(time.Now())
	}
}

// queuedAheadLocked counts waiters that will be sent before a new waiter of
// class cls.
func (p *pacer) queuedAheadLocked(cls paceClass) int {
	n := 0
	for c := paceClass(0); c <= cls; c++ {
		n += len(p.queue[c])
	}
	return n
}

func (p *pacer) waitingLocked() bool {
	for cls := range p.queue {
		if len(p.queue[cls]) > 0 {
			return true
		}
	}
	return false
}

// wait blocks until the caller may send. Foreground callers wait their turn
// unless ctx ends first or the turn falls after ctx's deadline. Background
// callers (grabs and searches) are refused with core.ErrIndexerHostBusy when
// their turn is more than maxBackgroundPaceWait away or would leave less
// than headroom before ctx's deadline, and give up with the same error when
// higher-priority work pushes them past either bound. A waiter that leaves
// gives its place back; departures stay at least interval apart.
func (p *pacer) wait(ctx context.Context, cls paceClass, headroom time.Duration) error {
	p.mu.Lock()
	if p.interval <= 0 {
		p.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return err
	}
	now := time.Now()
	free := p.last.Add(p.interval)
	if !p.waitingLocked() && !now.Before(free) {
		p.last = now
		p.mu.Unlock()
		return nil
	}
	if free.Before(now) {
		free = now
	}
	turn := free.Add(time.Duration(p.queuedAheadLocked(cls)) * p.interval)
	var giveUp time.Time
	dl, hasDL := ctx.Deadline()
	if cls != paceForeground {
		headroom = max(headroom, minPaceDeadlineHeadroom)
		giveUp = now.Add(maxBackgroundPaceWait)
		if hasDL {
			if limit := dl.Add(-headroom); limit.Before(giveUp) {
				giveUp = limit
			}
		}
		if turn.After(giveUp) {
			retry := max(p.interval, turn.Sub(giveUp))
			p.mu.Unlock()
			return &PacedBusyError{RetryAfter: retry}
		}
	} else if hasDL && turn.After(dl) {
		p.mu.Unlock()
		return context.DeadlineExceeded
	}
	w := &paceWaiter{class: cls, ready: make(chan struct{})}
	p.queue[cls] = append(p.queue[cls], w)
	p.armLocked(now)
	p.mu.Unlock()

	var giveUpC <-chan time.Time
	if !giveUp.IsZero() {
		t := time.NewTimer(time.Until(giveUp))
		defer t.Stop()
		giveUpC = t.C
	}
	select {
	case <-w.ready:
		return nil
	case <-ctx.Done():
		if p.leave(w) {
			return nil
		}
		return ctx.Err()
	case <-giveUpC:
		if p.leave(w) {
			return nil
		}
		return &PacedBusyError{RetryAfter: p.retryHint()}
	}
}

// retryHint is the interval, the earliest a pushed-back waiter could hope
// for a turn.
func (p *pacer) retryHint() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return max(p.interval, time.Millisecond)
}

// leave takes w out of the queue. It reports true when w was granted a
// departure meanwhile; the caller may then go ahead.
func (p *pacer) leave(w *paceWaiter) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if w.granted {
		return true
	}
	q := p.queue[w.class]
	for i, x := range q {
		if x == w {
			p.queue[w.class] = append(q[:i:i], q[i+1:]...)
			break
		}
	}
	return false
}

// armLocked schedules the next grant while anyone waits.
func (p *pacer) armLocked(now time.Time) {
	if p.timer != nil || !p.waitingLocked() {
		return
	}
	d := p.last.Add(p.interval).Sub(now)
	if d < 0 {
		d = 0
	}
	p.timer = time.AfterFunc(d, p.fire)
}

// fire grants the next departure to the first waiter of the lowest class.
func (p *pacer) fire() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.timer = nil
	if p.interval <= 0 {
		return
	}
	now := time.Now()
	if now.Before(p.last.Add(p.interval)) {
		p.armLocked(now)
		return
	}
	for cls := range p.queue {
		if len(p.queue[cls]) == 0 {
			continue
		}
		w := p.queue[cls][0]
		p.queue[cls][0] = nil
		p.queue[cls] = p.queue[cls][1:]
		w.granted = true
		close(w.ready)
		p.last = now
		break
	}
	p.armLocked(now)
}

// paceClassFor returns the pacer class of a request made under ctx.
func paceClassFor(ctx context.Context) paceClass {
	if !backgroundSearch(ctx) {
		return paceForeground
	}
	if grab, _ := ctx.Value(paceGrabKey{}).(bool); grab {
		return paceGrab
	}
	return paceSearch
}

type paceGrabKey struct{}

// withPaceGrab marks ctx's requests as downloads for the pacer.
func withPaceGrab(ctx context.Context) context.Context {
	return context.WithValue(ctx, paceGrabKey{}, true)
}

// paceHeadroom is the time a background request must still have before its
// deadline when its pacer turn comes: its adaptive timeout, and at least half
// the request ceiling. A paced request is never sent with less time than an
// unpaced one would be cut off at, so a pacer wait cannot turn into a
// timeout the breaker counts.
func (c *Client) paceHeadroom(ctx context.Context) time.Duration {
	ceiling := c.requestTimeout()
	return max(ceiling/2, c.searchBreaker(ctx).timeout(ceiling, c.adaptiveFloor()))
}
