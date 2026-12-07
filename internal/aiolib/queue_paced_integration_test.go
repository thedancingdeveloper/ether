package aiolib

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/store"
)

// pacedMockIndexer is an in-memory direct Newznab indexer that records when
// each request reached it. It answers after a short, fixed latency.
type pacedMockIndexer struct {
	name    string
	rpm     int
	latency time.Duration

	mu         sync.Mutex
	departures []time.Time
}

const pacedCapsXML = `<?xml version="1.0" encoding="UTF-8"?>
<caps>
  <server version="1.0" title="Mock" type="private"/>
  <limits max="100" default="50"/>
  <searching>
    <search available="yes" supportedParams="q"/>
    <movie-search available="yes" supportedParams="q,imdbid,tmdbid"/>
    <tv-search available="yes" supportedParams="q,tvdbid,tmdbid,imdbid,season,ep"/>
  </searching>
  <categories>
    <category id="2000" name="Movies"><subcat id="2040" name="Movies/HD"/></category>
    <category id="5000" name="TV"><subcat id="5040" name="TV/HD"/></category>
  </categories>
</caps>`

const pacedNZB = `<?xml version="1.0"?><nzb><file poster="a" date="1" subject="x"><groups><group>alt.binaries.test</group></groups><segments><segment bytes="10" number="1">m1@test</segment></segments></file></nzb>`

func (m *pacedMockIndexer) baseURL() string { return "http://" + m.name + ".example.com" }

