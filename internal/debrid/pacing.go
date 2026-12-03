package debrid

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/lru"
)

const (
	blockedHashTTL           = 7 * 24 * time.Hour
	defaultRDAddSpacing      = 20 * time.Second
	rdAddDeclineRecentWindow = 2 * time.Hour
	rdAddDeclineRecords      = 32
	rdAddDeclineRecordsMax   = 256
)

var defaultRDAddHoldSteps = [...]time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour}

type accountPaces struct {
	mu         sync.Mutex
	accounts   map[[32]byte]*accountPacer
	onPause    func(*accountPacer, time.Time)
	onAddPause func(*accountPacer, time.Time)
	share      func(int) int
	answers    *answerStore
}

func (r *accountPaces) forAccount(kind, key string, now func() time.Time) *accountPacer {
	id := sha256.Sum256([]byte(kind + "\x00" + key))
	identity := hex.EncodeToString(id[:])
	if now == nil {
		now = time.Now
	}
	if r == nil {
		return &accountPacer{identity: identity, kind: kind, now: now}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.accounts == nil {
		r.accounts = make(map[[32]byte]*accountPacer)
	}
	if r.accounts[id] == nil {
		r.accounts[id] = &accountPacer{identity: identity, kind: kind, now: now, answers: r.answers, onPause: r.onPause, onAddPause: r.onAddPause, share: r.share}
	}
	return r.accounts[id]
}

type accountPacer struct {
	mu                                sync.Mutex
	adds, other                       []time.Time
	waiting, foreground, background   int
	until, lastLimited                time.Time
	addUntil, lastAdd, lastAddDecline time.Time
	addDeclines                       []rdAddDecline
	addSpacing                        time.Duration
	addHoldLevel                      int
	addHoldSteps                      []time.Duration
	strikes                           int
	generation                        uint64
	identity, kind                    string
	now                               func() time.Time
	answers                           *answerStore
	learned                           *lru.Cache[answerKey, learnedAnswer]
	acquiring                         map[string]chan struct{}
	api                               APICallStats
	onPause                           func(*accountPacer, time.Time)
	onAddPause                        func(*accountPacer, time.Time)
	share                             func(int) int
}

// rdAddDecline is a declined hash and the time of its first decline.
type rdAddDecline struct {
	hash string
	at   time.Time
}

type pacedProvider interface {
	accountPace() *accountPacer
}

func lowPriority(ctx context.Context) bool {
	previous, _ := core.NextEpisodePreparation(ctx)
	return previous != 0 || core.IsSpeculative(ctx) || core.SpeculativeIndexerWork(ctx) || core.IsBackgroundCheck(ctx) || isAnalysisRead(ctx)
}

func mayTrialAdd(ctx context.Context) bool {
	if !lowPriority(ctx) {
		return true
	}
	_, playing := core.NextEpisodePreparation(ctx)
	return playing != nil && !core.IsBackgroundCheck(ctx) && !isAnalysisRead(ctx) && playing()
}

func (p *accountPacer) reserve(ctx context.Context, add bool) (uint64, func(), error) {
	p.mu.Lock()
	background := lowPriority(ctx)
	if background {
		defer p.mu.Unlock()
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		now := time.Now()
		if add && now.Before(p.addUntil) {
			return 0, nil, errRDAddPaused
		}
		if p.waiting > 0 || p.foreground > 0 || p.background > 0 || now.Before(p.until) || !p.window(now, add, true).IsZero() {
			return 0, nil, core.ErrBudgetExhausted
		}
		p.background++
		return p.generation, func() {
			p.mu.Lock()
			p.background--
			p.mu.Unlock()
		}, nil
	}
	p.waiting++
	defer func() {
		p.waiting--
		p.mu.Unlock()
	}()
	for {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		now := time.Now()
		if add && now.Before(p.addUntil) {
			return 0, nil, errRDAddPaused
		}
		next := p.until
		var deferred error
		if !now.Before(next) {
			if add && p.addSpacing > 0 {
				deferred = core.ErrDebridAddPaced
			}
			next = p.window(now, add, false)
			if next.IsZero() {
				p.foreground++
				return p.generation, func() {
					p.mu.Lock()
					p.foreground--
					p.mu.Unlock()
				}, nil
			}
		}
		if deferred == nil {
			deferred = p.throttleError()
		}
		if deadline, ok := core.DebridPlaybackDeadline(ctx); ok && !next.Before(deadline) {
			return 0, nil, deferred
		}
		p.mu.Unlock()
		err := sleep(ctx, time.Until(next))
		p.mu.Lock()
		if errors.Is(err, context.DeadlineExceeded) {
			return 0, nil, deferred
		}
		if err != nil {
			return 0, nil, err
		}
	}
}

// window reserves a request or returns the earliest free slot. The total
// budget is 132/min against Real-Debrid's documented 250/min. Background
// calls can use at most a third of either budget, leaving the rest for Play.
func (p *accountPacer) window(now time.Time, add, background bool) time.Time {
	times, limit := &p.other, 120
	if add {
		times, limit = &p.adds, 12
	}
	spacing := p.addSpacing
	if p.share != nil {
		accountLimit := limit
		limit = p.share(limit)
		if add && limit > 0 {
			// Scale each node's spacing to its share of the account's add budget.
			spacing *= time.Duration((accountLimit + limit - 1) / limit)
		}
	}
	if add {
		if next := p.lastAdd.Add(spacing); spacing > 0 && !p.lastAdd.IsZero() && now.Before(next) {
			return next
		}
	}
	if background {
		limit /= 3
		if limit == 0 {
			return now.Add(time.Minute)
		}
	}
	for len(*times) > 0 && !now.Before((*times)[0].Add(time.Minute)) {
		*times = (*times)[1:]
	}
	if n := len(*times); n >= limit {
		return (*times)[n-limit].Add(time.Minute)
	}
	*times = append(*times, now)
	if add {
		p.lastAdd = now
	}
	return time.Time{}
}

// configureRDAdds applies the Real-Debrid add-only policy to this account.
// Tests may supply short hold steps; production uses the fixed escalation.
func (p *accountPacer) configureRDAdds(spacing time.Duration, holdSteps []time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.addSpacing = max(time.Duration(0), spacing)
	if holdSteps != nil {
		p.addHoldSteps = append(p.addHoldSteps[:0], holdSteps...)
	}
}

// noteRDAddDecline reports whether this decline follows another recent one.
// The first isolated answer remains a release verdict. Later answers are
// treated as a possible account hold and escalate the add-only pause.
// A hash declined again within the window of its own first decline is
// answered as held but neither renews the window nor escalates: it says
// nothing new about the account. Declined again after that window, it is a
// release verdict like an isolated decline. When the record is full, the
// entries whose window has passed are returned as finalised, for the caller
// to record their verdicts; entries still in their window are kept.
func (p *accountPacer) noteRDAddDecline(now time.Time, hash string) (bool, time.Time, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i := slices.IndexFunc(p.addDeclines, func(d rdAddDecline) bool { return hash != "" && d.hash == hash }); i >= 0 {
		if now.Sub(p.addDeclines[i].at) <= rdAddDeclineRecentWindow {
			return true, time.Time{}, nil
		}
		p.addDeclines = slices.Delete(p.addDeclines, i, i+1)
		return false, time.Time{}, nil
	}
	var finalised []string
	if hash != "" {
		if len(p.addDeclines) >= rdAddDeclineRecords {
			p.addDeclines = slices.DeleteFunc(p.addDeclines, func(d rdAddDecline) bool {
				if now.Sub(d.at) > rdAddDeclineRecentWindow {
					finalised = append(finalised, d.hash)
					return true
				}
				return false
			})
			if len(p.addDeclines) >= rdAddDeclineRecordsMax {
				p.addDeclines = slices.Delete(p.addDeclines, 0, 1)
			}
		}
		p.addDeclines = append(p.addDeclines, rdAddDecline{hash: hash, at: now})
	}
	if p.lastAddDecline.IsZero() || now.Sub(p.lastAddDecline) > rdAddDeclineRecentWindow {
		p.lastAddDecline = now
		p.addHoldLevel = 0
		return false, time.Time{}, finalised
	}
	p.lastAddDecline = now
	steps := p.addHoldSteps
	if len(steps) == 0 {
		steps = defaultRDAddHoldSteps[:]
	}
	if len(steps) == 0 {
		return true, p.addUntil, finalised
	}
	delay := steps[min(p.addHoldLevel, len(steps)-1)]
	p.addHoldLevel = min(p.addHoldLevel+1, len(steps)-1)
	if until := now.Add(delay); until.After(p.addUntil) {
		p.addUntil = until
	}
	return true, p.addUntil, finalised
}

func (p *accountPacer) applyAddPause(until time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if until.After(p.addUntil) {
		p.addUntil = until
	}
}

func (p *accountPacer) throttle(generation uint64, delay time.Duration) time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if generation == p.generation {
		p.generation++
		// Success on a read says nothing about a throttled add endpoint.
		// Decay the escalation only after a sustained quiet period.
		if now.Sub(p.lastLimited) > 10*time.Minute {
			p.strikes = 0
		}
		p.lastLimited = now
		p.strikes = min(p.strikes+1, 5)
		if delay <= 0 {
			delay = min(2*time.Minute, 8*time.Second<<(p.strikes-1))
		}
	}
	// An older in-flight request may carry a longer explicit Retry-After.
	if next := now.Add(delay); delay > 0 && next.After(p.until) {
		p.until = next
		return next
	}
	return time.Time{}
}

