package arrreconcile

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/aiolib"
)

// Arr application names recorded in state.
const (
	AppSonarr = "sonarr"
	AppRadarr = "radarr"
)

var errArrNotFound = errors.New("item not found in arr app")

// ArrClient talks to one Sonarr or Radarr v3 API.
type ArrClient struct {
	BaseURL string
	APIKey  string
	HTTP    *http.Client
}

func (c *ArrClient) httpClient() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (c *ArrClient) do(ctx context.Context, method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(c.BaseURL, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", c.APIKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return err
	}
	// A DELETE of an already-deleted file is the idempotent outcome.
	if method == http.MethodDelete && resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: HTTP %d", method, path, resp.StatusCode)
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("%s %s: decode: %w", method, path, err)
		}
	}
	return nil
}

// arrItem is the reconciler's view of one Radarr movie or Sonarr episode.
type arrItem struct {
	App       string
	ID        int64 // movie id or episode id
	SeriesID  int64
	Monitored bool
	HasFile   bool
	FileID    int64
	FileAdded time.Time
	// raw is the full Radarr movie object, echoed back on PUT so no other
	// field is changed.
	raw map[string]any
}

type radarrMovie struct {
	ID        int64 `json:"id"`
	Monitored bool  `json:"monitored"`
	HasFile   bool  `json:"hasFile"`
	MovieFile *struct {
		ID        int64     `json:"id"`
		DateAdded time.Time `json:"dateAdded"`
	} `json:"movieFile"`
}

type sonarrEpisode struct {
	ID            int64 `json:"id"`
	SeriesID      int64 `json:"seriesId"`
	SeasonNumber  int   `json:"seasonNumber"`
	EpisodeNumber int   `json:"episodeNumber"`
	Monitored     bool  `json:"monitored"`
	HasFile       bool  `json:"hasFile"`
	EpisodeFileID int64 `json:"episodeFileId"`
}

type sonarrEpisodeFile struct {
	ID        int64     `json:"id"`
	DateAdded time.Time `json:"dateAdded"`
}

func movieItem(raw map[string]any) (arrItem, error) {
	b, _ := json.Marshal(raw)
	var m radarrMovie
	if err := json.Unmarshal(b, &m); err != nil {
		return arrItem{}, err
	}
	it := arrItem{App: AppRadarr, ID: m.ID, Monitored: m.Monitored, HasFile: m.HasFile, raw: raw}
	if m.MovieFile != nil && m.HasFile {
		it.FileID, it.FileAdded = m.MovieFile.ID, m.MovieFile.DateAdded
	}
	return it, nil
}

