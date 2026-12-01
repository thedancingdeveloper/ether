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
			if tc.opts.HTTPClient == nil && c.http.Timeout != tc.want {
				t.Fatalf("c.http.Timeout = %s, want %s", c.http.Timeout, tc.want)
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
