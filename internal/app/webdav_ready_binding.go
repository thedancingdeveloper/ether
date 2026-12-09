package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	// readyNZBCacheEntries and readyNZBMaxBytes bound the exact-NZB cache.
	readyNZBCacheEntries = 64
	readyNZBMaxBytes     = 32 << 20
	// readyFeedbackTimeout bounds one feedback post; it never blocks playback.
	readyFeedbackTimeout = 10 * time.Second
	// readyFeedbackPlanner names this planner in feedback.
	readyFeedbackPlanner = "ether-0.3.33"
)

// readyNZBCache keeps recently fetched ready NZBs by lowercase SHA-256, with
// oldest-first eviction.
type readyNZBCache struct {
	mu    sync.Mutex
	order []string
	byKey map[string][]byte
}

func (c *readyNZBCache) get(sha string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.byKey[sha]
	return b, ok
}

func (c *readyNZBCache) put(sha string, b []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byKey == nil {
		c.byKey = map[string][]byte{}
	}
	if _, ok := c.byKey[sha]; ok {
		return
	}
	for len(c.order) >= readyNZBCacheEntries {
		delete(c.byKey, c.order[0])
		c.order = c.order[1:]
	}
	c.order = append(c.order, sha)
	c.byKey[sha] = b
}

// FetchNZB returns the exact NZB of a ready binding: from the local cache,
// or from GET /api/v1/releases/{id}/nzb?sha=. The body must hash to sha;
// anything else is refused and not cached.
func (n *nzbvaultReady) FetchNZB(ctx context.Context, releaseID, sha string) ([]byte, error) {
	sha = strings.ToLower(strings.TrimSpace(sha))
	if releaseID == "" || len(sha) != sha256.Size*2 {
		return nil, errors.New("nzbvault ready: release and sha are required")
	}
	if b, ok := n.nzbs.get(sha); ok {
		return b, nil
	}
	path := "/api/v1/releases/" + url.PathEscape(releaseID) + "/nzb?sha=" + url.QueryEscape(sha)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	if n.token != "" {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return nil, fmt.Errorf("nzbvault ready nzb: %s: %w", uerr.Op, uerr.Err)
		}
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("nzbvault ready nzb: status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, readyNZBMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("nzbvault ready nzb: %w", err)
	}
	if len(body) > readyNZBMaxBytes {
		return nil, errors.New("nzbvault ready nzb: body too large")
	}
	sum := sha256.Sum256(body)
	if hex.EncodeToString(sum[:]) != sha {
		return nil, errors.New("nzbvault ready nzb: checksum mismatch")
	}
	n.nzbs.put(sha, body)
	return body, nil
}

// readyFeedback is the NV-3 POST /api/v1/ready/feedback body.
type readyFeedback struct {
	ReleaseID      string `json:"release_id"`
	NZBSHA         string `json:"nzb_sha256"`
	Reason         string `json:"reason"`
	AdvertisedSize int64  `json:"advertised_size,omitempty"`
	ActualSize     int64  `json:"actual_size,omitempty"`
	Planner        string `json:"planner"`
}

// PlaybackFailed evicts a failed ready binding from the mirror at once, so
// the tree stops listing it, and posts feedback to nzbvault in the
// background. Viewers already playing it keep their grace entry.
func (n *nzbvaultReady) PlaybackFailed(fb core.ReadyFeedback) {
	if fb.ReleaseID == "" || fb.NZBSHA == "" {
		return
	}
	removed := n.Evict(fb.ReleaseID, fb.NZBSHA)
	n.log.Warn("ready binding failed playback", "release", fb.ReleaseID, "reason", fb.Reason, "evicted", removed,
		"advertised_size", fb.AdvertisedSize, "actual_size", fb.ActualSize)
	body, err := json.Marshal(readyFeedback{
		ReleaseID: fb.ReleaseID, NZBSHA: strings.ToLower(fb.NZBSHA), Reason: fb.Reason,
		AdvertisedSize: fb.AdvertisedSize, ActualSize: fb.ActualSize, Planner: readyFeedbackPlanner,
	})
	if err != nil {
		return
	}
	n.feedbackWG.Add(1)
	go func() {
		defer n.feedbackWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), readyFeedbackTimeout)
		defer cancel()
		if err := n.postFeedback(ctx, body); err != nil {
			n.log.Warn("ready feedback not sent", "release", fb.ReleaseID, "reason", fb.Reason, "err", err)
		}
	}()
}

func (n *nzbvaultReady) postFeedback(ctx context.Context, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.baseURL+"/api/v1/ready/feedback", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if n.feedbackToken != "" {
		req.Header.Set("Authorization", "Bearer "+n.feedbackToken)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return fmt.Errorf("%s: %w", uerr.Op, uerr.Err)
		}
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}

// fetchReadyNZB backs the resolver's pinned ready binding with the mirror.
func (a *App) fetchReadyNZB(ctx context.Context, releaseID, sha string) ([]byte, error) {
	if a.readyMirror == nil {
		return nil, errors.New("nzbvault ready source is not configured")
	}
	return a.readyMirror.FetchNZB(ctx, releaseID, sha)
}

// readyPlaybackFailure reports a failed pinned ready stream to the mirror.
func (a *App) readyPlaybackFailure(_ context.Context, fb core.ReadyFeedback) {
	if a.readyMirror != nil {
		a.readyMirror.PlaybackFailed(fb)
	}
}
