package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontends/webdav"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// Ready sources for the WebDAV /ready tree (ETHER_READY_SOURCE).
const (
	readySourcePins     = "pins"
	readySourceNzbvault = "nzbvault"
	readySourceBoth     = "both"
)

const (
	readyMirrorFile         = "ready-mirror.json"
	readyMirrorPageLimit    = 2000
	readyMirrorDeltaEvery   = 60 * time.Second
	readyMirrorFullEvery    = 6 * time.Hour
	readyMirrorHTTPTimeout  = 30 * time.Second
	readyMirrorMaxBodyBytes = 64 << 20

	// Catalogue warm, run by the syncer after each sync: at most
	// readyWarmBatch uncached titles per cycle, readyWarmSpacing apart, and a
	// key is not retried within readyWarmCooldown of its last attempt.
	readyWarmBatch    = 50
	readyWarmSpacing  = 50 * time.Millisecond
	readyWarmCooldown = 30 * time.Minute
)

// readySourceConfig is the WebDAV ready-source configuration read from the
// environment. Token is a secret and is never logged.
type readySourceConfig struct {
	Source string
	URL    string
	Token  string
	// FeedbackToken authorises ready feedback (a verifier permission). It
	// falls back to the health token, then to Token.
	FeedbackToken string
}

// envToken reads NAME, or the file named by NAME_FILE.
func envToken(name string) (string, error) {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v, nil
	}
	path := strings.TrimSpace(os.Getenv(name + "_FILE"))
	if path == "" {
		return "", nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read %s_FILE: %w", name, err)
	}
	return strings.TrimSpace(string(b)), nil
}

func readySourceFromEnv() (readySourceConfig, error) {
	c := readySourceConfig{
		Source: strings.ToLower(strings.TrimSpace(os.Getenv("ETHER_READY_SOURCE"))),
		URL:    strings.TrimRight(strings.TrimSpace(os.Getenv("ETHER_NZBVAULT_URL")), "/"),
	}
	var err error
	if c.Token, err = envToken("ETHER_NZBVAULT_READY_TOKEN"); err != nil {
		return c, err
	}
	for _, name := range []string{"ETHER_NZBVAULT_FEEDBACK_TOKEN", "ETHER_NZBVAULT_HEALTH_TOKEN"} {
		if c.FeedbackToken != "" {
			break
		}
		if c.FeedbackToken, err = envToken(name); err != nil {
			return c, err
		}
	}
	c.FeedbackToken = cmp.Or(c.FeedbackToken, c.Token)
	switch c.Source {
	case "":
		c.Source = readySourcePins
	case readySourcePins, readySourceNzbvault, readySourceBoth:
	default:
		return c, fmt.Errorf("ETHER_READY_SOURCE=%q: want pins, nzbvault or both", c.Source)
	}
	if c.Source != readySourcePins && c.URL == "" {
		return c, errors.New("ETHER_READY_SOURCE needs ETHER_NZBVAULT_URL")
	}
	return c, nil
}

// readyBinding is one nzbvault ready slot: a movie or episode bound to one
// validated release (GET /api/v1/ready item).
type readyBinding struct {
	Slot         string `json:"slot"`
	TitleID      string `json:"title_id,omitempty"`
	Type         string `json:"type"`
	TMDBID       int64  `json:"tmdb_id,omitempty"`
	IMDBID       string `json:"imdb_id,omitempty"`
	TVDBID       int64  `json:"tvdb_id,omitempty"`
	Title        string `json:"title,omitempty"`
	Year         int    `json:"year,omitempty"`
	Season       int    `json:"season"`
	Episode      int    `json:"episode"`
	ReleaseID    string `json:"release_id"`
	NZBSHA       string `json:"nzb_sha256"`
	InnerName    string `json:"inner_name,omitempty"`
	Container    string `json:"container,omitempty"`
	Size         int64  `json:"size"`
	FactsVersion int    `json:"facts_version,omitempty"`
	SlotSince    int64  `json:"slot_since,omitempty"`
	BindingRev   int64  `json:"binding_rev,omitempty"`
}