func (m *pacedMockIndexer) RoundTrip(r *http.Request) (*http.Response, error) {
	m.mu.Lock()
	m.departures = append(m.departures, time.Now())
	m.mu.Unlock()
	select {
	case <-time.After(m.latency):
	case <-r.Context().Done():
		return nil, r.Context().Err()
	}
	body := `<rss version="2.0"><channel></channel></rss>`
	q := r.URL.Query()
	switch {
	case r.URL.Path == "/nzb":
		body = pacedNZB
	case q.Get("t") == "caps":
		body = pacedCapsXML
	case q.Get("t") == "movie" || q.Get("t") == "search":
		id := q.Get("tmdbid")
		if id == "" {
			id = strings.ReplaceAll(q.Get("q"), " ", ".")
		}
		guid := m.name + "-" + id
		link := m.baseURL() + "/nzb?id=" + guid
		body = fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:newznab="http://www.newznab.com/DTD/2010/feeds/attributes/"><channel><item>
<title>Movie.%s.2020.1080p.WEB-DL.x264-%s</title><guid isPermaLink="false">%s</guid><link>%s</link>
<pubDate>Mon, 02 Jan 2023 15:04:05 +0000</pubDate><enclosure url="%s" length="8000000000" type="application/x-nzb"/>
<newznab:attr name="size" value="8000000000"/><newznab:attr name="category" value="2040"/>
</item></channel></rss>`, id, m.name, guid, link, link)
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/xml"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}

// maxPerMinute is the most requests that reached the indexer in any
// 60-second window.
func (m *pacedMockIndexer) maxPerMinute() int {
	m.mu.Lock()
	ts := slices.Clone(m.departures)
	m.mu.Unlock()
	slices.SortFunc(ts, func(a, b time.Time) int { return a.Compare(b) })
	best, j := 0, 0
	for i := range ts {
		for ts[i].Sub(ts[j]) >= time.Minute {
			j++
		}
		best = max(best, i-j+1)
	}
	return best
}

func (m *pacedMockIndexer) total() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.departures)
}

// pacedOutcomes counts what the queue saw from one indexer.
type pacedOutcomes struct {
	hostBusy, paused, budget, other atomic.Int32
}

func (o *pacedOutcomes) note(err error) {
	switch {
	case err == nil:
	case errors.Is(err, newznab.ErrIndexerPaused):
		o.paused.Add(1)
	case errors.Is(err, core.ErrIndexerHostBusy):
		o.hostBusy.Add(1)
	case errors.Is(err, core.ErrBudgetExhausted):
		o.budget.Add(1)
	case errors.Is(err, context.Canceled):
	default:
		o.other.Add(1)
	}
}

// recordingNewznabIndexer is the queue's real newznab adapter, counting
// each search and download outcome.
type recordingNewznabIndexer struct {
	newznabIndexer
	out *pacedOutcomes
}

func (r recordingNewznabIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	rels, err := r.newznabIndexer.Search(ctx, req)
	r.out.note(err)
	return rels, err
}

func (r recordingNewznabIndexer) FetchNZB(ctx context.Context, rel core.Release) ([]byte, error) {
	data, err := r.newznabIndexer.FetchNZB(ctx, rel)
	r.out.note(err)
	return data, err
}

// TestQueuePacedDirectIndexersUnderConcurrentLoad runs 24 concurrent
// QueueWorker jobs against two direct Newznab indexers paced at 60 and 55
// requests per minute, with live playback searches arriving meanwhile, over
// five minutes of virtual time. It checks that neither indexer ever receives
// more than its configured rate in any 60-second window, that pacing never
// trips the breaker or fails a job, that validation keeps being fed without
// long validating=0 stretches, and that playback searches are answered
// promptly despite the background queue in front of them.
func TestQueuePacedDirectIndexersUnderConcurrentLoad(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
		s, err := NewStore(store.OpenTest(t), time.Now)
		if err != nil {
			t.Fatal(err)
		}
		const jobs = 400
		for i := 1; i <= jobs; i++ {
			key := int64(10_000 + i)
			if _, err := s.UpsertMonitor(ctx, Monitor{CatalogKey: key, MediaType: MediaMovie, TMDBID: key, QualityProfile: "hd"}); err != nil {
				t.Fatal(err)
			}
			if _, _, err := s.Enqueue(ctx, key, 0, 0, ReasonInitial, 0); err != nil {
				t.Fatal(err)
			}
		}

		mocks := []*pacedMockIndexer{
			{name: "slug", rpm: 60, latency: 300 * time.Millisecond},
			{name: "omg", rpm: 55, latency: 300 * time.Millisecond},
		}
		clients := make([]*newznab.Client, len(mocks))
		outcomes := make([]*pacedOutcomes, len(mocks))
		indexers := make([]BudgetedIndexer, len(mocks))
		for i, m := range mocks {
			clients[i] = newznab.New(config.Indexer{
				ID: m.name, Name: m.name, URL: m.baseURL(), APIKey: "k", Enabled: true,
				MaxRequestsPerMinute: m.rpm,
			}, nil, newznab.Options{UnguardedTransportForTests: m, Logger: quiet})
			outcomes[i] = &pacedOutcomes{}
			indexers[i] = recordingNewznabIndexer{newznabIndexer{client: clients[i]}, outcomes[i]}
		}

		var (
			mu          sync.Mutex
			validations []time.Time
			validating  atomic.Int32
		)
		validator := stubValidator{fn: func(vctx context.Context, _ []byte) (Verdict, error) {
			validating.Add(1)
			defer validating.Add(-1)
			select {
			case <-time.After(4 * time.Second):
			case <-vctx.Done():
				return Verdict{}, vctx.Err()
			}
			mu.Lock()
			validations = append(validations, time.Now())
			mu.Unlock()
			return Verdict{Status: StatusComplete}, nil
		}}
		nzbStore, _ := newTestBlobNZBStore(t)
		w, err := NewQueueWorker(QueueWorkerDeps{
			Store:     s,
			Indexers:  StaticIndexers(indexers...),
			Validator: validator,
			NZBStore:  nzbStore,
			Ranker: CandidateRankerFunc(func(_ context.Context, _ SearchTarget, rels []core.Release) ([]core.Release, error) {
				return rels, nil
			}),
		}, QueueWorkerOptions{
			Now:                   time.Now,
			Logger:                quiet,
			Concurrency:           24,
			ValidationConcurrency: 16,
			PollInterval:          time.Second,
		})
		if err != nil {
			t.Fatal(err)
		}
		runCtx, cancel := context.WithCancel(ctx)
		runDone := make(chan struct{})
		go func() {
			defer close(runDone)
			_ = w.Run(runCtx)
		}()

		// Live playback searches for titles nothing has cached, every 20s.
		var playMu sync.Mutex
		var playWorst time.Duration
		var playErrs []error
		playDone := make(chan struct{})
		go func() {
			defer close(playDone)
			for k := 0; ; k++ {
				select {
				case <-runCtx.Done():
					return
				case <-time.After(20 * time.Second):
				}
				for i, c := range clients {
					pctx, pcancel := context.WithTimeout(core.WithIndexerPurpose(runCtx, core.IndexerPurposePlayback), 30*time.Second)
					started := time.Now()
					_, perr := c.Search(pctx, core.SearchRequest{Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(900_000 + 10*k + i)}, Title: "Live", Year: 2024})
					took := time.Since(started)
					pcancel()
					playMu.Lock()
					playWorst = max(playWorst, took)
					if perr != nil && runCtx.Err() == nil {
						playErrs = append(playErrs, perr)
					}
					playMu.Unlock()
				}
			}
		}()

		// Sample the validation stage once a second.
		const runFor = 5 * time.Minute
		start := time.Now()
		var firstValidating time.Time
		var idleStretch, worstIdle time.Duration
		for time.Since(start) < runFor {
			time.Sleep(time.Second)
			if validating.Load() > 0 {
				if firstValidating.IsZero() {
					firstValidating = time.Now()
				}
				idleStretch = 0
				continue
			}
			if !firstValidating.IsZero() {
				idleStretch += time.Second
				worstIdle = max(worstIdle, idleStretch)
			}
		}
		cancel()
		<-runDone
		<-playDone

		for i, m := range mocks {
			o := outcomes[i]
			t.Logf("%s: requests=%d max/min=%d host_busy=%d paused=%d budget=%d other=%d",
				m.name, m.total(), m.maxPerMinute(), o.hostBusy.Load(), o.paused.Load(), o.budget.Load(), o.other.Load())
		}
		mu.Lock()
		done := slices.Clone(validations)
		mu.Unlock()
		failed, _ := s.ListQueue(ctx, QueueFailed)
		t.Logf("validated=%d failed=%d first_validating=%s worst_validating0=%s playback_worst=%s",
			len(done), len(failed), firstValidating.Sub(start), worstIdle, playWorst)

		// (a) Never more than the configured rate in any 60s window.
		for _, m := range mocks {
			if got := m.maxPerMinute(); got > m.rpm {
				t.Errorf("%s: %d requests in one minute, limit %d", m.name, got, m.rpm)
			}
		}
		// (b) Pacing never trips the breaker, and fails no job.
		for i, m := range mocks {
			if n := outcomes[i].paused.Load(); n > 0 {
				t.Errorf("%s: %d searches refused by a paused breaker", m.name, n)
			}
			if n := outcomes[i].other.Load(); n > 0 {
				t.Errorf("%s: %d unexpected search or download failures", m.name, n)
			}
			if r, err := clients[i].Remaining(ctx); err == nil && r.PausedUntil != 0 {
				t.Errorf("%s: breaker open until %d", m.name, r.PausedUntil)
			}
		}
		if len(failed) > 0 {
			t.Errorf("%d jobs failed, first: %q", len(failed), failed[0].LastError)
		}
		// (c) Jobs complete steadily. The fastest indexer serves a search
		// and the download for each job, so about 30 jobs a minute fit.
		if len(done) < 100 {
			t.Errorf("validated %d jobs in %s, want at least 100", len(done), runFor)
		}
		if firstValidating.IsZero() || firstValidating.Sub(start) > 15*time.Second {
			t.Errorf("first validation started after %s", firstValidating.Sub(start))
		}
		if worstIdle > 15*time.Second {
			t.Errorf("validating=0 for %s at a stretch", worstIdle)
		}
		for i := 1; i < len(done); i++ {
			if gap := done[i].Sub(done[i-1]); gap > 15*time.Second {
				t.Errorf("no job completed for %s (after %d)", gap, i)
				break
			}
		}
		// (d) Live playback searches stay prompt.
		if playWorst > 5*time.Second {
			t.Errorf("slowest playback search took %s, want <= 5s", playWorst)
		}
		if len(playErrs) > 0 {
			t.Errorf("%d playback searches failed, first: %v", len(playErrs), playErrs[0])
		}
	})
}
