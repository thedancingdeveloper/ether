// Command plexbench simulates one or more concurrent Plex Direct Play clients
// against a live Ether server over HTTP, measuring decision latency, TTFB,
// MKV head/tail read latency, sustained throughput, stalls, and HTTP errors.
//
// Example:
//
//	go run ./cmd/plexbench \
//	  -url https://ether.int.sprooty.com \
//	  -token-file /path/to/plex.token \
//	  -section Radarr \
//	  -concurrency 3 -ramp-step 1 -ramp-interval 5s -duration 15s \
//	  -output plexbench-report.json
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"
)

type benchConfig struct {
	BaseURL      string
	Token        string
	Section      string
	RatingKeys   []string
	Concurrency  int
	RampStep     int
	RampInterval time.Duration
	Duration     time.Duration
	ChunkBytes   int64
	HeadBytes    int64
	Timeout      time.Duration
	Pace         bool
	Output       string
}

type streamReport struct {
	StreamIndex   int            `json:"streamIndex"`
	SessionID     string         `json:"sessionId"`
	RatingKey     string         `json:"ratingKey"`
	Title         string         `json:"title"`
	Resolution    string         `json:"resolution,omitempty"`
	Container     string         `json:"container,omitempty"`
	FileSizeBytes int64          `json:"fileSizeBytes,omitempty"`
	BitrateKbps   int            `json:"bitrateKbps,omitempty"`
	StartedAt     time.Time      `json:"startedAt"`
	DecisionMS    float64        `json:"decisionMs"`
	TTFBMS        float64        `json:"ttfbMs"`
	HeadMS        float64        `json:"headMs"`
	TailMS        float64        `json:"tailMs"`
	ChunksOK      int            `json:"chunksOk"`
	BytesRead     int64          `json:"bytesRead"`
	AvgMbps       float64        `json:"avgMbps"`
	ChunkP50MS    float64        `json:"chunkP50Ms"`
	ChunkP95MS    float64        `json:"chunkP95Ms"`
	ChunkMaxMS    float64        `json:"chunkMaxMs"`
	Stalls        int            `json:"stalls"`
	StallMS       float64        `json:"stallMs"`
	StatusCounts  map[int]int    `json:"statusCounts,omitempty"`
	Error         string         `json:"error,omitempty"`
	Passed        bool           `json:"passed"`
}

