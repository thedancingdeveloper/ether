package newznab

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestRequestTimeoutResolution(t *testing.T) {
	tests := []struct {
		name string
		cfg  config.Indexer
		opts Options
		want time.Duration
	}{
		{
			name: "standard indexer uses defaultHTTPTimeout",
			cfg:  config.Indexer{ID: "nzbgeek", Name: "NZBgeek", URL: "https://api.nzbgeek.info"},
			want: defaultHTTPTimeout,
		},
		{
			name: "prowlarr ID prefix uses prowlarrHTTPTimeout",
			cfg:  config.Indexer{ID: "prowlarr-228288ac223f-3", Name: "Prowlarr / omgwtfnzbs [228288ac223f:3]", URL: "http://prowlarr:9696/3"},
			want: prowlarrHTTPTimeout,
		},
		{
			name: "prowlarr import metadata uses prowlarrHTTPTimeout",
			cfg:  config.Indexer{ID: "custom-id", Name: "Imported", URL: "http://prowlarr:9696/3", ProwlarrImport: &config.IndexerImport{Enabled: true}},
			want: prowlarrHTTPTimeout,
		},
		{
			name: "Options.RequestTimeout overrides default and prowlarr",
			cfg:  config.Indexer{ID: "prowlarr-228288ac223f-3", Name: "Prowlarr / omgwtfnzbs", URL: "http://prowlarr:9696/3"},
			opts: Options{RequestTimeout: 45 * time.Second},
			want: 45 * time.Second,
		},
		{
			name: "config TimeoutSeconds overrides Options.RequestTimeout",
			cfg:  config.Indexer{ID: "prowlarr-228288ac223f-3", Name: "Prowlarr / omgwtfnzbs", URL: "http://prowlarr:9696/3", TimeoutSeconds: 90},
			opts: Options{RequestTimeout: 45 * time.Second},
			want: 90 * time.Second,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := New(tc.cfg, nil, tc.opts)
			if got := c.requestTimeout(); got != tc.want {
				t.Fatalf("requestTimeout() = %s, want %s", got, tc.want)
			}
			if tc.opts.HTTPClient == nil && c.guarded.Timeout != tc.want {
				t.Fatalf("c.guarded.Timeout = %s, want %s", c.guarded.Timeout, tc.want)
			}
		})
	}
}

func TestBackgroundBreakerToleratesMoreSlowTimeouts(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	c := New(config.Indexer{
		ID:      "prowlarr-228288ac223f-3",
		Name:    "Prowlarr / omgwtfnzbs [228288ac223f:3]",
		URL:     "http://prowlarr.local:9696/3",
		Enabled: true,
	}, nil, Options{
		Now: func() time.Time { return now },
	})

	bgCtx := core.WithBackgroundBudget(context.Background(), func(context.Context, string, string, int64) error { return nil })
	timeoutErr := context.DeadlineExceeded

	// First breakerThreshold (3) background timeouts must NOT pause background search.
	for i := range breakerThreshold {
		_, err := c.guardSearch(bgCtx, c.cfg.URL, true, c.requestTimeout(), func(context.Context) ([]core.Release, error) {
			return nil, timeoutErr
		})
		if !errors.Is(err, timeoutErr) {
			t.Fatalf("attempt %d: err = %v, want %v", i+1, err, timeoutErr)
		}
		if pausedErr := c.searchPaused(bgCtx); pausedErr != nil {
			t.Fatalf("attempt %d: background search paused prematurely: %v", i+1, pausedErr)
		}
	}

	// Remaining failures up to backgroundBreakerThreshold trip the background breaker.
	for i := breakerThreshold; i < backgroundBreakerThreshold; i++ {
		_, err := c.guardSearch(bgCtx, c.cfg.URL, true, c.requestTimeout(), func(context.Context) ([]core.Release, error) {
			return nil, timeoutErr
		})
		if !errors.Is(err, timeoutErr) {
			t.Fatalf("attempt %d: err = %v, want %v", i+1, err, timeoutErr)
		}
	}

	if err := c.searchPaused(bgCtx); !errors.Is(err, ErrIndexerPaused) {
		t.Fatalf("after %d background timeouts: searchPaused(bg) = %v, want ErrIndexerPaused", backgroundBreakerThreshold, err)
	}
	// Foreground searches must remain unpaused.
	if err := c.searchPaused(context.Background()); err != nil {
		t.Fatalf("foreground search was paused by background timeouts: %v", err)
	}
}

