package sessions

import (
	"context"
	"time"
)

const webDAVRangeIdleTimeout = 10 * time.Second

func (b *Broker) expireWebDAVSessions() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	now := b.deps.Now()
	var idle []string
	for binding, entry := range b.lazySessions {
		if entry.idleSince.IsZero() {
			continue
		}
		if b.sessions[entry.id] == nil {
			delete(b.lazySessions, binding)
		} else if len(b.lazyTransfers[entry.id]) == 0 && now.Sub(entry.idleSince) >= webDAVRangeIdleTimeout {
			idle = append(idle, binding)
		}
	}
	b.mu.Unlock()
	for _, binding := range idle {
		b.expireWebDAVSession(binding)
	}
}

func (b *Broker) expireWebDAVSession(binding string) {
	// A new range holds this gate from session lookup through transfer
	// registration. Retirement must either win before lookup or see the read.
	unlock, ok := b.gates.TryAcquire("lazy/" + binding)
	if !ok {
		return
	}
	defer unlock()
	b.mu.Lock()
	entry := b.lazySessions[binding]
	s := b.sessions[entry.id]
	if b.closed || s == nil || entry.idleSince.IsZero() || len(b.lazyTransfers[entry.id]) != 0 || b.deps.Now().Sub(entry.idleSince) < webDAVRangeIdleTimeout {
		b.mu.Unlock()
		return
	}
	owner := ownerGateKey(s.public.ViewerID, s.clientID)
	b.mu.Unlock()
	unlockOwner, ok := b.gates.TryAcquire(owner)
	if !ok {
		return
	}
	defer unlockOwner()
	ctx, cancel := context.WithTimeout(context.Background(), b.lazyCleanupWait)
	defer cancel()
	if err := b.stopLocked(ctx, s); err != nil {
		if b.deps.OnEventError != nil {
			b.deps.OnEventError(err)
		}
		return
	}
	b.mu.Lock()
	delete(b.lazySessions, binding)
	b.mu.Unlock()
}