type summaryReport struct {
	Target          string         `json:"target"`
	StartedAt       time.Time      `json:"startedAt"`
	FinishedAt      time.Time      `json:"finishedAt"`
	Concurrency     int            `json:"concurrency"`
	RampStep        int            `json:"rampStep"`
	RampIntervalMS  int64          `json:"rampIntervalMs"`
	StreamDurationS float64        `json:"streamDurationSec"`
	PassedStreams   int            `json:"passedStreams"`
	FailedStreams   int            `json:"failedStreams"`
	DecisionP50MS   float64        `json:"decisionP50Ms"`
	DecisionP95MS   float64        `json:"decisionP95Ms"`
	TTFBP50MS       float64        `json:"ttfbP50Ms"`
	TTFBP95MS       float64        `json:"ttfbP95Ms"`
	TotalBytesRead  int64          `json:"totalBytesRead"`
	AggregateMbps   float64        `json:"aggregateMbps"`
	TotalStalls     int            `json:"totalStalls"`
	Streams         []streamReport `json:"streams"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "plexbench:", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		cfg        benchConfig
		tokenFile  string
		ratingKeys string
	)
	flag.StringVar(&cfg.BaseURL, "url", "", "Ether base URL (e.g. https://ether.int.sprooty.com)")
	flag.StringVar(&tokenFile, "token-file", "", "path to file containing Plex X-Plex-Token (or use PLEX_TOKEN env)")
	flag.StringVar(&cfg.Section, "section", "", "Plex library section title or key to sample titles from (default first video section)")
	flag.StringVar(&ratingKeys, "rating-keys", "", "comma-separated Plex ratingKeys to stream (overrides section discovery)")
	flag.IntVar(&cfg.Concurrency, "concurrency", 1, "total parallel streams to run")
	flag.IntVar(&cfg.RampStep, "ramp-step", 1, "number of streams to start per ramp interval")
	flag.DurationVar(&cfg.RampInterval, "ramp-interval", 3*time.Second, "delay between ramp steps")
	flag.DurationVar(&cfg.Duration, "duration", 15*time.Second, "playback duration per stream")
	flag.Int64Var(&cfg.ChunkBytes, "chunk-bytes", 2<<20, "byte size per sequential HTTP Range read")
	flag.Int64Var(&cfg.HeadBytes, "head-bytes", 512<<10, "byte size for initial head and tail MKV range reads")
	flag.DurationVar(&cfg.Timeout, "timeout", 30*time.Second, "per-HTTP-request timeout")
	flag.BoolVar(&cfg.Pace, "pace", true, "pace range reads at the media's declared bitrate")
	flag.StringVar(&cfg.Output, "output", "", "optional path to write JSON report")
	flag.Parse()

	cfg.BaseURL = strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if cfg.BaseURL == "" {
		return errors.New("-url is required")
	}
	if tokenFile != "" {
		b, err := os.ReadFile(tokenFile)
		if err != nil {
			return fmt.Errorf("read token file: %w", err)
		}
		cfg.Token = strings.TrimSpace(string(b))
	} else {
		cfg.Token = strings.TrimSpace(os.Getenv("PLEX_TOKEN"))
	}
	if cfg.Token == "" {
		return errors.New("supply -token-file or PLEX_TOKEN")
	}
	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	if cfg.RampStep < 1 {
		cfg.RampStep = 1
	}
	if cfg.ChunkBytes < 64<<10 {
		cfg.ChunkBytes = 64 << 10
	}
	if cfg.HeadBytes < 64<<10 {
		cfg.HeadBytes = 64 << 10
	}
	if ratingKeys != "" {
		for _, k := range strings.Split(ratingKeys, ",") {
			if k = strings.TrimSpace(k); k != "" {
				cfg.RatingKeys = append(cfg.RatingKeys, k)
			}
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	httpClient := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        cfg.Concurrency * 4,
			MaxIdleConnsPerHost: cfg.Concurrency * 4,
			IdleConnTimeout:     60 * time.Second,
		},
	}

	report, err := executeBench(ctx, httpClient, cfg)
	if err != nil {
		return err
	}

	printTable(os.Stdout, report)
	if cfg.Output != "" {
		b, err := json.MarshalIndent(report, "", "  ")
		if err != nil {
			return fmt.Errorf("marshal report: %w", err)
		}
		if err := os.WriteFile(cfg.Output, b, 0o600); err != nil {
			return fmt.Errorf("write report: %w", err)
		}
		fmt.Fprintf(os.Stderr, "Wrote JSON report to %s\n", cfg.Output)
	}
	if report.FailedStreams > 0 {
		return fmt.Errorf("%d of %d streams failed", report.FailedStreams, len(report.Streams))
	}
	return nil
}

func executeBench(ctx context.Context, client *http.Client, cfg benchConfig) (summaryReport, error) {
	keys := cfg.RatingKeys
	if len(keys) == 0 {
		discovered, err := discoverPlayableKeys(ctx, client, cfg)
		if err != nil {
			return summaryReport{}, fmt.Errorf("discover titles: %w", err)
		}
		if len(discovered) == 0 {
			return summaryReport{}, errors.New("no playable titles found in target Plex section")
		}
		keys = discovered
	}

	started := time.Now().UTC()
	results := make([]streamReport, cfg.Concurrency)
	var wg sync.WaitGroup

	for i := 0; i < cfg.Concurrency; i++ {
		if i > 0 && i%cfg.RampStep == 0 && cfg.RampInterval > 0 {
			select {
			case <-ctx.Done():
				break
			case <-time.After(cfg.RampInterval):
			}
		}
		if ctx.Err() != nil {
			break
		}
		idx := i
		key := keys[idx%len(keys)]
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[idx] = runDirectPlayStream(ctx, client, cfg, idx, key)
		}()
	}
	wg.Wait()
	finished := time.Now().UTC()

	return aggregateSummary(cfg, started, finished, results), nil
}

func discoverPlayableKeys(ctx context.Context, client *http.Client, cfg benchConfig) ([]string, error) {
	var secResp struct {
		MediaContainer struct {
			Directory []struct {
				Key   string `json:"key"`
				Title string `json:"title"`
				Type  string `json:"type"`
			} `json:"Directory"`
		} `json:"MediaContainer"`
	}
	if err := plexJSON(ctx, client, cfg, "plexbench-discover", "/library/sections", &secResp); err != nil {
		return nil, err
	}
	var chosenKey, chosenType string
	for _, d := range secResp.MediaContainer.Directory {
		if cfg.Section != "" {
			if strings.EqualFold(d.Title, cfg.Section) || d.Key == cfg.Section {
				chosenKey, chosenType = d.Key, d.Type
				break
			}
		} else if d.Type == "movie" || d.Type == "show" {
			chosenKey, chosenType = d.Key, d.Type
			break
		}
	}
	if chosenKey == "" {
		return nil, fmt.Errorf("section %q not found", cfg.Section)
	}

	var allResp struct {
		MediaContainer struct {
			Metadata []struct {
				RatingKey string `json:"ratingKey"`
				Type      string `json:"type"`
			} `json:"Metadata"`
		} `json:"MediaContainer"`
	}
	if err := plexJSON(ctx, client, cfg, "plexbench-discover", "/library/sections/"+chosenKey+"/all", &allResp); err != nil {
		return nil, err
	}
	var keys []string
	for _, m := range allResp.MediaContainer.Metadata {
		if m.RatingKey == "" {
			continue
		}
		if chosenType == "show" || m.Type == "show" {
			var leaves struct {
				MediaContainer struct {
					Metadata []struct {
						RatingKey string `json:"ratingKey"`
					} `json:"Metadata"`
				} `json:"MediaContainer"`
			}
			if err := plexJSON(ctx, client, cfg, "plexbench-discover", "/library/metadata/"+m.RatingKey+"/allLeaves", &leaves); err == nil {
				for _, ep := range leaves.MediaContainer.Metadata {
					if ep.RatingKey != "" {
						keys = append(keys, ep.RatingKey)
					}
				}
			}
			if len(keys) >= cfg.Concurrency*2 {
				break
			}
		} else {
			keys = append(keys, m.RatingKey)
		}
	}
	return keys, nil
}

type decisionResponse struct {
	MediaContainer struct {
		GeneralDecisionCode    int    `json:"generalDecisionCode"`
		GeneralDecisionText    string `json:"generalDecisionText"`
		DirectPlayDecisionCode int    `json:"directPlayDecisionCode"`
		DirectPlayDecisionText string `json:"directPlayDecisionText"`
		Metadata               []struct {
			Title    string `json:"title"`
			Duration int64  `json:"duration"`
			Media    []struct {
				VideoResolution string `json:"videoResolution"`
				Container       string `json:"container"`
				Bitrate         int    `json:"bitrate"`
				Part            []struct {
					Key  string `json:"key"`
					Size int64  `json:"size"`
				} `json:"Part"`
			} `json:"Media"`
		} `json:"Metadata"`
	} `json:"MediaContainer"`
}

func runDirectPlayStream(ctx context.Context, client *http.Client, cfg benchConfig, index int, ratingKey string) streamReport {
	sessID := fmt.Sprintf("plexbench-%d-%s", index+1, randHex(6))
	rep := streamReport{
		StreamIndex:  index + 1,
		SessionID:    sessID,
		RatingKey:    ratingKey,
		StartedAt:    time.Now().UTC(),
		StatusCounts: map[int]int{},
	}

	q := url.Values{
		"path":         {"/library/metadata/" + ratingKey},
		"session":      {sessID},
		"protocol":     {"http"},
		"directPlay":   {"1"},
		"directStream": {"1"},
		"mediaIndex":   {"0"},
		"partIndex":    {"0"},
		"offset":       {"0"},
	}
	decStart := time.Now()
	var dec decisionResponse
	decStatus, err := plexJSONStatus(ctx, client, cfg, sessID, "/video/:/transcode/universal/decision?"+q.Encode(), &dec)
	rep.DecisionMS = ms(time.Since(decStart))
	if decStatus > 0 {
		rep.StatusCounts[decStatus]++
	}
	if err != nil {
		rep.Error = fmt.Sprintf("decision: %v", err)
		return rep
	}
	if len(dec.MediaContainer.Metadata) > 0 && dec.MediaContainer.Metadata[0].Title != "" {
		rep.Title = dec.MediaContainer.Metadata[0].Title
	}
	if len(dec.MediaContainer.Metadata) == 0 || len(dec.MediaContainer.Metadata[0].Media) == 0 || len(dec.MediaContainer.Metadata[0].Media[0].Part) == 0 {
		reason := strings.TrimSpace(dec.MediaContainer.GeneralDecisionText)
		if reason == "" {
			reason = strings.TrimSpace(dec.MediaContainer.DirectPlayDecisionText)
		}
		if reason != "" {
			rep.Error = fmt.Sprintf("decision rejected (code %d): %s", dec.MediaContainer.GeneralDecisionCode, reason)
		} else {
			rep.Error = "decision returned no playable media part"
		}
		return rep
	}

	meta := dec.MediaContainer.Metadata[0]
	media := meta.Media[0]
	part := media.Part[0]
	rep.Title = meta.Title
	rep.Resolution = media.VideoResolution
	rep.Container = media.Container
	rep.BitrateKbps = media.Bitrate
	rep.FileSizeBytes = part.Size
	if part.Key == "" {
		rep.Error = "decision part missing key"
		return rep
	}

	// Head MKV probe read.
	headEnd := cfg.HeadBytes - 1
	if part.Size > 0 && headEnd >= part.Size {
		headEnd = part.Size - 1
	}
	headTTFB, headDur, headN, headStatus, err := rangeRead(ctx, client, cfg, sessID, part.Key, 0, headEnd)
	if headStatus > 0 {
		rep.StatusCounts[headStatus]++
	}
	rep.TTFBMS = ms(headTTFB)
	rep.HeadMS = ms(headDur)
	if err != nil {
		rep.Error = fmt.Sprintf("head read: %v", err)
		return rep
	}
	rep.BytesRead += headN

	// Tail MKV probe read (matches Plex's seek-index probe).
	if part.Size > cfg.HeadBytes*2 {
		_, tailDur, tailN, tailStatus, err := rangeRead(ctx, client, cfg, sessID, part.Key, part.Size-cfg.HeadBytes, part.Size-1)
		if tailStatus > 0 {
			rep.StatusCounts[tailStatus]++
		}
		rep.TailMS = ms(tailDur)
		if err != nil {
			rep.Error = fmt.Sprintf("tail read: %v", err)
			return rep
		}
		rep.BytesRead += tailN
	}

	sendTimeline(ctx, client, cfg, sessID, ratingKey, "playing", 0, meta.Duration)
	defer sendTimeline(context.Background(), client, cfg, sessID, ratingKey, "stopped", cfg.Duration.Milliseconds(), meta.Duration)

	// Sequential streaming loop.
	bytesPerSec := float64(media.Bitrate) * 1000.0 / 8.0
	if bytesPerSec <= 0 {
		bytesPerSec = 25_000_000.0 / 8.0 // fallback 25 Mbps
	}

	offset := headEnd + 1
	streamStart := time.Now()
	deadline := streamStart.Add(cfg.Duration)
	var chunkLatencies []float64
	var seqBytes int64

	for time.Now().Before(deadline) && ctx.Err() == nil {
		if part.Size > 0 && offset >= part.Size {
			break
		}
		end := offset + cfg.ChunkBytes - 1
		if part.Size > 0 && end >= part.Size {
			end = part.Size - 1
		}
		_, dur, n, status, rerr := rangeRead(ctx, client, cfg, sessID, part.Key, offset, end)
		if status > 0 {
			rep.StatusCounts[status]++
		}
		if rerr != nil {
			rep.Error = fmt.Sprintf("range read at %d: %v", offset, rerr)
			return rep
		}
		rep.ChunksOK++
		rep.BytesRead += n
		seqBytes += n
		offset += n
		chunkLatencies = append(chunkLatencies, ms(dur))

		chunkPlaySec := float64(n) / bytesPerSec
		if dur.Seconds() > chunkPlaySec {
			rep.Stalls++
			rep.StallMS += ms(dur) - chunkPlaySec*1000.0
		} else if cfg.Pace {
			sleepFor := time.Duration((chunkPlaySec - dur.Seconds()) * float64(time.Second))
			remaining := time.Until(deadline)
			if sleepFor > remaining {
				sleepFor = remaining
			}
			if sleepFor > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(sleepFor):
				}
			}
		}
	}

	elapsed := time.Since(streamStart).Seconds()
	if elapsed > 0 && seqBytes > 0 {
		rep.AvgMbps = round2((float64(seqBytes) * 8.0) / elapsed / 1_000_000.0)
	}
	rep.ChunkP50MS = percentile(chunkLatencies, 50)
	rep.ChunkP95MS = percentile(chunkLatencies, 95)
	rep.ChunkMaxMS = percentile(chunkLatencies, 100)
	rep.StallMS = round2(rep.StallMS)
	rep.Passed = true
	return rep
}

func plexRequest(ctx context.Context, cfg benchConfig, sessID, path string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfg.BaseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-Plex-Token", cfg.Token)
	req.Header.Set("X-Plex-Client-Identifier", sessID)
	req.Header.Set("X-Plex-Session-Identifier", sessID)
	req.Header.Set("X-Plex-Product", "Plex for Windows")
	req.Header.Set("X-Plex-Platform", "Windows")
	req.Header.Set("X-Plex-Model", "standalone")
	req.Header.Set("X-Plex-Client-Profile-Extra", "add-direct-play-profile(type=videoProfile&container=*&videoCodec=*&audioCodec=*&subtitleCodec=*)")
	req.Header.Set("Accept", "application/json")
	return req, nil
}

func plexJSON(ctx context.Context, client *http.Client, cfg benchConfig, sessID, path string, out any) error {
	_, err := plexJSONStatus(ctx, client, cfg, sessID, path, out)
	return err
}

func plexJSONStatus(ctx context.Context, client *http.Client, cfg benchConfig, sessID, path string, out any) (int, error) {
	rctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	req, err := plexRequest(rctx, cfg, sessID, path)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(body))
		if len(snippet) > 160 {
			snippet = snippet[:160]
		}
		return resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, snippet)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode JSON: %w", err)
		}
	}
	return resp.StatusCode, nil
}

func rangeRead(ctx context.Context, client *http.Client, cfg benchConfig, sessID, path string, start, end int64) (ttfb, total time.Duration, n int64, status int, err error) {
	rctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	req, err := plexRequest(rctx, cfg, sessID, path)
	if err != nil {
		return 0, 0, 0, 0, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))
	t0 := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return 0, time.Since(t0), 0, 0, err
	}
	defer resp.Body.Close()
	ttfb = time.Since(t0)
	status = resp.StatusCode
	if status != http.StatusOK && status != http.StatusPartialContent {
		_, _ = io.Copy(io.Discard, resp.Body)
		return ttfb, time.Since(t0), 0, status, fmt.Errorf("HTTP %d", status)
	}
	n, err = io.Copy(io.Discard, resp.Body)
	return ttfb, time.Since(t0), n, status, err
}

func sendTimeline(ctx context.Context, client *http.Client, cfg benchConfig, sessID, ratingKey, state string, posMS, durMS int64) {
	q := url.Values{
		"ratingKey": {ratingKey},
		"key":       {"/library/metadata/" + ratingKey},
		"state":     {state},
		"time":      {strconv.FormatInt(posMS, 10)},
		"duration":  {strconv.FormatInt(durMS, 10)},
		"session":   {sessID},
	}
	_, _ = plexJSONStatus(ctx, client, cfg, sessID, "/:/timeline?"+q.Encode(), nil)
}

func aggregateSummary(cfg benchConfig, started, finished time.Time, streams []streamReport) summaryReport {
	sum := summaryReport{
		Target:          cfg.BaseURL,
		StartedAt:       started,
		FinishedAt:      finished,
		Concurrency:     cfg.Concurrency,
		RampStep:        cfg.RampStep,
		RampIntervalMS:  cfg.RampInterval.Milliseconds(),
		StreamDurationS: cfg.Duration.Seconds(),
		Streams:         streams,
	}
	var decs, ttfbs []float64
	for _, s := range streams {
		if s.Passed {
			sum.PassedStreams++
			decs = append(decs, s.DecisionMS)
			ttfbs = append(ttfbs, s.TTFBMS)
		} else {
			sum.FailedStreams++
		}
		sum.TotalBytesRead += s.BytesRead
		sum.TotalStalls += s.Stalls
	}
	sum.DecisionP50MS = percentile(decs, 50)
	sum.DecisionP95MS = percentile(decs, 95)
	sum.TTFBP50MS = percentile(ttfbs, 50)
	sum.TTFBP95MS = percentile(ttfbs, 95)
	wallSec := finished.Sub(started).Seconds()
	if wallSec > 0 && sum.TotalBytesRead > 0 {
		sum.AggregateMbps = round2((float64(sum.TotalBytesRead) * 8.0) / wallSec / 1_000_000.0)
	}
	return sum
}

func printTable(w io.Writer, s summaryReport) {
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintf(tw, "STREAM\tSTATUS\tTITLE\tRES\tDECISION_MS\tTTFB_MS\tHEAD_MS\tTAIL_MS\tCHUNKS\tAVG_MBPS\tCHUNK_P95_MS\tSTALLS\tERR\n")
	for _, st := range s.Streams {
		status := "PASS"
		if !st.Passed {
			status = "FAIL"
		}
		title := st.Title
		if title == "" {
			title = st.RatingKey
		}
		if len(title) > 28 {
			title = title[:25] + "..."
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%.1f\t%.1f\t%.1f\t%.1f\t%d\t%.2f\t%.1f\t%d\t%s\n",
			st.StreamIndex, status, title, st.Resolution, st.DecisionMS, st.TTFBMS, st.HeadMS, st.TailMS,
			st.ChunksOK, st.AvgMbps, st.ChunkP95MS, st.Stalls, st.Error)
	}
	_ = tw.Flush()
	fmt.Fprintf(w, "\nSummary: %d/%d passed | decision p50=%.1fms p95=%.1fms | ttfb p50=%.1fms p95=%.1fms | aggregate=%.2f Mbps | total=%.1f MiB | stalls=%d\n",
		s.PassedStreams, len(s.Streams), s.DecisionP50MS, s.DecisionP95MS, s.TTFBP50MS, s.TTFBP95MS,
		s.AggregateMbps, float64(s.TotalBytesRead)/(1024*1024), s.TotalStalls)
}

func percentile(vals []float64, p float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	if p >= 100 {
		return round2(cp[len(cp)-1])
	}
	idx := int(math.Ceil((p/100.0)*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(cp) {
		idx = len(cp) - 1
	}
	return round2(cp[idx])
}

func ms(d time.Duration) float64 { return round2(float64(d.Microseconds()) / 1000.0) }
func round2(v float64) float64   { return math.Round(v*100) / 100 }

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