func TestAdaptiveTimeoutRespectsProwlarrAndExplicitFloors(t *testing.T) {
	tests := []struct {
		name         string
		cfg          config.Indexer
		opts         Options
		wantAdaptive time.Duration
		wantMinLimit time.Duration // minimum deadline remaining when guardSearch runs do(ctx)
	}{
		{
			name:         "standard indexer clamps to adaptiveFloor after fast responses",
			cfg:          config.Indexer{ID: "nzbgeek", Name: "NZBgeek", URL: "https://api.nzbgeek.info"},
			wantAdaptive: adaptiveFloor,
			wantMinLimit: adaptiveFloor - time.Second,
		},
		{
			name:         "prowlarr ID prefix keeps prowlarrAdaptiveFloor after fast responses",
			cfg:          config.Indexer{ID: "prowlarr-228288ac223f-3", Name: "Prowlarr / NZBFinder", URL: "http://prowlarr:9696/3"},
			wantAdaptive: prowlarrAdaptiveFloor,
			wantMinLimit: prowlarrAdaptiveFloor - time.Second,
		},
		{
			name:         "prowlarr import metadata keeps prowlarrAdaptiveFloor after fast responses",
			cfg:          config.Indexer{ID: "custom-id", Name: "Prowlarr / omgwtfnzbs", URL: "http://prowlarr:9696/4", ProwlarrImport: &config.IndexerImport{Enabled: true}},
			wantAdaptive: prowlarrAdaptiveFloor,
			wantMinLimit: prowlarrAdaptiveFloor - time.Second,
		},
		{
			name:         "explicit TimeoutSeconds is never clamped by adaptive timeout",
			cfg:          config.Indexer{ID: "nzbgeek", Name: "NZBgeek", URL: "https://api.nzbgeek.info", TimeoutSeconds: 45},
			wantAdaptive: 0,
		},
		{
			name:         "prowlarr with explicit TimeoutSeconds is never clamped by adaptive timeout",
			cfg:          config.Indexer{ID: "prowlarr-228288ac223f-3", Name: "Prowlarr / omgwtfnzbs", URL: "http://prowlarr:9696/3", TimeoutSeconds: 60},
			wantAdaptive: 0,
		},
		{
			name:         "explicit Options.RequestTimeout is never clamped by adaptive timeout",
			cfg:          config.Indexer{ID: "nzbgeek", Name: "NZBgeek", URL: "https://api.nzbgeek.info"},
			opts:         Options{RequestTimeout: 30 * time.Second},
			wantAdaptive: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := New(tc.cfg, nil, tc.opts)
			// Seed enough fast responses to establish a low p95 (~50ms).
			for range minLatencySamples {
				_, err := c.guardSearch(context.Background(), c.cfg.URL, true, c.requestTimeout(), func(context.Context) ([]core.Release, error) {
					return nil, nil
				})
				if err != nil {
					t.Fatalf("seed search: %v", err)
				}
			}
			// Inject fast samples directly so p95 is well below 1s regardless of test CPU speed.
			c.br.mu.Lock()
			for i := range minLatencySamples {
				c.br.samples[i] = 50 * time.Millisecond
			}
			c.br.n = minLatencySamples
			c.br.mu.Unlock()

			got := c.br.timeout(c.requestTimeout(), c.adaptiveFloor())
			if got != tc.wantAdaptive {
				t.Fatalf("br.timeout(%s, %s) = %s, want %s", c.requestTimeout(), c.adaptiveFloor(), got, tc.wantAdaptive)
			}

			// Verify the deadline passed into do(ctx) by guardSearch matches expectations.
			_, err := c.guardSearch(context.Background(), c.cfg.URL, true, c.requestTimeout(), func(ctx context.Context) ([]core.Release, error) {
				deadline, hasDeadline := ctx.Deadline()
				if tc.wantAdaptive == 0 {
					if hasDeadline {
						t.Fatalf("unexpected adaptive deadline %s when adaptive timeout should be disabled", time.Until(deadline))
					}
					return nil, nil
				}
				if !hasDeadline {
					t.Fatalf("expected adaptive deadline >= %s, got none", tc.wantMinLimit)
				}
				if rem := time.Until(deadline); rem < tc.wantMinLimit {
					t.Fatalf("adaptive deadline remaining = %s, want >= %s", rem, tc.wantMinLimit)
				}
				return nil, nil
			})
			if err != nil {
				t.Fatalf("guarded search: %v", err)
			}
		})
	}
}