func (p *accountPacer) applyPause(until time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if until.After(p.until) {
		p.until = until
		p.generation++
	}
}

func (p *accountPacer) retryAt() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.until
}

func (p *accountPacer) cooldownFor(ctx context.Context) error {
	until := p.retryAt()
	if deadline, ok := core.DebridPlaybackDeadline(ctx); ok && time.Now().Before(until) && !until.Before(deadline) {
		return p.throttleError()
	}
	return nil
}

func (p *accountPacer) throttleError() error {
	label, _ := kindLabel(p.kind)
	if label == "" {
		label = "The debrid provider"
	}
	return &core.DebridThrottleError{Provider: label}
}

func pacedCall[T any](ctx context.Context, p *accountPacer, r apiRequest, add bool, request func(context.Context, apiRequest) (T, error)) (T, error) {
	var zero T
	r.pace, r.paced = p, true
	if _, bounded := core.DebridPlaybackDeadline(ctx); !bounded {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, providerOpTimeout)
		defer cancel()
	}
	for {
		if add && !mayTrialAdd(ctx) {
			return zero, errBackgroundUndecided
		}
		generation, release, err := p.reserve(ctx, add)
		if err != nil {
			if r.retry && errors.Is(err, core.ErrDebridAddPaced) {
				return zero, p.throttleError() // this call already received a provider 429
			}
			return zero, err
		}
		var delay time.Duration
		r.retryDelay = &delay
		value, err := request(ctx, r)
		if !errors.Is(err, ErrRateLimited) {
			release()
			return value, err
		}
		var httpLimit *rateLimitError
		if !errors.As(err, &httpLimit) {
			p.noteLimit(false)
		}
		until := p.throttle(generation, delay)
		release()
		if !until.IsZero() && p.onPause != nil {
			p.onPause(p, until)
		}
		if core.IndexerPurpose(ctx) == core.IndexerPurposeTest {
			return value, err
		}
		if lowPriority(ctx) {
			return zero, core.ErrBudgetExhausted
		}
		if r.retry {
			return zero, p.throttleError()
		}
		r.retry = true
		// A provider refusal has no admitted mutation. The next actual
		// attempt must acquire a fresh token after the shared cooldown.
	}
}
