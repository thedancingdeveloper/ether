package releasehealth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

var verdictNow = time.Unix(1_800_000_000, 0)

// verdictService answers every lookup with body and counts requests. The
// clock is fixed, so freshness never depends on wall time.
func verdictService(t *testing.T, lookup bool, body string, requests *int) *Service {
	t.Helper()
	s := &Service{
		config: func() (config.EffectiveReleaseHealth, []config.UsenetProvider) {
			return config.EffectiveReleaseHealth{HubURL: "https://hub.example", ReleaseHealthDefaults: config.ReleaseHealthDefaults{Lookup: lookup}},
				[]config.UsenetProvider{{Host: "news.example.net", Enabled: true}}
		},
		lookupSlots: make(chan struct{}, 1),
		now:         func() time.Time { return verdictNow },
		client: &http.Client{Transport: testTransport(func(r *http.Request) (*http.Response, error) {
			*requests++
			if r.URL.Path != "/api/v1/health/lookup" {
				t.Errorf("unexpected request %s", r.URL)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})},
	}
	s.lists.Store(&subscriptions{})
	return s
}

func lookupBody(complete bool, key, status string, at *time.Time) string {
	stamp := "null"
	if at != nil {
		stamp = fmt.Sprint(at.Unix())
	}
	return fmt.Sprintf(`{"complete":%t,"results":{%q:{"status":%q,"at":%s}}}`, complete, key, status, stamp)
}

func ago(d time.Duration) *time.Time {
	at := verdictNow.Add(-d)
	return &at
}

func TestHubContentVerdict(t *testing.T) {
	cases := []struct {
		name    string
		lookup  bool
		body    string
		ctx     func(context.Context) context.Context
		ok      bool
		blocked bool
		calls   int
	}{
		{name: "fresh complete ok", lookup: true, body: lookupBody(true, nhVector, "ok", ago(time.Hour)), ok: true, calls: 1},
		{name: "ok at the age bound", lookup: true, body: lookupBody(true, nhVector, "ok", ago(hubOKMaxAge)), ok: true, calls: 1},
		{name: "ok within clock skew", lookup: true, body: lookupBody(true, nhVector, "ok", ago(-4*time.Minute)), ok: true, calls: 1},
		{name: "stale ok", lookup: true, body: lookupBody(true, nhVector, "ok", ago(hubOKMaxAge+time.Second)), calls: 1},
		{name: "ok without at", lookup: true, body: lookupBody(true, nhVector, "ok", nil), calls: 1},
		{name: "future ok", lookup: true, body: lookupBody(true, nhVector, "ok", ago(-10*time.Minute)), calls: 1},
		{name: "ok only on a search key", lookup: true, body: lookupBody(true, wdVector, "ok", ago(time.Hour)), calls: 1},
		{name: "incomplete ok", lookup: true, body: lookupBody(false, nhVector, "ok", ago(time.Hour)), calls: 1},
		{name: "unknown", lookup: true, body: lookupBody(true, nhVector, "unknown", ago(time.Hour)), calls: 1},
		{name: "dead still blocks", lookup: true, body: lookupBody(true, nhVector, "dead", ago(time.Hour)), blocked: true, calls: 1},
		{name: "unplayable still blocks", lookup: true, body: lookupBody(false, nhVector, "unplayable", ago(time.Hour)), blocked: true, calls: 1},
		{name: "incomplete dead does not block", lookup: true, body: lookupBody(false, nhVector, "dead", ago(time.Hour)), calls: 1},
		{name: "lookup off", body: lookupBody(true, nhVector, "ok", ago(time.Hour))},
		{name: "speculative", lookup: true, body: lookupBody(true, nhVector, "ok", ago(time.Hour)),
			ctx: func(ctx context.Context) context.Context { ctx, _ = core.WithSpeculative(ctx); return ctx }},
		{name: "background check", lookup: true, body: lookupBody(true, nhVector, "ok", ago(time.Hour)),
			ctx: func(ctx context.Context) context.Context { return core.WithBackgroundBudget(ctx, nil) }},
		{name: "background analysis", lookup: true, body: lookupBody(true, nhVector, "ok", ago(time.Hour)), ctx: core.WithBackgroundAnalysis},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests int
			s := verdictService(t, tc.lookup, tc.body, &requests)
			ctx := t.Context()
			if tc.ctx != nil {
				ctx = tc.ctx(ctx)
			}
			got, err := s.CheckNZBVerdict(ctx, vectorRelease(), []byte(vectorNZB))
			if errors.Is(err, ErrBlocked) != tc.blocked || (err != nil && !tc.blocked) {
				t.Fatalf("err = %v, blocked want %v", err, tc.blocked)
			}
			if got.OK != tc.ok {
				t.Fatalf("verdict = %+v, want ok %v", got, tc.ok)
			}
			if !got.OK && !got.At.IsZero() {
				t.Fatalf("negative verdict carries a time: %+v", got)
			}
			if requests != tc.calls {
				t.Fatalf("requests = %d, want %d", requests, tc.calls)
			}
			// CheckNZB keeps its error-only contract.
			if err := s.CheckNZB(ctx, vectorRelease(), []byte(vectorNZB)); errors.Is(err, ErrBlocked) != tc.blocked {
				t.Fatalf("CheckNZB err = %v", err)
			}
		})
	}
}

func TestHubContentVerdictCarriesHubTime(t *testing.T) {
	var requests int
	at := ago(90 * time.Minute)
	s := verdictService(t, true, lookupBody(true, nhVector, "ok", at), &requests)
	got, err := s.CheckNZBVerdict(t.Context(), vectorRelease(), []byte(vectorNZB))
	if err != nil || !got.OK || !got.At.Equal(*at) {
		t.Fatalf("verdict = %+v, %v; want ok at %v", got, err, *at)
	}
}

func TestHubContentVerdictCachedAnswerAges(t *testing.T) {
	var requests int
	s := verdictService(t, true, lookupBody(true, nhVector, "ok", ago(time.Hour)), &requests)
	ctx := WithLookupBudget(t.Context())
	if got, err := s.CheckNZBVerdict(ctx, vectorRelease(), []byte(vectorNZB)); err != nil || !got.OK {
		t.Fatalf("first verdict = %+v, %v", got, err)
	}
	if got, _ := s.CheckNZBVerdict(ctx, vectorRelease(), []byte(vectorNZB)); !got.OK || requests != 1 {
		t.Fatalf("cached verdict = %+v after %d requests", got, requests)
	}
	// The cached answer is re-judged against the clock, so it goes stale too.
	s.now = func() time.Time { return verdictNow.Add(hubOKMaxAge) }
	if got, _ := s.CheckNZBVerdict(ctx, vectorRelease(), []byte(vectorNZB)); got.OK || requests != 1 {
		t.Fatalf("stale cached verdict = %+v after %d requests", got, requests)
	}
}

func TestHubSearchOKIsNotAVerdict(t *testing.T) {
	var requests int
	keys := searchKeys(vectorRelease(), true)
	results := make([]string, 0, len(keys))
	for _, key := range keys {
		results = append(results, fmt.Sprintf(`%q:{"status":"ok","at":%d}`, key, ago(time.Hour).Unix()))
	}
	body := `{"complete":true,"results":{` + strings.Join(results, ",") + `}}`
	s := verdictService(t, true, body, &requests)
	cfg, providers := s.config()
	got, err := s.lookup(t.Context(), cfg, providers, keys, false)
	if err != nil || got.OK || requests != 1 {
		t.Fatalf("search lookup verdict = %+v, %v after %d requests", got, err, requests)
	}
}