// lookup finds the Arr item for a ready slot by TMDB (movies) or TVDB
// (shows) id.
func (c *ArrClient) lookup(ctx context.Context, mon aiolib.Monitor, e aiolib.ReadyEntry) (arrItem, error) {
	if e.MediaType != aiolib.MediaShow {
		if mon.TMDBID == 0 {
			return arrItem{}, errArrNotFound
		}
		var movies []map[string]any
		if err := c.do(ctx, http.MethodGet, "/api/v3/movie?tmdbId="+strconv.FormatInt(mon.TMDBID, 10), nil, &movies); err != nil {
			return arrItem{}, err
		}
		if len(movies) == 0 {
			return arrItem{}, errArrNotFound
		}
		return movieItem(movies[0])
	}
	if mon.TVDBID == 0 {
		return arrItem{}, errArrNotFound
	}
	var series []struct {
		ID int64 `json:"id"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v3/series?tvdbId="+strconv.FormatInt(mon.TVDBID, 10), nil, &series); err != nil {
		return arrItem{}, err
	}
	if len(series) == 0 {
		return arrItem{}, errArrNotFound
	}
	var eps []sonarrEpisode
	if err := c.do(ctx, http.MethodGet, "/api/v3/episode?seriesId="+strconv.FormatInt(series[0].ID, 10), nil, &eps); err != nil {
		return arrItem{}, err
	}
	for _, ep := range eps {
		if ep.SeasonNumber == e.Season && ep.EpisodeNumber == e.Episode {
			return c.episodeItem(ctx, ep)
		}
	}
	return arrItem{}, errArrNotFound
}

func (c *ArrClient) episodeItem(ctx context.Context, ep sonarrEpisode) (arrItem, error) {
	it := arrItem{App: AppSonarr, ID: ep.ID, SeriesID: ep.SeriesID, Monitored: ep.Monitored, HasFile: ep.HasFile}
	if ep.HasFile && ep.EpisodeFileID != 0 {
		var f sonarrEpisodeFile
		if err := c.do(ctx, http.MethodGet, "/api/v3/episodefile/"+strconv.FormatInt(ep.EpisodeFileID, 10), nil, &f); err != nil {
			return arrItem{}, err
		}
		it.FileID, it.FileAdded = ep.EpisodeFileID, f.DateAdded
	}
	return it, nil
}

// get re-reads a tracked item by its Arr id.
func (c *ArrClient) get(ctx context.Context, rec Record) (arrItem, error) {
	if rec.App == AppRadarr {
		var raw map[string]any
		if err := c.do(ctx, http.MethodGet, "/api/v3/movie/"+strconv.FormatInt(rec.ArrID, 10), nil, &raw); err != nil {
			return arrItem{}, err
		}
		return movieItem(raw)
	}
	var ep sonarrEpisode
	if err := c.do(ctx, http.MethodGet, "/api/v3/episode/"+strconv.FormatInt(rec.ArrID, 10), nil, &ep); err != nil {
		return arrItem{}, err
	}
	return c.episodeItem(ctx, ep)
}

func (c *ArrClient) setMonitored(ctx context.Context, it arrItem, monitored bool) error {
	if it.App == AppRadarr {
		raw := it.raw
		if raw == nil {
			if err := c.do(ctx, http.MethodGet, "/api/v3/movie/"+strconv.FormatInt(it.ID, 10), nil, &raw); err != nil {
				return err
			}
		}
		raw["monitored"] = monitored
		return c.do(ctx, http.MethodPut, "/api/v3/movie/"+strconv.FormatInt(it.ID, 10), raw, nil)
	}
	body := map[string]any{"episodeIds": []int64{it.ID}, "monitored": monitored}
	return c.do(ctx, http.MethodPut, "/api/v3/episode/monitor", body, nil)
}

func (c *ArrClient) deleteFile(ctx context.Context, it arrItem) error {
	path := "/api/v3/episodefile/"
	if it.App == AppRadarr {
		path = "/api/v3/moviefile/"
	}
	return c.do(ctx, http.MethodDelete, path+strconv.FormatInt(it.FileID, 10), nil, nil)
}

func (c *ArrClient) search(ctx context.Context, it arrItem) error {
	body := map[string]any{"name": "EpisodeSearch", "episodeIds": []int64{it.ID}}
	if it.App == AppRadarr {
		body = map[string]any{"name": "MoviesSearch", "movieIds": []int64{it.ID}}
	}
	return c.do(ctx, http.MethodPost, "/api/v3/command", body, nil)
}

// PMSClient asks Plex Media Server to scan one path.
type PMSClient struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

// ScanPath triggers a partial scan of path in the configured library
// section: GET /library/sections/{id}/refresh?path=...
func (p *PMSClient) ScanPath(ctx context.Context, sectionID int, path string) error {
	u := fmt.Sprintf("%s/library/sections/%d/refresh?path=%s", strings.TrimRight(p.BaseURL, "/"), sectionID, url.QueryEscape(path))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Plex-Token", p.Token)
	cl := p.HTTP
	if cl == nil {
		cl = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := cl.Do(req)
	if err != nil {
		return fmt.Errorf("pms scan: %w", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("pms scan: HTTP %d", resp.StatusCode)
	}
	return nil
}