// key is the catalogue rating key the binding plays: the TMDB movie, or the
// episode of the TMDB show. A binding without a TMDB id cannot be mapped
// locally and returns false.
func (b readyBinding) key() (core.RatingKey, bool) {
	if b.TMDBID <= 0 || b.ReleaseID == "" || b.Size <= 0 {
		return 0, false
	}
	switch b.Type {
	case "movie":
		return core.MovieKey(b.TMDBID), true
	case "tv":
		if b.Episode <= 0 || b.Season < 0 {
			return 0, false
		}
		return core.EpisodeKey(b.TMDBID, b.Season, b.Episode), true
	}
	return 0, false
}

// readyChange is one /ready/changes row (nzbvault NV-3). A bind carries the
// bound item; an unbind carries only the slot.
type readyChange struct {
	Seq        int64         `json:"seq"`
	Action     string        `json:"action"` // bind or unbind
	Slot       string        `json:"slot"`
	Reason     string        `json:"reason,omitempty"`
	BindingRev int64         `json:"binding_rev,omitempty"`
	Item       *readyBinding `json:"item,omitempty"`
}

// readyPage is one GET /api/v1/ready page; its sequence is the X-Ready-Seq
// header.
type readyPage struct {
	Items      []readyBinding `json:"items"`
	NextCursor string         `json:"next_cursor"`
}

type readyChangesPage struct {
	Changes []readyChange `json:"changes"`
	NextSeq int64         `json:"next_seq"`
	HasMore bool          `json:"has_more"`
}

// readyMirrorState is an immutable mirror snapshot, swapped atomically.
type readyMirrorState struct {
	seq   int64
	slots map[string]readyBinding
	byKey map[core.RatingKey]string
}

func newReadyMirrorState(seq int64, slots map[string]readyBinding) *readyMirrorState {
	s := &readyMirrorState{seq: seq, slots: slots, byKey: make(map[core.RatingKey]string, len(slots))}
	for slot, b := range slots {
		if k, ok := b.key(); ok {
			if prev, dup := s.byKey[k]; !dup || slot < prev {
				s.byKey[k] = slot
			}
		}
	}
	return s
}

type readyMirrorFileJSON struct {
	Seq      int64          `json:"seq"`
	Bindings []readyBinding `json:"bindings"`
}

type readyPageCache struct {
	etag  string
	items []readyBinding
	next  string
}

var errReadyGone = errors.New("nzbvault ready changes: 410 gone")

// nzbvaultReady is a webdav.ReadyLibrary backed by a local mirror of
// nzbvault's ready catalogue. Listing reads only the in-memory mirror and the
// cached catalogue; the syncer is the only code that talks to nzbvault, over
// HTTP, and it never touches Usenet or an indexer. A failed sync keeps the
// last mirror, so an nzbvault outage never empties the tree.
type nzbvaultReady struct {
	baseURL string
	token   string
	path    string
	client  *http.Client
	log     *slog.Logger
	now     func() time.Time

	// Titles reads cached catalogue titles; missing keys are omitted.
	Titles func(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.Title, error)
	// Libraries and Members back ReadyGroups; nil serves only Movies and TV.
	Libraries func(ctx context.Context) ([]core.Library, error)
	Members   func(ctx context.Context, lib core.Library, keys []core.RatingKey) (map[core.RatingKey]bool, error)
	// Warm fetches one catalogue title so later listings can map it. Only
	// the background syncer calls it, never a listing.
	Warm func(ctx context.Context, key core.RatingKey) error

	warmBatch    int
	warmSpacing  time.Duration
	warmCooldown time.Duration
	warmTried    map[core.RatingKey]time.Time // syncer goroutine only

	state    atomic.Pointer[readyMirrorState]
	unmapped atomic.Int64

	mu       sync.Mutex // serialises syncs, evictions and persistence
	pages    map[string]readyPageCache
	lastFull time.Time

	// feedbackToken authorises POST /api/v1/ready/feedback; never logged.
	feedbackToken string
	nzbs          readyNZBCache
	// feedbackWG tracks in-flight feedback posts, for tests.
	feedbackWG sync.WaitGroup
}

