package usenet

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
)

func newRecoveryTestPool(t *testing.T, s *nntptest.Server) *pool {
	t.Helper()
	return newFetcher(t, []config.UsenetProvider{s.Provider("p", 4)}, Options{
		BackoffMin: time.Hour, BackoffMax: time.Hour,
		FailThreshold: 2, MinIdle: -1, Retries: -1,
	}).pools[0]
}

func expireConnectBackoff(p *pool) {
	p.brk.mu.Lock()
	p.brk.connectUntil = p.brk.now().Add(-time.Second)
	p.brk.mu.Unlock()
}

func TestLateWarmProbeCannotCompleteNewerProbe(t *testing.T) {
	for _, background := range []bool{false, true} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("background=%t/fail=%t", background, fail), func(t *testing.T) {
				s := nntptest.Start(t, nntptest.Options{})
				addSeg(t, s, "a@x", []byte("alpha"))
				p := newRecoveryTestPool(t, s)
				ctx := context.Background()
				if err := p.warm(ctx, 1); err != nil {
					t.Fatal(err)
				}

				entered := make(chan struct{})
				release := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				s.SetFault(func(cmd, _ string) nntptest.Fault {
					if cmd != "DATE" {
						return nntptest.Fault{}
					}
					close(entered)
					<-release
					if fail {
						return nntptest.Fault{Code: 502, Text: "unavailable"}
					}
					return nntptest.Fault{}
				})

				openConnectBackoff(p)
				expireConnectBackoff(p)
				result := make(chan error, 1)
				var idle *Conn
				if background {
					p.minIdle.Store(2)
					p.maintainFloor()
				} else {
					// Hold the idle socket so explicit warming has to dial.
					var err error
					idle, err = p.get(ctx, core.PriorityLive)
					if err != nil {
						t.Fatal(err)
					}
					defer func() {
						if idle != nil {
							p.put(idle, core.PriorityLive)
						}
					}()
					go func() { result <- p.warm(ctx, 1) }()
				}

				select {
				case <-entered:
				case <-time.After(2 * time.Second):
					t.Fatal("warm probe never reached DATE")
				}
				if idle != nil {
					p.put(idle, core.PriorityLive)
					idle = nil
				}
				// An established idle socket can independently prove reachability.
				if ok, err := p.stat(ctx, "a@x"); !ok || err != nil {
					t.Fatalf("idle STAT: %v, %v", ok, err)
				}
				openConnectBackoff(p)
				expireConnectBackoff(p)
				next, err := p.brk.admit()
				if next == 0 || err != nil {
					t.Fatalf("reserve next probe: %d, %v", next, err)
				}

				unblock()
				if background {
					waitWarmIdle(t, p)
				} else if err := <-result; (err != nil) != fail {
					t.Fatalf("explicit warm returned %v, want failure=%t", err, fail)
				}
				if _, err := p.brk.admit(); !errors.Is(err, ErrProviderBackoff) {
					t.Fatalf("late warm completion released probe %d: %v", next, err)
				}
				p.brk.releaseProbe(next)
				if id, err := p.brk.admit(); id == 0 || err != nil {
					t.Fatalf("late warm completion changed the newer probe's cooldown: %d, %v", id, err)
				} else {
					p.brk.releaseProbe(id)
				}
			})
		}
	}
}

func TestFailedRequestProbeDiscardsSocketAndRenewsCooldown(t *testing.T) {
	for _, command := range []string{"STAT", "BODY"} {
		t.Run(command, func(t *testing.T) {
			s := nntptest.Start(t, nntptest.Options{})
			s.SetFault(func(cmd, _ string) nntptest.Fault {
				if cmd == command {
					return nntptest.Fault{Code: 502, Text: "unavailable"}
				}
				return nntptest.Fault{}
			})
			p := newRecoveryTestPool(t, s)
			openConnectBackoff(p)
			expireConnectBackoff(p)

			var err error
			if command == "STAT" {
				_, err = p.stat(context.Background(), "a@x")
			} else {
				_, _, err = p.body(context.Background(), "a@x", nil, core.PriorityLive)
			}
			if !errors.Is(err, ErrServiceUnavailable) {
				t.Fatalf("first %s returned %v, want service unavailable", command, err)
			}
			st := p.stats()
			if st.IdleConnections != 0 || st.LiveConnections != 0 ||
				!st.BackoffUntil.After(time.Now()) || probeReserved(p) {
				t.Fatalf("failed %s probe left idle=%d live=%d cooldown=%v reserved=%t",
					command, st.IdleConnections, st.LiveConnections, st.BackoffUntil, probeReserved(p))
			}
			if _, err := p.brk.admit(); !errors.Is(err, ErrProviderBackoff) {
				t.Fatalf("next dial during cooldown: %v", err)
			}
			s.SetFault(nil)
			expireConnectBackoff(p)
			if _, err := p.stat(context.Background(), "a@x"); err != nil {
				t.Fatalf("next probe could not recover: %v", err)
			}
		})
	}
}
