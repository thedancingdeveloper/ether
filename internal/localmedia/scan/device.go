package scan

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

// DeviceClass bounds how much concurrent I/O a device tolerates.
type DeviceClass uint8

const (
	ClassUnknown DeviceClass = iota
	ClassRotational
	ClassSSD
	ClassNetwork
)

// Limit returns the concurrent stat/readdir budget for the class:
// spinning disk ~2, SSD ~8, network ~4, unknown 2.
func (c DeviceClass) Limit() int {
	switch c {
	case ClassSSD:
		return 8
	case ClassNetwork:
		return 4
	default:
		return 2
	}
}

// volumeID is the legacy root identity and the fallback for local disks.
func volumeID(path string, info os.FileInfo) string {
	k := fileKeyOf(path, info)
	if k.Volume == 0 {
		return ""
	}
	return fmt.Sprintf("vol:%d", k.Volume)
}

// deviceLimiter bounds concurrent I/O per physical device. The walk is
// sequential today, so it never blocks; it is the budget wave-2 parallel
// stat workers must take from.
type deviceLimiter struct {
	mu   sync.Mutex
	sems map[string]chan struct{}
	// wedged marks devices where a bounded wait already timed out: every
	// slot is held by calls that never returned. Later waits on that device
	// fail at once instead of each costing a full timeout, until a slot
	// comes free again.
	wedged map[string]bool
}

func (s *Scanner) acquire(device string, class DeviceClass) func() {
	l := &s.limiter
	l.mu.Lock()
	if l.sems == nil {
		l.sems = make(map[string]chan struct{})
	}
	sem, ok := l.sems[device]
	if !ok {
		sem = make(chan struct{}, class.Limit())
		l.sems[device] = sem
	}
	l.mu.Unlock()
	sem <- struct{}{}
	return func() { <-sem }
}

// acquireWithin is acquire bounded by timeout (0 means unbounded) and ctx.
// ok is false when no slot came free in time: on a stuck network mount,
// abandoned calls can hold every slot until they return, which may be never.
func (s *Scanner) acquireWithin(ctx context.Context, device string, class DeviceClass, timeout time.Duration) (release func(), ok bool) {
	if timeout <= 0 {
		return s.acquire(device, class), true
	}
	l := &s.limiter
	l.mu.Lock()
	if l.sems == nil {
		l.sems = make(map[string]chan struct{})
	}
	sem, found := l.sems[device]
	if !found {
		sem = make(chan struct{}, class.Limit())
		l.sems[device] = sem
	}
	wedged := l.wedged[device]
	l.mu.Unlock()
	if wedged {
		select {
		case sem <- struct{}{}:
			l.setWedged(device, false)
			return func() { <-sem }, true
		default:
			return nil, false
		}
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, true
	case <-t.C:
		l.setWedged(device, true)
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}

func (l *deviceLimiter) setWedged(device string, v bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.wedged == nil {
		l.wedged = make(map[string]bool)
	}
	if v {
		l.wedged[device] = true
	} else {
		delete(l.wedged, device)
	}
}

// windowsLongPath adds the \\?\ prefix so Windows API paths past MAX_PATH
// open. UNC paths become \\?\UNC\server\share. Relative paths are left alone
// because Win32 disables normalization once \\?\ is prepended.
func windowsLongPath(p string) string {
	if len(p) < 248 {
		return p
	}
	p = strings.ReplaceAll(p, "/", `\`)
	switch {
	case strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`):
		return p
	case strings.HasPrefix(p, `\\`):
		return `\\?\UNC\` + p[2:]
	case len(p) >= 3 && p[1] == ':' && p[2] == '\\':
		return `\\?\` + p
	default:
		return p
	}
}

// linuxDevMajorMinor decodes Linux 64-bit dev_t per sysmacros.h.
func linuxDevMajorMinor(dev uint64) (major, minor uint64) {
	major = ((dev >> 8) & 0xfff) | ((dev >> 32) &^ 0xfff)
	minor = (dev & 0xff) | ((dev >> 12) & 0xffffff00)
	return major, minor
}
