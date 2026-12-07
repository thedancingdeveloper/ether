package newznab

import (
	"context"
	"net"
	"net/url"
	"strings"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
)

// DefaultMaxPerHost bounds concurrent requests to any single indexer origin
// (scheme://host:port), so a shared proxy such as Prowlarr, Jackett or
// FlareSolverr with dozens of configured feeds is not hit with an unbounded
// burst (and upstream indexers with 1 req/s caps like omgwtfnzbs are not
// pushed into rate-limit bans) while still feeding background validation
// queues (11 background slots + 1 reserved for interactive/playback).
const DefaultMaxPerHost = 12

// HostLimiter bounds in-flight HTTP requests per origin (scheme://host:port).
// Idle host entries are dropped once their last holder or waiter leaves.
type HostLimiter struct {
	limit int
	mu    sync.Mutex
	hosts map[string]*hostGate
}

type hostGate struct {
	sem        chan struct{}
	background chan struct{}
	indexers   map[string]int // background holders and waiters per indexer
	refs       int
}

// NewHostLimiter returns a per-host concurrency limiter. limit == 0 uses
// DefaultMaxPerHost; limit < 0 disables limiting.
func NewHostLimiter(limit int) *HostLimiter {
	if limit == 0 {
		limit = DefaultMaxPerHost
	}
	return &HostLimiter{limit: limit}
}

// Acquire claims one slot for rawURL's origin. Background requests queue at
// the origin's background ceiling, max(1, limit-1), until ctx ends, so the
// final slot stays free for interactive and playback searches. One indexer
// may hold or queue up to that ceiling of background requests; a further
// one is refused with core.ErrIndexerHostBusy rather than queued.
// The returned release func is safe to call more than once.
func (l *HostLimiter) Acquire(ctx context.Context, rawURL, indexerID string) (func(), error) {
	if l == nil || l.limit < 0 {
		return func() {}, nil
	}
	key := hostKey(rawURL)
	if key == "" {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	background := backgroundSearch(ctx)
	l.mu.Lock()
	if l.hosts == nil {
		l.hosts = make(map[string]*hostGate)
	}
	g := l.hosts[key]
	if g == nil {
		g = &hostGate{
			sem: make(chan struct{}, l.limit),
			// Background work alone cannot fill the final Play slot.
			background: make(chan struct{}, max(1, l.limit-1)),
			indexers:   make(map[string]int),
		}
		l.hosts[key] = g
	}
	if background {
		if g.indexers[indexerID] >= cap(g.background) {
			l.mu.Unlock()
			return nil, core.ErrIndexerHostBusy
		}
		g.indexers[indexerID]++
	}
	g.refs++
	l.mu.Unlock()

	deref := func() {
		l.mu.Lock()
		if background {
			if g.indexers[indexerID]--; g.indexers[indexerID] <= 0 {
				delete(g.indexers, indexerID)
			}
		}
		g.refs--
		if g.refs == 0 {
			delete(l.hosts, key)
		}
		l.mu.Unlock()
	}

	if background {
		select {
		case g.background <- struct{}{}:
		case <-ctx.Done():
			deref()
			return nil, ctx.Err()
		}
	}
	select {
	case g.sem <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-g.sem
				if background {
					<-g.background
				}
				deref()
			})
		}, nil
	case <-ctx.Done():
		if background {
			<-g.background
		}
		deref()
		return nil, ctx.Err()
	}
}

func hostKey(rawURL string) string {
	raw := strings.TrimSpace(rawURL)
	if raw == "" {
		return ""
	}
	if len(raw) >= len("stremio://") && strings.EqualFold(raw[:len("stremio://")], "stremio://") {
		raw = "https://" + raw[len("stremio://"):]
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	return scheme + "://" + net.JoinHostPort(host, port)
}

type heldHostKey struct{}

// acquireHost claims one slot on c.hosts for rawURL unless ctx already holds a
// slot for the same normalized origin.
func (c *Client) acquireHost(ctx context.Context, rawURL string) (context.Context, func(), error) {
	// Pace before taking a host slot so a waiting request never holds one.
	if err := c.pace.wait(ctx, c.now); err != nil {
		return ctx, nil, err
	}
	key := hostKey(rawURL)
	if key == "" || c.hosts == nil {
		return ctx, func() {}, nil
	}
	if held, _ := ctx.Value(heldHostKey{}).(string); held == key {
		return ctx, func() {}, nil
	}
	release, err := c.hosts.Acquire(ctx, rawURL, c.indexerID())
	if err != nil {
		return ctx, nil, err
	}
	return context.WithValue(ctx, heldHostKey{}, key), release, nil
}
