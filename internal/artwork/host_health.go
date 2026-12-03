package artwork

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sort"
	"time"
)

// hostFailingWindow is how long a host's last failure keeps it on the
// console's Health card when nothing has been fetched from it since.
const hostFailingWindow = 30 * time.Minute

// maxHealthHosts bounds the per-host table; artwork comes from a handful of
// hosts (TMDB and the plugins' image CDNs).
const maxHealthHosts = 32

// hostHealth is the recent fetch outcome of one artwork host.
type hostHealth struct {
	lastOK   time.Time
	lastFail time.Time
	failures int
	err      string
	loopback string
}

// HostHealth is one image host that has been failing, as the console's
// Health card shows it.
type HostHealth struct {
	Host        string    `json:"host"`
	Failures    int       `json:"failures"`
	LastError   string    `json:"lastError"`
	LastFailure time.Time `json:"lastFailure"`
	LastSuccess time.Time `json:"lastSuccess,omitzero"`
	// Loopback is the loopback or unspecified address the host's name
	// resolved to. A DNS resolver that answers 127.0.0.1 for a blocked name
	// sends every fetch back to this server, which refuses it.
	Loopback string `json:"loopback,omitempty"`
}

// noteHost records the outcome of one origin fetch. A response of any kind,
// including 404, means the host is reachable. A paused host or a fetch the
// requester abandoned says nothing about the host.
func (im *Images) noteHost(ctx context.Context, host string, res fetchResult) {
	if host == "" || res.hostPaused || ctx.Err() != nil {
		return
	}
	now := im.now()
	reachable := res.status != 0
	im.mu.Lock()
	if im.hostHealth == nil {
		im.hostHealth = make(map[string]*hostHealth)
	}
	h := im.hostHealth[host]
	if h == nil {
		if len(im.hostHealth) >= maxHealthHosts {
			im.evictHealthLocked()
		}
		h = &hostHealth{}
		im.hostHealth[host] = h
	}
	wasFailing := h.failures > 0
	if reachable {
		h.lastOK = now
		h.failures = 0
		h.err = ""
		h.loopback = ""
	} else {
		h.lastFail = now
		h.failures++
		if res.err != nil {
			h.err = res.err.Error()
		}
		h.loopback = loopbackDial(res.err)
	}
	failures, errText, loop := h.failures, h.err, h.loopback
	im.mu.Unlock()
	// One line per change of state, not one per image: a blocked host
	// fails every poster on a page.
	switch {
	case !reachable && !wasFailing:
		im.log.Warn("artwork: image host unreachable", "host", host, "err", errText, "loopback", loop)
	case reachable && wasFailing:
		im.log.Info("artwork: image host reachable again", "host", host)
	case !reachable && failures%100 == 0:
		im.log.Warn("artwork: image host still unreachable", "host", host, "failures", failures, "err", errText)
	}
}

// evictHealthLocked drops the host seen least recently.
func (im *Images) evictHealthLocked() {
	var oldest string
	var at time.Time
	for host, h := range im.hostHealth {
		seen := h.lastOK
		if h.lastFail.After(seen) {
			seen = h.lastFail
		}
		if oldest == "" || seen.Before(at) {
			oldest, at = host, seen
		}
	}
	delete(im.hostHealth, oldest)
}

// FailingHosts lists the image hosts whose recent fetches all failed, newest
// failure first.
func (im *Images) FailingHosts() []HostHealth {
	if im == nil {
		return []HostHealth{}
	}
	now := im.now()
	im.mu.Lock()
	defer im.mu.Unlock()
	out := []HostHealth{}
	for host, h := range im.hostHealth {
		if h.failures == 0 || now.Sub(h.lastFail) > hostFailingWindow {
			continue
		}
		out = append(out, HostHealth{
			Host: host, Failures: h.failures, LastError: h.err,
			LastFailure: h.lastFail, LastSuccess: h.lastOK, Loopback: h.loopback,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastFailure.After(out[j].LastFailure) })
	return out
}

// loopbackDial reports the address of a dial that went to this machine's
// loopback or unspecified address.
func loopbackDial(err error) string {
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "dial" || op.Addr == nil {
		return ""
	}
	ap, perr := netip.ParseAddrPort(op.Addr.String())
	if perr != nil {
		return ""
	}
	if a := ap.Addr().Unmap(); a.IsLoopback() || a.IsUnspecified() {
		return a.String()
	}
	return ""
}