func newNzbvaultReady(cfg readySourceConfig, dataDir string, transport http.RoundTripper, log *slog.Logger) *nzbvaultReady {
	if log == nil {
		log = slog.Default()
	}
	n := &nzbvaultReady{
		baseURL:       cfg.URL,
		token:         cfg.Token,
		feedbackToken: cmp.Or(cfg.FeedbackToken, cfg.Token),
		client:        &http.Client{Timeout: readyMirrorHTTPTimeout, Transport: transport},
		log:           log,
		now:           time.Now,
		pages:         map[string]readyPageCache{},

		warmBatch:    readyWarmBatch,
		warmSpacing:  readyWarmSpacing,
		warmCooldown: readyWarmCooldown,
		warmTried:    map[core.RatingKey]time.Time{},
	}
	if dataDir != "" {
		n.path = filepath.Join(dataDir, readyMirrorFile)
	}
	n.state.Store(newReadyMirrorState(0, map[string]readyBinding{}))
	if err := n.load(); err != nil {
		n.log.Warn("ready mirror snapshot not loaded", "err", err)
	}
	return n
}

func (n *nzbvaultReady) load() error {
	if n.path == "" {
		return nil
	}
	b, err := os.ReadFile(n.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var f readyMirrorFileJSON
	if err := json.Unmarshal(b, &f); err != nil {
		return err
	}
	slots := make(map[string]readyBinding, len(f.Bindings))
	for _, b := range f.Bindings {
		if b.Slot != "" {
			slots[b.Slot] = b
		}
	}
	n.state.Store(newReadyMirrorState(f.Seq, slots))
	n.log.Info("ready mirror loaded", "slots", len(slots), "seq", f.Seq)
	return nil
}

// persist writes the snapshot atomically (temp file then rename).
func (n *nzbvaultReady) persist(s *readyMirrorState) error {
	if n.path == "" {
		return nil
	}
	f := readyMirrorFileJSON{Seq: s.seq, Bindings: make([]readyBinding, 0, len(s.slots))}
	for _, b := range s.slots {
		f.Bindings = append(f.Bindings, b)
	}
	sort.Slice(f.Bindings, func(i, j int) bool { return f.Bindings[i].Slot < f.Bindings[j].Slot })
	body, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(n.path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(n.path), readyMirrorFile+".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), n.path)
}

// Run syncs until ctx ends: a full sync at once, deltas every minute, and a
// full resync every six hours or when the delta feed answers 410.
func (n *nzbvaultReady) Run(ctx context.Context) {
	if err := n.Sync(ctx, true); err != nil && ctx.Err() == nil {
		n.log.Warn("ready mirror sync failed; serving last mirror", "mode", "full", "err", err)
	}
	n.warm(ctx)
	t := time.NewTicker(readyMirrorDeltaEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		full := n.now().Sub(n.lastFullAt()) >= readyMirrorFullEvery
		if err := n.Sync(ctx, full); err != nil && ctx.Err() == nil {
			n.log.Warn("ready mirror sync failed; serving last mirror", "full", full, "err", err)
		}
		n.warm(ctx)
	}
}

// warm fetches a bounded batch of mirrored titles that the catalogue has
// not cached, so the next listing can map them. It runs on the syncer
// goroutine only; ReadyEntries never calls it. Every attempted key, failed
// or not, waits warmCooldown before another try, so a missing or invalid
// TMDB id is not fetched every cycle.
func (n *nzbvaultReady) warm(ctx context.Context) (attempted int) {
	if n.Warm == nil || n.Titles == nil || n.warmBatch <= 0 {
		return 0
	}
	s := n.state.Load()
	if len(s.byKey) == 0 {
		return 0
	}
	keys := make([]core.RatingKey, 0, len(s.byKey))
	for k := range s.byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	cached, err := n.Titles(ctx, keys)
	if err != nil {
		n.log.Debug("ready catalogue warm skipped", "err", err)
		return 0
	}
	now := n.now()
	for k, at := range n.warmTried {
		if now.Sub(at) >= n.warmCooldown {
			delete(n.warmTried, k)
		}
	}
	failed := 0
	for _, k := range keys {
		if attempted >= n.warmBatch || ctx.Err() != nil {
			break
		}
		if _, ok := cached[k]; ok {
			continue
		}
		if _, ok := n.warmTried[k]; ok {
			continue
		}
		if attempted > 0 && n.warmSpacing > 0 {
			t := time.NewTimer(n.warmSpacing)
			select {
			case <-ctx.Done():
				t.Stop()
				return attempted
			case <-t.C:
			}
		}
		attempted++
		n.warmTried[k] = n.now()
		if err := n.Warm(ctx, k); err != nil {
			failed++
		}
	}
	if attempted > 0 {
		n.log.Debug("ready catalogue warm", "attempted", attempted, "failed", failed)
	}
	return attempted
}

func (n *nzbvaultReady) lastFullAt() time.Time {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.lastFull
}

// Sync runs one full or delta sync. A delta answered with 410 Gone, or a
// mirror with no sequence yet, falls back to a full sync. Any error leaves
// the current mirror in place.
func (n *nzbvaultReady) Sync(ctx context.Context, full bool) (err error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	ctx, span := telemetry.Tracer("ether").Start(ctx, "webdav.ready.mirror.sync")
	defer func() {
		if err != nil {
			span.RecordError(err)
			span.SetStatus(codes.Error, err.Error())
		}
		span.End()
	}()
	cur := n.state.Load()
	if !full && cur.seq <= 0 {
		full = true
	}
	if !full {
		err = n.syncDelta(ctx, cur)
		if errors.Is(err, errReadyGone) {
			n.log.Info("ready mirror delta feed expired; running full resync", "seq", cur.seq)
			full = true
		} else {
			span.SetAttributes(attribute.String("ready.sync.mode", "delta"), attribute.Int64("ready.seq", n.state.Load().seq))
			return err
		}
	}
	span.SetAttributes(attribute.String("ready.sync.mode", "full"))
	err = n.syncFull(ctx, cur)
	span.SetAttributes(attribute.Int64("ready.seq", n.state.Load().seq), attribute.Int("ready.slots", len(n.state.Load().slots)))
	return err
}

func (n *nzbvaultReady) syncFull(ctx context.Context, cur *readyMirrorState) error {
	slots := map[string]readyBinding{}
	pages := map[string]readyPageCache{}
	var seq int64 = -1
	cursor := ""
	for i := 0; ; i++ {
		if i > 100000 {
			return errors.New("nzbvault ready: too many pages")
		}
		q := url.Values{"limit": {strconv.Itoa(readyMirrorPageLimit)}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		prev, hasPrev := n.pages[cursor]
		etag := ""
		if hasPrev {
			etag = prev.etag
		}
		resp, err := n.get(ctx, "/api/v1/ready?"+q.Encode(), etag)
		if err != nil {
			return err
		}
		pageSeq := headerSeq(resp)
		var page readyPageCache
		switch {
		case resp.StatusCode == http.StatusNotModified && hasPrev:
			resp.Body.Close()
			page = prev
		case resp.StatusCode == http.StatusOK:
			var body readyPage
			err := decodeBody(resp, &body)
			if err != nil {
				return fmt.Errorf("nzbvault ready: decode page: %w", err)
			}
			page = readyPageCache{etag: resp.Header.Get("ETag"), items: body.Items, next: body.NextCursor}
		default:
			resp.Body.Close()
			return fmt.Errorf("nzbvault ready: status %d", resp.StatusCode)
		}
		// The first page's sequence is the floor: replaying deltas after
		// it is idempotent, so a bind during paging is never lost.
		if seq < 0 {
			seq = pageSeq
		}
		pages[cursor] = page
		for _, b := range page.items {
			if b.Slot != "" {
				slots[b.Slot] = b
			}
		}
		if page.next == "" || page.next == cursor {
			break
		}
		cursor = page.next
	}
	if seq < 0 {
		seq = 0
	}
	next := newReadyMirrorState(seq, slots)
	n.logDiff(cur, next, "full_resync")
	n.state.Store(next)
	n.pages = pages
	n.lastFull = n.now()
	if err := n.persist(next); err != nil {
		n.log.Warn("ready mirror snapshot not saved", "err", err)
	}
	return nil
}

func (n *nzbvaultReady) syncDelta(ctx context.Context, cur *readyMirrorState) error {
	seq := cur.seq
	slots := make(map[string]readyBinding, len(cur.slots))
	for k, v := range cur.slots {
		slots[k] = v
	}
	reasons := map[string]string{}
	changed := false
	for i := 0; i < 10000; i++ {
		q := url.Values{"since": {strconv.FormatInt(seq, 10)}, "limit": {strconv.Itoa(readyMirrorPageLimit)}}
		resp, err := n.get(ctx, "/api/v1/ready/changes?"+q.Encode(), "")
		if err != nil {
			return err
		}
		switch resp.StatusCode {
		case http.StatusOK:
		case http.StatusGone:
			resp.Body.Close()
			return errReadyGone
		default:
			resp.Body.Close()
			return fmt.Errorf("nzbvault ready changes: status %d", resp.StatusCode)
		}
		hseq := headerSeq(resp)
		var body readyChangesPage
		if err := decodeBody(resp, &body); err != nil {
			return fmt.Errorf("nzbvault ready changes: decode: %w", err)
		}
		pageMax := seq
		for _, c := range body.Changes {
			switch c.Action {
			case "bind":
				if c.Item == nil {
					// No item to bind (NV-3 may omit it); the
					// sequence still advances past it.
					break
				}
				b := *c.Item
				if b.BindingRev == 0 {
					b.BindingRev = c.BindingRev
				}
				if b.Slot == "" {
					b.Slot = c.Slot
				}
				slots[b.Slot] = b
				reasons[b.Slot] = c.Reason
				changed = true
			case "unbind":
				if _, ok := slots[c.Slot]; ok {
					delete(slots, c.Slot)
					changed = true
				}
				reasons[c.Slot] = c.Reason
			}
			if c.Seq > pageMax {
				pageMax = c.Seq
			}
		}
		if body.NextSeq > pageMax {
			pageMax = body.NextSeq
		}
		if hseq > pageMax && !body.HasMore {
			pageMax = hseq
		}
		advanced := pageMax > seq
		seq = pageMax
		if !body.HasMore || !advanced || len(body.Changes) == 0 {
			break
		}
	}
	if !changed && seq == cur.seq {
		return nil
	}
	next := newReadyMirrorState(seq, slots)
	n.logDiffReasons(cur, next, reasons)
	n.state.Store(next)
	if err := n.persist(next); err != nil {
		n.log.Warn("ready mirror snapshot not saved", "err", err)
	}
	return nil
}

func (n *nzbvaultReady) logDiff(old, next *readyMirrorState, reason string) {
	n.logDiffWith(old, next, func(string) string { return reason })
}

func (n *nzbvaultReady) logDiffReasons(old, next *readyMirrorState, reasons map[string]string) {
	n.logDiffWith(old, next, func(slot string) string { return reasons[slot] })
}

// logDiffWith logs one line per removed or re-bound slot. New slots are
// counted, not logged one by one.
func (n *nzbvaultReady) logDiffWith(old, next *readyMirrorState, reason func(string) string) {
	added := 0
	for slot, o := range old.slots {
		nb, ok := next.slots[slot]
		switch {
		case !ok:
			n.log.Info("ready slot removed", "slot", slot, "old_release_id", o.ReleaseID, "old_size", o.Size, "reason", reason(slot), "binding_rev", o.BindingRev)
		case nb.ReleaseID != o.ReleaseID || nb.NZBSHA != o.NZBSHA || nb.Size != o.Size:
			n.log.Info("ready slot rebound", "slot", slot, "old_release_id", o.ReleaseID, "new_release_id", nb.ReleaseID, "old_size", o.Size, "new_size", nb.Size, "reason", reason(slot), "binding_rev", nb.BindingRev)
		}
	}
	for slot := range next.slots {
		if _, ok := old.slots[slot]; !ok {
			added++
		}
	}
	if added > 0 {
		n.log.Info("ready slots bound", "count", added, "slots", len(next.slots), "seq", next.seq)
	}
}

func (n *nzbvaultReady) get(ctx context.Context, path, etag string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, n.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if n.token != "" {
		req.Header.Set("Authorization", "Bearer "+n.token)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := n.client.Do(req)
	if err != nil {
		// Strip the URL detail; it holds no secret but keep errors short.
		var uerr *url.Error
		if errors.As(err, &uerr) {
			return nil, fmt.Errorf("nzbvault ready: %s: %w", uerr.Op, uerr.Err)
		}
		return nil, err
	}
	return resp, nil
}

func headerSeq(resp *http.Response) int64 {
	v, err := strconv.ParseInt(strings.TrimSpace(resp.Header.Get("X-Ready-Seq")), 10, 64)
	if err != nil {
		return 0
	}
	return v
}

func decodeBody(resp *http.Response, v any) error {
	defer resp.Body.Close()
	return json.NewDecoder(io.LimitReader(resp.Body, readyMirrorMaxBodyBytes)).Decode(v)
}

// LookupByKey returns the binding for a playable catalogue key (movie or
// episode), for playback binding.
func (n *nzbvaultReady) LookupByKey(key core.RatingKey) (readyBinding, bool) {
	s := n.state.Load()
	slot, ok := s.byKey[key]
	if !ok {
		return readyBinding{}, false
	}
	b, ok := s.slots[slot]
	return b, ok
}

// Lookup returns the binding of one nzbvault slot.
func (n *nzbvaultReady) Lookup(slot string) (readyBinding, bool) {
	b, ok := n.state.Load().slots[slot]
	return b, ok
}

// Evict drops every slot bound to releaseID (and sha, when given) at once,
// for a playback failure. The next sync restores whatever nzbvault binds.
func (n *nzbvaultReady) Evict(releaseID, sha string) int {
	if releaseID == "" {
		return 0
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	cur := n.state.Load()
	slots := make(map[string]readyBinding, len(cur.slots))
	removed := 0
	for k, b := range cur.slots {
		if b.ReleaseID == releaseID && (sha == "" || strings.EqualFold(b.NZBSHA, sha)) {
			removed++
			continue
		}
		slots[k] = b
	}
	if removed == 0 {
		return 0
	}
	next := newReadyMirrorState(cur.seq, slots)
	n.logDiff(cur, next, "evicted")
	n.state.Store(next)
	if err := n.persist(next); err != nil {
		n.log.Warn("ready mirror snapshot not saved", "err", err)
	}
	return removed
}

// Unmapped reports how many bindings the last listing skipped because their
// title is not in the local catalogue.
func (n *nzbvaultReady) Unmapped() int64 { return n.unmapped.Load() }

// ReadyEntries maps the mirror to tree entries through the cached
// catalogue. It makes no outbound call: a binding whose title is not cached
// is skipped and counted, never fetched or listed under a provisional name.
func (n *nzbvaultReady) ReadyEntries(ctx context.Context) ([]webdav.ReadyEntry, error) {
	s := n.state.Load()
	if len(s.byKey) == 0 || n.Titles == nil {
		n.unmapped.Store(int64(len(s.slots)))
		return nil, nil
	}
	keys := make([]core.RatingKey, 0, len(s.byKey))
	for k := range s.byKey {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	titles, err := n.Titles(ctx, keys)
	if err != nil {
		return nil, err
	}
	out := make([]webdav.ReadyEntry, 0, len(keys))
	var unmapped int64 = int64(len(s.slots) - len(s.byKey))
	for _, k := range keys {
		b := s.slots[s.byKey[k]]
		t, ok := titles[k]
		if !ok {
			unmapped++
			continue
		}
		e := webdav.ReadyEntry{Item: k, ReleaseID: b.ReleaseID, NZBSHA: b.NZBSHA, Container: b.Container, Size: b.Size}
		if b.SlotSince > 0 {
			e.CheckedAt = time.Unix(b.SlotSince, 0).UTC()
		}
		switch t.Type {
		case core.TypeMovie:
			e.Key, e.Title, e.Year = k, t.Title, t.Year
		case core.TypeEpisode:
			if !t.ShowKey.Valid() || t.ShowTitle == "" {
				unmapped++
				continue
			}
			e.Key, e.Show, e.Title, e.Year = t.ShowKey, true, t.ShowTitle, t.ShowYear
			e.Season, e.Episode = b.Season, b.Episode
		default:
			unmapped++
			continue
		}
		out = append(out, e)
	}
	if prev := n.unmapped.Swap(unmapped); prev != unmapped && unmapped > 0 {
		n.log.Debug("ready mirror entries not in local catalogue", "ready_unmapped", unmapped)
	}
	return out, nil
}

// ReadyGroups lists the owner's bounded libraries with the mirrored titles
// that belong to each.
func (n *nzbvaultReady) ReadyGroups(ctx context.Context) ([]webdav.ReadyGroup, error) {
	if n.Libraries == nil || n.Members == nil {
		return nil, nil
	}
	entries, err := n.ReadyEntries(ctx)
	if err != nil {
		return nil, err
	}
	return webdav.ReadyGroupsFor(ctx, entries, n.Libraries, n.Members)
}

// compositeReady lists nzbvault bindings and owner pins together. A pin (the
// pin list holds only strict, healthy pins with a plan-derived size) overrides
// the nzbvault binding for the same item; other nzbvault slots stay listed.
type compositeReady struct {
	vault *nzbvaultReady
	pins  webdav.PinnedReady
}

func (c compositeReady) ReadyEntries(ctx context.Context) ([]webdav.ReadyEntry, error) {
	pinned, err := c.pins.ReadyEntries(ctx)
	if err != nil {
		return nil, err
	}
	vault, err := c.vault.ReadyEntries(ctx)
	if err != nil {
		return nil, err
	}
	seen := make(map[core.RatingKey]struct{}, len(pinned))
	out := make([]webdav.ReadyEntry, 0, len(pinned)+len(vault))
	for _, e := range pinned {
		seen[e.Item] = struct{}{}
		out = append(out, e)
	}
	for _, e := range vault {
		if _, ok := seen[e.Item]; ok {
			continue
		}
		out = append(out, e)
	}
	return out, nil
}

func (c compositeReady) ReadyGroups(ctx context.Context) ([]webdav.ReadyGroup, error) {
	if c.pins.Libraries == nil || c.pins.Members == nil {
		return nil, nil
	}
	entries, err := c.ReadyEntries(ctx)
	if err != nil {
		return nil, err
	}
	return webdav.ReadyGroupsFor(ctx, entries, c.pins.Libraries, c.pins.Members)
}
