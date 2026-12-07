package usenet

import (
	"sync"
	"time"
)

const (
	// statStallWindow is how long a mid-batch STAT stall counts towards a
	// step-down of the pipeline limit.
	statStallWindow = 5 * time.Minute
	// statStallsToFirstStep and statStallsToSequential are the stalls needed
	// within statStallWindow to drop from the default depth to 16, and from
	// 16 to sequential. One transient timeout never changes the limit.
	statStallsToFirstStep  = 2
	statStallsToSequential = 3
	// statRecoveryCooldown is how long a lowered limit holds before the pool
	// probes one stage back up.
	statRecoveryCooldown = 10 * time.Minute

	// prefetchStatFanout caps the connections one StatStream call uses at
	// prefetch priority, so concurrent validators cannot saturate the pool.
	prefetchStatFanout = 4
)

// statLimiter tracks mid-batch STAT stalls and decides when the pool's
// pipeline limit steps down and when it probes back up.
type statLimiter struct {
	mu        sync.Mutex
	now       func() time.Time
	stalls    []time.Time
	changedAt time.Time // last step down or probe
	probing   bool      // limit was just raised; a stall drops it at once
}

func (l *statLimiter) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

// noteStall records a mid-batch stall at the learned limit and returns the
// limit to use next (equal to learned when no step-down is due).
func (l *statLimiter) noteStall(learned int) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock()
	if learned <= 1 {
		return 1
	}
	kept := l.stalls[:0]
	for _, t := range l.stalls {
		if now.Sub(t) < statStallWindow {
			kept = append(kept, t)
		}
	}
	l.stalls = append(kept, now)
	need := statStallsToFirstStep
	if learned <= 16 {
		need = statStallsToSequential
	}
	if !l.probing && len(l.stalls) < need {
		return learned
	}
	l.stalls = l.stalls[:0]
	l.probing = false
	l.changedAt = now
	return stepDownStatPipelineLimit(learned)
}

// recover returns a raised limit once a lowered one has held for the
// cooldown, or learned unchanged.
func (l *statLimiter) recover(learned int) int {
	if learned >= defaultStatPipelineLimit {
		return learned
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.clock()
	if l.changedAt.IsZero() || now.Sub(l.changedAt) < statRecoveryCooldown {
		return learned
	}
	l.changedAt = now
	l.probing = true
	l.stalls = l.stalls[:0]
	if learned < 16 {
		return 16
	}
	return defaultStatPipelineLimit
}

// noteClean ends a probe after a pipelined batch at the raised limit
// completed.
func (l *statLimiter) noteClean(depth int) {
	if depth <= 1 {
		return
	}
	l.mu.Lock()
	l.probing = false
	l.mu.Unlock()
}
