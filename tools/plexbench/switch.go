package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// selectTrack calls Plex's PUT /library/parts/{partID} endpoint to switch the
// active audio or subtitle stream mid-playback.
func selectTrack(ctx context.Context, client *http.Client, cfg benchConfig, sessID, partID string, audioStreamID, subtitleStreamID int) (int, error) {
	if partID == "" {
		return 0, fmt.Errorf("missing partID for track switch")
	}
	q := url.Values{}
	if audioStreamID > 0 {
		q.Set("audioStreamID", strconv.Itoa(audioStreamID))
	}
	if subtitleStreamID >= 0 {
		q.Set("subtitleStreamID", strconv.Itoa(subtitleStreamID))
	}
	q.Set("allParts", "1")
	rctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPut, cfg.BaseURL+"/library/parts/"+partID+"?"+q.Encode(), nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("X-Plex-Token", cfg.Token)
	req.Header.Set("X-Plex-Client-Identifier", sessID)
	req.Header.Set("X-Plex-Session-Identifier", sessID)
	req.Header.Set("X-Plex-Product", "Plex for Windows")
	req.Header.Set("X-Plex-Platform", "Windows")
	req.Header.Set("X-Plex-Model", "standalone")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("PUT /library/parts/%s HTTP %d", partID, resp.StatusCode)
	}
	return resp.StatusCode, nil
}

// runTitleSwitchStream plays a sequence of titles on a single client worker,
// stopping each cleanly before starting the next and recording switch timings.
func runTitleSwitchStream(ctx context.Context, client *http.Client, cfg benchConfig, index int, keys []string) streamReport {
	if len(keys) <= 1 {
		return runStream(ctx, client, cfg, index, keys[0])
	}
	perTitle := cfg.SwitchEvery
	if perTitle <= 0 {
		perTitle = 5 * time.Second
	}
	subCfg := cfg
	subCfg.Duration = perTitle
	subCfg.SwitchTitles = false

	agg := streamReport{
		StreamIndex:  index + 1,
		RatingKey:    keys[0],
		StartedAt:    time.Now().UTC(),
		StatusCounts: map[int]int{},
	}
	deadline := time.Now().Add(cfg.Duration)
	var switchLatencies []float64
	var chunkP95s []float64
	var totalSec float64
	first := true

	for i := 0; time.Now().Before(deadline) && ctx.Err() == nil; i++ {
		key := keys[(index+i)%len(keys)]
		rem := time.Until(deadline)
		if rem < subCfg.Duration {
			subCfg.Duration = rem
		}
		if subCfg.Duration < 500*time.Millisecond {
			break
		}
		t0 := time.Now()
		sub := runStream(ctx, client, subCfg, index, key)
		elapsed := time.Since(t0).Seconds()
		for code, cnt := range sub.StatusCounts {
			agg.StatusCounts[code] += cnt
		}
		if !sub.Passed {
			agg.Error = fmt.Sprintf("title %s: %s", key, sub.Error)
			return agg
		}
		if first {
			agg.SessionID = sub.SessionID
			agg.Mode = sub.Mode
			agg.Title = sub.Title
			agg.Resolution = sub.Resolution
			agg.DecisionMS = sub.DecisionMS
			agg.TTFBMS = sub.TTFBMS
			first = false
		} else {
			agg.SwitchesOK++
			switchLatencies = append(switchLatencies, round2(sub.DecisionMS+sub.TTFBMS))
			agg.Title = fmt.Sprintf("%s -> %s", agg.Title, sub.Title)
		}
		agg.ChunksOK += sub.ChunksOK
		agg.BytesRead += sub.BytesRead
		agg.Stalls += sub.Stalls
		agg.StallMS = round2(agg.StallMS + sub.StallMS)
		agg.SeeksOK += sub.SeeksOK
		if sub.ChunkP95MS > 0 {
			chunkP95s = append(chunkP95s, sub.ChunkP95MS)
		}
		totalSec += elapsed
	}
	if totalSec > 0 && agg.BytesRead > 0 {
		agg.AvgMbps = round2((float64(agg.BytesRead) * 8.0) / totalSec / 1_000_000.0)
	}
	agg.ChunkP95MS = percentile(chunkP95s, 95)
	agg.SwitchP50MS = percentile(switchLatencies, 50)
	agg.SwitchP95MS = percentile(switchLatencies, 95)
	agg.Passed = true
	return agg
}
