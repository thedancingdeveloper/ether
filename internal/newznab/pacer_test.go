package newznab

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPacerSpacesConcurrentRequests(t *testing.T) {
	var p pacer
	p.setRate(600) // 100ms apart
	const n = 5
	var mu sync.Mutex
	var at []time.Time
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := p.wait(context.Background(), paceForeground, 0); err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			at = append(at, time.Now())
			mu.Unlock()
		}()
	}
	wg.Wait()
	first, last := at[0], at[0]
	for _, x := range at {
		if x.Before(first) {
			first = x
		}
		if x.After(last) {
			last = x
		}
	}
	// n requests need at least (n-1) intervals between first and last.
	if got, want := last.Sub(first), 4*100*time.Millisecond-20*time.Millisecond; got < want {
		t.Fatalf("requests spread over %v, want >= %v", got, want)
	}
}

func TestPacerDisabledIsNoop(t *testing.T) {
	var p pacer
	start := time.Now()
	for i := 0; i < 100; i++ {
		if err := p.wait(context.Background(), paceForeground, 0); err != nil {
			t.Fatal(err)
		}
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("disabled pacer delayed requests")
	}
}

func TestPacerCancelledContextReturnsImmediately(t *testing.T) {
	var p pacer
	p.setRate(1) // 60s apart
	if err := p.wait(context.Background(), paceForeground, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if err := p.wait(ctx, paceForeground, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel2()
	if err := p.wait(ctx2, paceForeground, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("cancelled wait did not return promptly")
	}
}

func TestClientUpdateConfigReconfiguresPacer(t *testing.T) {
	f := newFakeIndexer(t, "")
	cfg := testConfig(f.server.URL)
	cfg.MaxRequestsPerMinute = 1
	c := New(cfg, nil, Options{})
	if c.pace.interval != time.Minute {
		t.Fatalf("interval = %v", c.pace.interval)
	}
	cfg.MaxRequestsPerMinute = 0
	c.UpdateConfig(cfg)
	if c.pace.interval != 0 {
		t.Fatalf("interval after disable = %v", c.pace.interval)
	}
}

func TestCacheHitsBypassPacing(t *testing.T) {
	f := newFakeIndexer(t, "")
	cfg := testConfig(f.server.URL)
	cfg.MaxRequestsPerMinute = 600
	c := New(cfg, nil, Options{})
	req := core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{IMDB: "tt0133093"}, Title: "The Signal", Year: 1999}
	if _, err := c.Search(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	// Any further outbound request would now wait a minute.
	cfg.MaxRequestsPerMinute = 1
	c.UpdateConfig(cfg)
	if err := c.pace.wait(context.Background(), paceForeground, 0); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	if _, err := c.Search(ctx, req); err != nil {
		t.Fatalf("cached search: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("cached search was paced")
	}
	if f.hitsFor("movie") != 1 {
		t.Fatalf("movie hits = %d, want 1", f.hitsFor("movie"))
	}
}
