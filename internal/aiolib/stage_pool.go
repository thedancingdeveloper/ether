package aiolib

import (
	"context"
	"sync"
	"time"
)

// stagePoolRecheck bounds how long a waiter sleeps before re-reading a
// dynamic limit that may have grown without any slot being released.
const stagePoolRecheck = 250 * time.Millisecond

// stagePool is a counting semaphore whose limit is read on every admission,
// so it follows live Usenet capacity and playback state. Jobs that hold a
// downloaded NZB wait here (bounded backpressure) for a Usenet validation
// slot; the search stage never holds one.
type stagePool struct {
	limit func() int

	mu      sync.Mutex
	inUse   int
	waiting int
	notify  chan struct{}
}

func newStagePool(limit func() int) *stagePool {
	return &stagePool{limit: limit, notify: make(chan struct{})}
}

// acquire blocks until a slot is free or ctx ends. The returned release is
// safe to call more than once.
func (p *stagePool) acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.waiting++
	for {
		if p.inUse < max(1, p.limit()) {
			p.waiting--
			p.inUse++
			p.mu.Unlock()
			var once sync.Once
			return func() { once.Do(p.release) }, nil
		}
		ch := p.notify
		p.mu.Unlock()
		t := time.NewTimer(stagePoolRecheck)
		select {
		case <-ctx.Done():
			t.Stop()
			p.mu.Lock()
			p.waiting--
			p.mu.Unlock()
			return nil, ctx.Err()
		case <-ch:
		case <-t.C:
		}
		t.Stop()
		p.mu.Lock()
	}
}

func (p *stagePool) release() {
	p.mu.Lock()
	p.inUse--
	close(p.notify)
	p.notify = make(chan struct{})
	p.mu.Unlock()
}

// stats reports slots held and jobs queued for a slot.
func (p *stagePool) stats() (inUse, waiting int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inUse, p.waiting
}
