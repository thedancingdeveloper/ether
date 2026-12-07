package newznab

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// MaxRequestsPerMinuteLimit is the highest per-indexer request pacing the
	// config accepts.
	MaxRequestsPerMinuteLimit = 600

	// maxBackgroundPaceWait bounds how far ahead background requests may queue
	// in the pacer. Excess background callers fail fast with ErrIndexerHostBusy
	// without advancing next, preventing cancelled-slot drift, 30s search
	// ceiling timeouts, and false breaker trips.
	maxBackgroundPaceWait = 8 * time.Second

	// minPaceDeadlineHeadroom ensures we never reserve a departure slot that
	// leaves too little time before ctx's deadline to complete the HTTP call.
	minPaceDeadlineHeadroom = 5 * time.Second
)

// pacer spaces outbound requests to one indexer by a fixed interval so a
// strict short-window rate limit is never tripped. A zero interval makes
// wait a no-op.
type pacer struct {
	mu       sync.Mutex
	interval time.Duration
	next     time.Time // earliest departure for the next request
}

// setRate reconfigures the pacer for perMinute requests per minute;
// perMinute <= 0 disables pacing.
func (p *pacer) setRate(perMinute int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if perMinute <= 0 {
		p.interval, p.next = 0, time.Time{}
		return
	}
	p.interval = time.Minute / time.Duration(perMinute)
}

// wait blocks until the caller may send, reserving a departure slot. It
// returns ctx's error at once if ctx ends first, giving the slot back when
// nobody queued behind it.
func (p *pacer) wait(ctx context.Context, now func() time.Time) error {
	p.mu.Lock()
	if p.interval <= 0 {
		p.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		p.mu.Unlock()
		return err
	}
	t := now()
	slot := p.next
	if slot.Before(t) {
		slot = t
	}
	d := slot.Sub(t)
	bg := backgroundSearch(ctx)
	if bg && d > maxBackgroundPaceWait {
		p.mu.Unlock()
		return core.ErrIndexerHostBusy
	}
	if dl, ok := ctx.Deadline(); ok {
		if bg && slot.Add(minPaceDeadlineHeadroom).After(dl) {
			p.mu.Unlock()
			return core.ErrIndexerHostBusy
		}
		if slot.After(dl) {
			p.mu.Unlock()
			return context.DeadlineExceeded
		}
	}
	reserved := slot.Add(p.interval)
	p.next = reserved
	p.mu.Unlock()
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		p.mu.Lock()
		if p.next.Equal(reserved) {
			p.next = slot
		}
		p.mu.Unlock()
		return ctx.Err()
	}
}
