package aiolib

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/schedule"
)

const (
	// DefaultRSSPollInterval is how often RSSSyncer polls Newznab RSS feeds
	// under internal/schedule (15 minutes).
	DefaultRSSPollInterval = 15 * time.Minute

	// DefaultRSSFeedLimit is the number of recent items requested per indexer
	// RSS poll (a single page = 1 API call per indexer).
	DefaultRSSFeedLimit = 100

	// DefaultRSSPlaybackBackoff is how long Run waits after yielding to active
	// playback before retrying.
	DefaultRSSPlaybackBackoff = 30 * time.Second

	// DefaultRSSMaxCandidatesPerTarget caps how many matched RSS candidates are
	// fetched and validated for one monitored slot during a single poll pass.
	DefaultRSSMaxCandidatesPerTarget = 5

	// DefaultQualityCutoff is the fallback upgrade cutoff used when a monitor's
	// quality profile does not configure an explicit cutoff or QualityOrder.
	DefaultQualityCutoff = "bluray-1080"
)

var (
	// ErrReleaseConflict is returned by Store.SwapValidatedRelease when the
	// target slot changed concurrently (for example another worker upgraded,
	// replaced, or filled the slot while validation was in progress).
	ErrReleaseConflict = errors.New("aiolib: validated release slot changed concurrently")

	// ErrProbeRejected marks a permanent container/media rejection during
	// probing (e.g. encrypted archive, corrupt container, or non-video payload)
	// so RSSSyncer blocklists the candidate in resolver_bad.
	ErrProbeRejected = errors.New("aiolib: probe rejected release")
)

// ---- blob deletion helpers ----

// NZBDeleter removes superseded .nzb payloads from storage after an atomic
// upgrade swap commits (or cleans up newly staged payloads on rollback).
// *BlobCacheNZBStore and *DurableNZBStore implement NZBDeleter directly.
type NZBDeleter interface {
	DeleteNZB(ctx context.Context, blobKey string) error
}

// DeleteNZB removes a stored .nzb blob from the blobcache namespace.
// Deleting an empty or already-absent key returns nil.
func (s *BlobCacheNZBStore) DeleteNZB(ctx context.Context, blobKey string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(blobKey) == "" {
		return nil
	}
	_, err := s.ns.Delete(blobcache.Ref(blobKey))
	return err
}

// DeleteNZB removes a stored .nzb blob from the durable blob store.
// Deleting an empty or already-absent key returns nil.
func (s *DurableNZBStore) DeleteNZB(ctx context.Context, blobKey string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(blobKey) == "" {
		return nil
	}
	_, err := s.store.Delete(s.namespace, blobcache.Ref(blobKey))
	return err
}

// BlobDeleter removes cached head/tail container blobs after an atomic upgrade
// swap commits (or cleans up newly staged blobs on rollback).
type BlobDeleter interface {
	DeleteBlob(ctx context.Context, blobKey string) error
}

// BlobDeleterFunc adapts a function to BlobDeleter.
type BlobDeleterFunc func(ctx context.Context, blobKey string) error

func (f BlobDeleterFunc) DeleteBlob(ctx context.Context, blobKey string) error {
	return f(ctx, blobKey)
}

// BlobCacheDeleter wraps a *blobcache.Namespace as a BlobDeleter for dropping
// superseded head/tail cache blobs on release upgrades.
type BlobCacheDeleter struct {
	ns *blobcache.Namespace
}

// NewBlobCacheDeleter wraps ns as a BlobDeleter.
func NewBlobCacheDeleter(ns *blobcache.Namespace) (*BlobCacheDeleter, error) {
	if ns == nil {
		return nil, errors.New("aiolib: blobcache namespace required")
	}
	return &BlobCacheDeleter{ns: ns}, nil
}

// DeleteBlob removes blobKey from the blobcache namespace. Empty or absent
// keys return nil.
func (d *BlobCacheDeleter) DeleteBlob(ctx context.Context, blobKey string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.TrimSpace(blobKey) == "" {
		return nil
	}
	_, err := d.ns.Delete(blobcache.Ref(blobKey))
	return err
}

// ---- store helpers for atomic upgrade swap ----

// SwapValidatedRelease atomically replaces the validated_releases slot
// (v.CatalogKey, v.Season, v.Episode, v.QualityProfile) inside a transaction
// and returns both the new stored row and the previous row (if any) so callers
// can drop superseded .nzb and head/tail cache blobs after commit.
//
// When expectedPrevID > 0 (upgrade mode), SwapValidatedRelease requires the
// slot to still hold a status='ready' row matching expectedPrevID and
// expectedPrevReleaseID; otherwise it rolls back and returns ErrReleaseConflict.
//
// When expectedPrevID == 0 (missing-slot mode), SwapValidatedRelease refuses
// to overwrite a concurrently inserted status='ready' row (returning
// ErrReleaseConflict), while allowing replacement of decayed/failed rows.
func (s *Store) SwapValidatedRelease(ctx context.Context, v ValidatedRelease, expectedPrevID int64, expectedPrevReleaseID string) (ValidatedRelease, *ValidatedRelease, error) {
	if v.ReleaseID == "" || v.NZBBlobKey == "" {
		return ValidatedRelease{}, nil, errors.New("aiolib: release id and nzb blob key required")
	}
	if v.Status == "" {
		v.Status = ReleaseReady
	}
	if v.Status != ReleaseReady && v.Status != ReleaseDecayed && v.Status != ReleaseFailed {
		return ValidatedRelease{}, nil, fmt.Errorf("aiolib: invalid release status %q", v.Status)
	}
	if v.CheckedAt == 0 {
		v.CheckedAt = s.unix()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ValidatedRelease{}, nil, err
	}
	defer tx.Rollback()

	var prev *ValidatedRelease
	existing, err := scanRelease(tx.QueryRowContext(ctx,
		`SELECT `+releaseCols+` FROM validated_releases WHERE catalog_key=? AND season=? AND episode=? AND quality_profile=?`,
		v.CatalogKey, v.Season, v.Episode, v.QualityProfile))
	switch {
	case err == nil:
		if expectedPrevID > 0 {
			if existing.ID != expectedPrevID || existing.ReleaseID != expectedPrevReleaseID || existing.Status != ReleaseReady {
				return ValidatedRelease{}, nil, ErrReleaseConflict
			}
		} else if existing.Status == ReleaseReady {
			return ValidatedRelease{}, nil, ErrReleaseConflict
		}
		cp := existing
		prev = &cp
	case errors.Is(err, sql.ErrNoRows):
		if expectedPrevID > 0 {
			return ValidatedRelease{}, nil, ErrReleaseConflict
		}
	default:
		return ValidatedRelease{}, nil, err
	}

	_, err = tx.ExecContext(ctx, `INSERT INTO validated_releases(catalog_key,season,episode,release_id,release_title,indexer,quality_profile,size_bytes,nzb_blob_key,status,par2_repairable,probe_json,head_blob_key,tail_blob_key,checked_at,next_check_at,check_stage)
VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(catalog_key,season,episode,quality_profile) DO UPDATE SET release_id=excluded.release_id, release_title=excluded.release_title, indexer=excluded.indexer,
 size_bytes=excluded.size_bytes, nzb_blob_key=excluded.nzb_blob_key, status=excluded.status, par2_repairable=excluded.par2_repairable, probe_json=excluded.probe_json,
 head_blob_key=excluded.head_blob_key, tail_blob_key=excluded.tail_blob_key, checked_at=excluded.checked_at, next_check_at=excluded.next_check_at, check_stage=excluded.check_stage`,
		v.CatalogKey, v.Season, v.Episode, v.ReleaseID, v.ReleaseTitle, v.Indexer, v.QualityProfile, v.SizeBytes, v.NZBBlobKey, v.Status, b2i(v.PAR2Repairable),
		v.ProbeJSON, v.HeadBlobKey, v.TailBlobKey, v.CheckedAt, v.NextCheckAt, v.CheckStage)
	if err != nil {
		return ValidatedRelease{}, nil, err
	}

	stored, err := scanRelease(tx.QueryRowContext(ctx,
		`SELECT `+releaseCols+` FROM validated_releases WHERE catalog_key=? AND season=? AND episode=? AND quality_profile=?`,
		v.CatalogKey, v.Season, v.Episode, v.QualityProfile))
	if err != nil {
		return ValidatedRelease{}, nil, err
	}
	if err := tx.Commit(); err != nil {
		return ValidatedRelease{}, nil, err
	}
	return stored, prev, nil
}

// BlobKeyInUse reports whether blobKey is still referenced by any row in
// validated_releases (as nzb_blob_key, head_blob_key, or tail_blob_key).
func (s *Store) BlobKeyInUse(ctx context.Context, blobKey string) (bool, error) {
	if strings.TrimSpace(blobKey) == "" {
		return false, nil
	}
	var one int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM validated_releases WHERE nzb_blob_key=? OR head_blob_key=? OR tail_blob_key=? LIMIT 1`,
		blobKey, blobKey, blobKey).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ---- RSS feed fetcher & Newznab adapter ----

// RSSFeedSource represents one Usenet indexer whose recent/RSS feed can be
// polled in a single API call and whose matched releases can be downloaded.
type RSSFeedSource interface {
	Name() string
	DailyCap() int
	FetchRSS(ctx context.Context, limit int) ([]core.Release, error)
	FetchNZB(ctx context.Context, rel core.Release) ([]byte, error)
}

// RSSFeedProvider returns the currently enabled Usenet RSS feed sources.
type RSSFeedProvider interface {
	FeedSources() []RSSFeedSource
}

type staticRSSFeeds []RSSFeedSource

func (s staticRSSFeeds) FeedSources() []RSSFeedSource {
	return append([]RSSFeedSource(nil), s...)
}

// StaticRSSFeeds returns an RSSFeedProvider serving a fixed slice of sources.
func StaticRSSFeeds(sources ...RSSFeedSource) RSSFeedProvider {
	return staticRSSFeeds(append([]RSSFeedSource(nil), sources...))
}

type newznabRSSSource struct {
	mgr  *newznab.Manager
	feed core.ReleaseFeed
}

func (n newznabRSSSource) Name() string  { return n.feed.Name }
func (n newznabRSSSource) DailyCap() int { return n.feed.DailyLimit }

func (n newznabRSSSource) FetchRSS(ctx context.Context, limit int) ([]core.Release, error) {
	pageLimit := limit
	if pageLimit <= 0 {
		pageLimit = DefaultRSSFeedLimit
	}
	if n.feed.PageMax > 0 && n.feed.PageMax < pageLimit {
		pageLimit = n.feed.PageMax
	}
	if pageLimit > 100 {
		pageLimit = 100
	}
	return n.mgr.Recent(ctx, n.feed.ID, 0, pageLimit)
}

func (n newznabRSSSource) FetchNZB(ctx context.Context, rel core.Release) ([]byte, error) {
	if rel.IndexerID == "" {
		rel.IndexerID = n.feed.ID
	}
	if rel.Indexer == "" {
		rel.Indexer = n.feed.Name
	}
	return n.mgr.FetchNZB(ctx, rel)
}

type newznabRSSProvider struct {
	mgr *newznab.Manager
}

// NewznabRSSProvider wraps Ether's *newznab.Manager as an RSSFeedProvider,
// exposing all enabled, feed-capable Usenet indexers.
func NewznabRSSProvider(mgr *newznab.Manager) RSSFeedProvider {
	return newznabRSSProvider{mgr: mgr}
}

func (p newznabRSSProvider) FeedSources() []RSSFeedSource {
	if p.mgr == nil {
		return nil
	}
	feeds := p.mgr.FeedSources()
	out := make([]RSSFeedSource, 0, len(feeds))
	for _, f := range feeds {
		if !f.Supported || f.AnimeOnly {
			continue
		}
		if f.Protocol != "" && f.Protocol != core.ProtocolUsenet {
			continue
		}
		out = append(out, newznabRSSSource{mgr: p.mgr, feed: f})
	}
	return out
}

// ---- monitor metadata & optional probe hook ----

// EpisodeKey identifies a season/episode pair within a show.
type EpisodeKey struct {
	Season  int
	Episode int
}

// MonitorMetadata carries catalog title metadata for matching RSS release names
// against a library_monitors row via internal/releaseparse.
type MonitorMetadata struct {
	Title     string
	AltTitles []string
	Year      int
	IMDBID    string
	// AirDates optionally maps (season, episode) to "YYYY-MM-DD" for matching
	// daily/air-date release names when library_episode_monitors.air_date is 0.
	AirDates map[EpisodeKey]string
}

// MonitorMetadataResolver looks up title metadata for a Monitor row so RSS
// items without TMDB/TVDB IDs can be matched by parsed title and year.
type MonitorMetadataResolver interface {
	ResolveMonitorMetadata(ctx context.Context, mon Monitor) (MonitorMetadata, error)
}

// MonitorMetadataResolverFunc adapts a function to MonitorMetadataResolver.
type MonitorMetadataResolverFunc func(ctx context.Context, mon Monitor) (MonitorMetadata, error)

func (f MonitorMetadataResolverFunc) ResolveMonitorMetadata(ctx context.Context, mon Monitor) (MonitorMetadata, error) {
	return f(ctx, mon)
}

// ReleaseProber optionally fetches head/tail container ranges and validates
// container tracks/codecs for a release that passed STAT + PAR2 checks.
// Errors wrapping ErrProbeRejected or RejectionError are treated as permanent
// release failures and cause RSSSyncer to blocklist the candidate in resolver_bad.
type ReleaseProber interface {
	Probe(ctx context.Context, rel core.Release, nzbData []byte, verdict Verdict) (ProbeResult, error)
}

// ReleaseProberFunc adapts a function to ReleaseProber.
type ReleaseProberFunc func(ctx context.Context, rel core.Release, nzbData []byte, verdict Verdict) (ProbeResult, error)

func (f ReleaseProberFunc) Probe(ctx context.Context, rel core.Release, nzbData []byte, verdict Verdict) (ProbeResult, error) {
	return f(ctx, rel, nzbData, verdict)
}

// ---- quality evaluation & cutoffs ----

// QualityPolicy defines the allowed qualities, ranking order, and automatic
// upgrade cutoff for a named quality profile.
type QualityPolicy struct {
	// Profile holds Ether's quality profile constraints (QualityOrder,
	// MinHeight, MaxHeight, FallbackBelowMin, AllowCam, AllowHDR,
	// AllowDolbyVision).
	Profile core.QualityProfile
	// Cutoff is the target quality at or above which automatic upgrades stop
	// (e.g. "bluray-1080", "webdl-1080", "remux-2160", a QualityItem.Name in
	// Profile.QualityOrder, or a resolution like "1080p").
	// When empty: uses Profile.QualityOrder[0] if QualityOrder is non-empty,
	// otherwise "bluray-<MaxHeight>" if MaxHeight > 0, otherwise
	// DefaultQualityCutoff ("bluray-1080").
	Cutoff string
	// DisableUpgrades prevents automatic upgrades for items using this policy
	// while still allowing RSS sync to fill missing monitored slots.
	DisableUpgrades bool
	// AllowProperRepackUpgrades allows a PROPER/REPACK or higher revision at
	// the same quality tier to upgrade an existing release that is still below
	// cutoff.
	AllowProperRepackUpgrades bool
	// EnforceHDR applies Profile.AllowHDR and Profile.AllowDolbyVision as hard
	// filters when judging candidates.
	EnforceHDR bool
}

// QualityEvaluator decides candidate eligibility, cutoff satisfaction, and
// upgrade ordering for a monitor's quality profile.
type QualityEvaluator interface {
	Acceptable(qualityProfile string, candidate core.Release) bool
	BelowCutoff(qualityProfile string, existing ValidatedRelease) bool
	IsUpgrade(qualityProfile string, existing ValidatedRelease, candidate core.Release) bool
	Compare(qualityProfile string, a, b core.Release) int
}

// ProfileQualityEvaluator evaluates release quality and cutoffs using per-name
// QualityPolicy entries with an optional fallback DefaultPolicy.
type ProfileQualityEvaluator struct {
	Policies      map[string]QualityPolicy
	DefaultPolicy QualityPolicy
}

// NewProfileQualityEvaluator builds a ProfileQualityEvaluator from a map of
// profile name -> QualityPolicy and an optional fallback policy.
func NewProfileQualityEvaluator(policies map[string]QualityPolicy, fallback QualityPolicy) *ProfileQualityEvaluator {
	cp := make(map[string]QualityPolicy, len(policies))
	for k, v := range policies {
		cp[k] = v
	}
	return &ProfileQualityEvaluator{
		Policies:      cp,
		DefaultPolicy: fallback,
	}
}

func (e *ProfileQualityEvaluator) policyFor(name string) QualityPolicy {
	if e == nil {
		return QualityPolicy{}
	}
	if p, ok := e.Policies[name]; ok {
		return p
	}
	if name != "" {
		for k, v := range e.Policies {
			if strings.EqualFold(k, name) {
				return v
			}
		}
	}
	return e.DefaultPolicy
}

// Acceptable reports whether candidate satisfies the quality policy's floor,
// ceiling, pre-release, HDR, and QualityOrder rules.
func (e *ProfileQualityEvaluator) Acceptable(qualityProfile string, candidate core.Release) bool {
	if candidate.Password {
		return false
	}
	if candidate.Protocol != "" && candidate.Protocol != core.ProtocolUsenet {
		return false
	}
	pol := e.policyFor(qualityProfile)
	info := ensureParsedInfo(candidate)
	if !pol.Profile.AllowCam && (info.Source == core.SourceCam || info.Source == core.SourceScreener) {
		return false
	}
	if pol.Profile.MaxHeight > 0 && info.Height > pol.Profile.MaxHeight {
		return false
	}
	if pol.Profile.MinHeight > 0 && !pol.Profile.FallbackBelowMin && info.Height > 0 && info.Height < pol.Profile.MinHeight {
		return false
	}
	if pol.EnforceHDR {
		if info.DolbyVision && !pol.Profile.AllowDolbyVision && !(info.HDR10 && pol.Profile.AllowHDR) {
			return false
		}
		if info.HDR10 && !info.DolbyVision && !pol.Profile.AllowHDR {
			return false
		}
	}
	if len(pol.Profile.QualityOrder) > 0 {
		_, ok := qualityOrderRank(pol.Profile.QualityOrder, info)
		return ok
	}
	return true
}

// BelowCutoff reports whether existing has quality strictly below the profile's
// cutoff and upgrades are enabled.
func (e *ProfileQualityEvaluator) BelowCutoff(qualityProfile string, existing ValidatedRelease) bool {
	pol := e.policyFor(qualityProfile)
	if pol.DisableUpgrades {
		return false
	}
	info := releaseparse.Parse(existing.ReleaseTitle)
	curRank := qualityRankForPolicy(pol, info)
	cutoffRank := cutoffRankForPolicy(pol)
	return curRank < cutoffRank
}

// IsUpgrade reports whether candidate is a valid upgrade over existing under
// qualityProfile.
func (e *ProfileQualityEvaluator) IsUpgrade(qualityProfile string, existing ValidatedRelease, candidate core.Release) bool {
	pol := e.policyFor(qualityProfile)
	if pol.DisableUpgrades {
		return false
	}
	if !e.Acceptable(qualityProfile, candidate) {
		return false
	}
	if !e.BelowCutoff(qualityProfile, existing) {
		return false
	}
	candID := releaseIDFor(candidate)
	if existing.ReleaseID != "" && candID == existing.ReleaseID {
		return false
	}
	if existing.ReleaseTitle != "" && strings.EqualFold(strings.TrimSpace(existing.ReleaseTitle), strings.TrimSpace(candidate.Name)) {
		return false
	}
	curInfo := releaseparse.Parse(existing.ReleaseTitle)
	candInfo := ensureParsedInfo(candidate)
	curRank := qualityRankForPolicy(pol, curInfo)
	candRank := qualityRankForPolicy(pol, candInfo)
	if candRank != curRank {
		return candRank > curRank
	}
	if pol.AllowProperRepackUpgrades {
		return releaseRevisionScore(candInfo) > releaseRevisionScore(curInfo)
	}
	return false
}

// Compare orders two candidates under qualityProfile: positive if a is higher
// quality than b, negative if lower, zero if equal.
func (e *ProfileQualityEvaluator) Compare(qualityProfile string, a, b core.Release) int {
	pol := e.policyFor(qualityProfile)
	aInfo := ensureParsedInfo(a)
	bInfo := ensureParsedInfo(b)
	aRank := qualityRankForPolicy(pol, aInfo)
	bRank := qualityRankForPolicy(pol, bInfo)
	if aRank != bRank {
		if aRank > bRank {
			return 1
		}
		return -1
	}
	aRev := releaseRevisionScore(aInfo)
	bRev := releaseRevisionScore(bInfo)
	if aRev != bRev {
		if aRev > bRev {
			return 1
		}
		return -1
	}
	if a.Score != b.Score {
		if a.Score > b.Score {
			return 1
		}
		return -1
	}
	if a.Grabs != b.Grabs {
		if a.Grabs > b.Grabs {
			return 1
		}
		return -1
	}
	if !a.PubDate.Equal(b.PubDate) {
		if a.PubDate.After(b.PubDate) {
			return 1
		}
		return -1
	}
	if a.Size != b.Size {
		if a.Size > b.Size {
			return 1
		}
		return -1
	}
	return 0
}

func releaseRevisionScore(info core.ReleaseInfo) int {
	score := 0
	if info.Repack {
		score = max(score, 1)
	}
	if info.Proper {
		score = max(score, 2)
	}
	if info.Revision > 1 {
		score = max(score, info.Revision)
	}
	return score
}

func releaseQualityKey(info core.ReleaseInfo) string {
	h := info.Height
	if h <= 0 && info.Source == core.SourceDVD {
		h = 480
	}
	if h <= 0 {
		return ""
	}
	src := string(info.Source)
	if src == "" {
		src = "unknown"
	}
	return fmt.Sprintf("%s-%d", src, h)
}

func qualityOrderRank(order []core.QualityItem, info core.ReleaseInfo) (int, bool) {
	key := releaseQualityKey(info)
	if key == "" {
		return 0, false
	}
	for i, item := range order {
		for _, q := range item.Qualities {
			if strings.EqualFold(normalizeQualitySpec(q), key) {
				// Index 0 is highest priority -> highest numeric rank.
				return len(order) - i, true
			}
		}
	}
	return 0, false
}

func qualityRankForPolicy(pol QualityPolicy, info core.ReleaseInfo) int {
	if len(pol.Profile.QualityOrder) > 0 {
		if r, ok := qualityOrderRank(pol.Profile.QualityOrder, info); ok {
			return r
		}
		return 0
	}
	return standardQualityRank(info)
}

func cutoffRankForPolicy(pol QualityPolicy) int {
	cutoff := strings.TrimSpace(pol.Cutoff)
	if len(pol.Profile.QualityOrder) > 0 {
		if cutoff == "" {
			return len(pol.Profile.QualityOrder) // top item (index 0)
		}
		norm := normalizeQualitySpec(cutoff)
		for i, item := range pol.Profile.QualityOrder {
			if item.Name != "" && strings.EqualFold(strings.TrimSpace(item.Name), cutoff) {
				return len(pol.Profile.QualityOrder) - i
			}
			for _, q := range item.Qualities {
				if strings.EqualFold(normalizeQualitySpec(q), norm) {
					return len(pol.Profile.QualityOrder) - i
				}
			}
		}
		return len(pol.Profile.QualityOrder)
	}
	if cutoff == "" {
		if pol.Profile.MaxHeight > 0 {
			cutoff = fmt.Sprintf("bluray-%d", pol.Profile.MaxHeight)
		} else {
			cutoff = DefaultQualityCutoff
		}
	}
	return parseStandardQualitySpecRank(cutoff)
}

func normalizeQualitySpec(spec string) string {
	s := strings.ToLower(strings.TrimSpace(spec))
	s = strings.ReplaceAll(s, " ", "-")
	s = strings.ReplaceAll(s, "web-dl", "webdl")
	s = strings.ReplaceAll(s, "blu-ray", "bluray")
	if src, rest, ok := strings.Cut(s, "-"); ok {
		rest = strings.TrimSuffix(rest, "p")
		return src + "-" + rest
	}
	return strings.TrimSuffix(s, "p")
}

func parseStandardQualitySpecRank(spec string) int {
	norm := normalizeQualitySpec(spec)
	if norm == "" {
		return standardQualityRank(core.ReleaseInfo{Source: core.SourceBluRay, Height: 1080})
	}
	if srcStr, hStr, ok := strings.Cut(norm, "-"); ok {
		h, _ := strconv.Atoi(hStr)
		var src core.Source
		if srcStr != "unknown" {
			src = core.Source(srcStr)
		}
		return standardQualityRank(core.ReleaseInfo{Source: src, Height: h})
	}
	if h, err := strconv.Atoi(norm); err == nil && h > 0 {
		// Bare resolution cutoff like "1080p" is satisfied by any 1080p release.
		return standardQualityRank(core.ReleaseInfo{Source: core.SourceUnknown, Height: h})
	}
	return standardQualityRank(releaseparse.Parse(spec))
}

func standardQualityRank(info core.ReleaseInfo) int {
	switch info.Source {
	case core.SourceCam:
		return 10
	case core.SourceScreener:
		return 20
	}
	h := info.Height
	if h <= 0 && info.Source == core.SourceDVD {
		h = 480
	}
	var heightTier int
	switch {
	case h <= 0:
		heightTier = 0
	case h <= 480:
		heightTier = 1
	case h <= 576:
		heightTier = 2
	case h <= 720:
		heightTier = 3
	case h <= 1080:
		heightTier = 4
	default:
		heightTier = 5
	}
	var sourceTier int
	switch info.Source {
	case core.SourceDVD:
		sourceTier = 2
	case core.SourceHDTV:
		sourceTier = 3
	case core.SourceWEBRip:
		sourceTier = 4
	case core.SourceWEBDL:
		sourceTier = 5
	case core.SourceBluRay:
		sourceTier = 6
	case core.SourceRemux:
		sourceTier = 7
	default:
		if heightTier > 0 {
			sourceTier = 1
		}
	}
	if heightTier == 0 && sourceTier == 0 {
		return 0
	}
	return heightTier*100 + sourceTier
}

// ---- RSS syncer ----

// RSSFeedPollResult describes the outcome of polling one RSS feed source.
type RSSFeedPollResult struct {
	Indexer         string
	ItemsFetched    int
	BudgetExhausted bool
	Err             error
}

// RSSMatchKind indicates whether a matched slot was missing or an upgrade.
type RSSMatchKind string

const (
	RSSMatchMissing RSSMatchKind = "missing"
	RSSMatchUpgrade RSSMatchKind = "upgrade"
)

// RSSActionOutcome classifies the outcome for one matched monitored slot.
type RSSActionOutcome string

const (
	RSSOutcomeInstalled       RSSActionOutcome = "installed"
	RSSOutcomeUpgraded        RSSActionOutcome = "upgraded"
	RSSOutcomeFailedPreserved RSSActionOutcome = "failed_preserved"
	RSSOutcomeFailed          RSSActionOutcome = "failed"
	RSSOutcomeBudgetExhausted RSSActionOutcome = "budget_exhausted"
	RSSOutcomeConflict        RSSActionOutcome = "conflict"
	RSSOutcomeYielded         RSSActionOutcome = "yielded"
	RSSOutcomeSkipped         RSSActionOutcome = "skipped"
)

// RSSSlotResult records the outcome of processing one matched monitored slot.
type RSSSlotResult struct {
	CatalogKey               int64
	Season                   int
	Episode                  int
	QualityProfile           string
	Kind                     RSSMatchKind
	Outcome                  RSSActionOutcome
	PreviousRelease          *ValidatedRelease
	Release                  *ValidatedRelease
	Verdict                  *Verdict
	CandidatesMatched        int
	CandidatesTried          int
	CandidatesSkippedBlocked int
	Blocklisted              []string
	DroppedBlobs             []string
	Reason                   string
	Err                      error
}

// RSSPollSummary aggregates the results of one RSSSyncer.PollOnce pass.
type RSSPollSummary struct {
	FeedsPolled     int
	ItemsFetched    int
	ItemsMatched    int
	TargetsMatched  int
	Installed       int
	Upgraded        int
	Failed          int
	FailedPreserved int
	BudgetExhausted int
	Yielded         bool
	Feeds           []RSSFeedPollResult
	Results         []RSSSlotResult
}

// RSSSyncDeps groups the dependencies of RSSSyncer.
type RSSSyncDeps struct {
	Store          *Store
	Feeds          RSSFeedProvider
	Validator      ReleaseValidator
	NZBStore       NZBStore
	NZBDeleter     NZBDeleter              // optional; defaults to NZBStore.(NZBDeleter) when implemented
	CacheBlobs     BlobDeleter             // optional; drops superseded head/tail cache blobs on upgrade
	Prober         ReleaseProber           // optional; runs head/tail container probe before atomic swap
	Blocklist      ReleaseBlocklist        // optional; recommended in production (*resolver.Service)
	Metadata       MonitorMetadataResolver // optional; enables title/year/alias matching when RSS lacks TMDB/TVDB IDs
	Quality        QualityEvaluator        // optional; defaults to ProfileQualityEvaluator with DefaultQualityCutoff
	PlaybackActive func() bool             // optional; when true, RSS validation yields to active playback
}

// RSSSyncOptions configures RSSSyncer. Zero fields take defaults.
type RSSSyncOptions struct {
	// PollInterval is how often Run polls configured RSS feeds via
	// internal/schedule. Defaults to DefaultRSSPollInterval (15m).
	PollInterval time.Duration
	// FeedLimit is the number of recent items requested per RSS poll (1 page).
	// Defaults to DefaultRSSFeedLimit (100).
	FeedLimit int
	// InteractiveReserve is the fraction (0, 1] of each indexer's daily API
	// limit reserved strictly for interactive / play-time searches.
	// Defaults to DefaultInteractiveReserve (0.20).
	InteractiveReserve float64
	// DefaultDailyCap is used when a feed source reports DailyCap() <= 0.
	// Defaults to DefaultIndexerDailyCap (0 = unlimited).
	DefaultDailyCap int
	// MaxCandidatesPerTarget caps how many matched RSS candidates are fetched
	// and validated per monitored slot during one poll.
	// Defaults to DefaultRSSMaxCandidatesPerTarget (5).
	MaxCandidatesPerTarget int
	// InitialRecheckInterval sets next_check_at for newly installed or upgraded
	// validated releases (stage 0). Defaults to DefaultInitialRecheckInterval (24h).
	InitialRecheckInterval time.Duration
	// PlaybackBackoff is how long Run waits after yielding to active playback
	// before retrying. Defaults to DefaultRSSPlaybackBackoff (30s).
	PlaybackBackoff time.Duration
	// Now overrides the clock. Nil inherits deps.Store's clock (or time.Now).
	Now func() time.Time
	// Logger overrides the logger. Nil uses slog.Default().
	Logger *slog.Logger
}

// RSSSyncer periodically polls configured Newznab RSS feeds (~1 API call per
// indexer per poll), matches newly posted items against monitored missing
// titles/episodes and below-cutoff ready releases, validates matched .nzb
// releases (STAT + PAR2 + optional container probe), and atomically swaps
// upgrades into validated_releases while preserving existing ready releases on
// failure.
type RSSSyncer struct {
	store          *Store
	feeds          RSSFeedProvider
	validator      ReleaseValidator
	nzbStore       NZBStore
	nzbDeleter     NZBDeleter
	cacheBlobs     BlobDeleter
	prober         ReleaseProber
	blocklist      ReleaseBlocklist
	metadata       MonitorMetadataResolver
	quality        QualityEvaluator
	playbackActive func() bool
	opts           RSSSyncOptions
	log            *slog.Logger
	wakeCh         chan struct{}
}

// NewRSSSyncer validates dependencies and constructs an RSSSyncer.
func NewRSSSyncer(deps RSSSyncDeps, opts RSSSyncOptions) (*RSSSyncer, error) {
	if deps.Store == nil {
		return nil, errors.New("aiolib: store required")
	}
	if deps.Feeds == nil {
		return nil, errors.New("aiolib: rss feed provider required")
	}
	if deps.Validator == nil {
		return nil, errors.New("aiolib: release validator required")
	}
	if deps.NZBStore == nil {
		return nil, errors.New("aiolib: nzb store required")
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultRSSPollInterval
	}
	if opts.FeedLimit <= 0 {
		opts.FeedLimit = DefaultRSSFeedLimit
	}
	if opts.InteractiveReserve <= 0 {
		opts.InteractiveReserve = DefaultInteractiveReserve
	}
	if opts.InteractiveReserve > 1 {
		opts.InteractiveReserve = 1
	}
	if opts.DefaultDailyCap <= 0 {
		opts.DefaultDailyCap = DefaultIndexerDailyCap
	}
	if opts.MaxCandidatesPerTarget <= 0 {
		opts.MaxCandidatesPerTarget = DefaultRSSMaxCandidatesPerTarget
	}
	if opts.InitialRecheckInterval <= 0 {
		opts.InitialRecheckInterval = DefaultInitialRecheckInterval
	}
	if opts.PlaybackBackoff <= 0 {
		opts.PlaybackBackoff = DefaultRSSPlaybackBackoff
	}
	if opts.Now == nil {
		if deps.Store.now != nil {
			opts.Now = deps.Store.now
		} else {
			opts.Now = time.Now
		}
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	nzbDel := deps.NZBDeleter
	if nzbDel == nil {
		if d, ok := deps.NZBStore.(NZBDeleter); ok {
			nzbDel = d
		}
	}
	qual := deps.Quality
	if qual == nil {
		qual = NewProfileQualityEvaluator(nil, QualityPolicy{})
	}
	return &RSSSyncer{
		store:          deps.Store,
		feeds:          deps.Feeds,
		validator:      deps.Validator,
		nzbStore:       deps.NZBStore,
		nzbDeleter:     nzbDel,
		cacheBlobs:     deps.CacheBlobs,
		prober:         deps.Prober,
		blocklist:      deps.Blocklist,
		metadata:       deps.Metadata,
		quality:        qual,
		playbackActive: deps.PlaybackActive,
		opts:           opts,
		log:            log,
		wakeCh:         make(chan struct{}, 1),
	}, nil
}

// Wake nudges a running RSSSyncer loop to run an RSS poll pass immediately.
func (r *RSSSyncer) Wake() {
	select {
	case r.wakeCh <- struct{}{}:
	default:
	}
}

// Run periodically polls configured RSS feeds using internal/schedule
// wall-clock deadlines until ctx is cancelled.
func (r *RSSSyncer) Run(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		summary, err := r.PollOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r.log.Warn("aiolib: rss poll pass failed", "err", err)
		}
		if summary.Yielded {
			if !r.wait(ctx, r.opts.PlaybackBackoff) {
				return ctx.Err()
			}
			continue
		}
		if !r.wait(ctx, r.opts.PollInterval) {
			return ctx.Err()
		}
	}
}

func (r *RSSSyncer) wait(ctx context.Context, interval time.Duration) bool {
	d := schedule.New(r.opts.Now(), interval)
	for ctx.Err() == nil {
		left := d.Remaining(r.opts.Now())
		if left == 0 {
			return true
		}
		t := time.NewTimer(min(left, schedule.MaxWait))
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-r.wakeCh:
			t.Stop()
			return ctx.Err() == nil
		case <-t.C:
		}
	}
	return false
}

// PollOnce performs one full RSS sync pass:
//  1. Loads monitored missing and below-cutoff upgrade-eligible slots.
//  2. Polls each enabled RSS feed source once (respecting per-indexer daily
//     background budgets).
//  3. Parses RSS items via internal/releaseparse and matches them against
//     monitored slots without issuing per-title searches.
//  4. For each matched slot, ranks candidates best-first, filters blocklisted
//     releases, fetches .nzb (budgeted), runs full STAT+PAR2 + optional probe
//     validation, and atomically swaps winners into validated_releases while
//     dropping old .nzb/cache blobs on upgrade and preserving existing ready
//     releases on failure.
func (r *RSSSyncer) PollOnce(ctx context.Context) (RSSPollSummary, error) {
	if err := ctx.Err(); err != nil {
		return RSSPollSummary{}, err
	}
	started := r.opts.Now()
	if r.isPlaybackActive() {
		r.log.Debug("aiolib: rss poll yielded; playback active")
		return RSSPollSummary{Yielded: true}, nil
	}

	targets, err := r.loadTargets(ctx)
	if err != nil {
		return RSSPollSummary{}, err
	}

	sources := r.feeds.FeedSources()
	if len(sources) == 0 || len(targets) == 0 {
		r.log.Debug("aiolib: rss poll skipped",
			"sources", len(sources),
			"targets", len(targets),
			"duration", r.opts.Now().Sub(started),
		)
		return RSSPollSummary{}, nil
	}
	r.log.Debug("aiolib: rss poll started",
		"sources", len(sources),
		"targets", len(targets),
	)

	var (
		summary     RSSPollSummary
		sourceByIdx = make(map[string]RSSFeedSource, len(sources))
		rawItems    []core.Release
	)

	// Poll each enabled RSS feed at most once per pass (1 API call per indexer).
	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		name := src.Name()
		sourceByIdx[name] = src
		feedRes := RSSFeedPollResult{Indexer: name}

		capVal := r.effectiveCap(src.DailyCap())
		allowed, berr := r.store.TryReserveBackgroundCapped(ctx, name, capVal, r.opts.InteractiveReserve)
		if berr != nil {
			feedRes.Err = fmt.Errorf("budget reserve %s: %w", name, berr)
			summary.Feeds = append(summary.Feeds, feedRes)
			r.log.Debug("aiolib: rss feed budget reserve failed", "indexer", name, "err", berr)
			continue
		}
		if !allowed {
			feedRes.BudgetExhausted = true
			summary.BudgetExhausted++
			summary.Feeds = append(summary.Feeds, feedRes)
			r.log.Debug("aiolib: rss feed skipped; budget exhausted", "indexer", name)
			continue
		}

		items, ferr := src.FetchRSS(ctx, r.opts.FeedLimit)
		if ferr != nil {
			if ctx.Err() != nil {
				return summary, ctx.Err()
			}
			if errors.Is(ferr, core.ErrBudgetExhausted) {
				feedRes.BudgetExhausted = true
				summary.BudgetExhausted++
			} else {
				feedRes.Err = ferr
			}
			summary.Feeds = append(summary.Feeds, feedRes)
			r.log.Debug("aiolib: rss feed fetch failed",
				"indexer", name,
				"budget_exhausted", feedRes.BudgetExhausted,
				"err", ferr,
			)
			continue
		}

		summary.FeedsPolled++
		feedRes.ItemsFetched = len(items)
		summary.ItemsFetched += len(items)
		summary.Feeds = append(summary.Feeds, feedRes)

		usable := 0
		for _, item := range items {
			if item.Protocol != "" && item.Protocol != core.ProtocolUsenet {
				continue
			}
			if item.Password {
				continue
			}
			if item.Indexer == "" {
				item.Indexer = name
			}
			item.ID = releaseIDFor(item)
			item.Info = ensureParsedInfo(item)
			rawItems = append(rawItems, item)
			usable++
		}
		r.log.Debug("aiolib: rss feed polled",
			"indexer", name,
			"items_fetched", len(items),
			"usable_items", usable,
		)
	}

	if len(rawItems) == 0 {
		r.log.Debug("aiolib: rss poll completed",
			"feeds_polled", summary.FeedsPolled,
			"items_fetched", summary.ItemsFetched,
			"items_matched", 0,
			"targets_matched", 0,
			"budget_exhausted", summary.BudgetExhausted,
			"duration", r.opts.Now().Sub(started),
		)
		return summary, nil
	}

	merged := dedupeReleases(rawItems)
	matchedByTarget := make(map[int][]core.Release)
	matchedItemSet := make(map[string]struct{})
	for _, item := range merged {
		for idx, tgt := range targets {
			if !r.matchesTarget(item, tgt) {
				continue
			}
			matchedByTarget[idx] = append(matchedByTarget[idx], item)
			matchedItemSet[item.ID] = struct{}{}
		}
	}
	summary.ItemsMatched = len(matchedItemSet)
	summary.TargetsMatched = len(matchedByTarget)
	r.log.Debug("aiolib: rss items matched",
		"deduped_items", len(merged),
		"items_matched", summary.ItemsMatched,
		"targets_matched", summary.TargetsMatched,
	)
	if len(matchedByTarget) == 0 {
		r.log.Debug("aiolib: rss poll completed",
			"feeds_polled", summary.FeedsPolled,
			"items_fetched", summary.ItemsFetched,
			"items_matched", 0,
			"targets_matched", 0,
			"budget_exhausted", summary.BudgetExhausted,
			"duration", r.opts.Now().Sub(started),
		)
		return summary, nil
	}

	// Process matched targets in deterministic order.
	targetIndices := make([]int, 0, len(matchedByTarget))
	for idx := range matchedByTarget {
		targetIndices = append(targetIndices, idx)
	}
	sort.Ints(targetIndices)

	for _, idx := range targetIndices {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		if r.isPlaybackActive() {
			summary.Yielded = true
			r.log.Debug("aiolib: rss poll yielded; playback active",
				"feeds_polled", summary.FeedsPolled,
				"installed", summary.Installed,
				"upgraded", summary.Upgraded,
				"duration", r.opts.Now().Sub(started),
			)
			return summary, nil
		}
		slotRes, serr := r.processMatchedTarget(ctx, targets[idx], matchedByTarget[idx], sourceByIdx)
		summary.Results = append(summary.Results, slotRes)
		switch slotRes.Outcome {
		case RSSOutcomeInstalled:
			summary.Installed++
		case RSSOutcomeUpgraded:
			summary.Upgraded++
		case RSSOutcomeFailed:
			summary.Failed++
		case RSSOutcomeFailedPreserved:
			summary.FailedPreserved++
		case RSSOutcomeBudgetExhausted:
			summary.BudgetExhausted++
		case RSSOutcomeYielded:
			summary.Yielded = true
			if ctx.Err() != nil {
				return summary, ctx.Err()
			}
			r.log.Debug("aiolib: rss poll yielded",
				"feeds_polled", summary.FeedsPolled,
				"installed", summary.Installed,
				"upgraded", summary.Upgraded,
				"duration", r.opts.Now().Sub(started),
			)
			return summary, nil
		}
		if serr != nil && ctx.Err() != nil {
			return summary, ctx.Err()
		}
	}

	r.log.Debug("aiolib: rss poll completed",
		"feeds_polled", summary.FeedsPolled,
		"items_fetched", summary.ItemsFetched,
		"items_matched", summary.ItemsMatched,
		"targets_matched", summary.TargetsMatched,
		"installed", summary.Installed,
		"upgraded", summary.Upgraded,
		"failed", summary.Failed,
		"failed_preserved", summary.FailedPreserved,
		"budget_exhausted", summary.BudgetExhausted,
		"duration", r.opts.Now().Sub(started),
	)
	return summary, nil
}

type rssTarget struct {
	monitor        Monitor
	meta           MonitorMetadata
	season         int
	episode        int
	airDate        int64
	kind           RSSMatchKind
	existing       *ValidatedRelease // non-nil when kind == RSSMatchUpgrade
	expectedTitles []string
}

func (r *RSSSyncer) loadTargets(ctx context.Context) ([]rssTarget, error) {
	monitors, err := r.store.ListMonitors(ctx, MonitorFilter{})
	if err != nil {
		return nil, err
	}
	var targets []rssTarget
	for _, mon := range monitors {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if mon.MonitorMode == ModeNone {
			continue
		}

		var meta MonitorMetadata
		if r.metadata != nil {
			m, merr := r.metadata.ResolveMonitorMetadata(ctx, mon)
			if merr != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if !errors.Is(merr, ErrNotFound) && !errors.Is(merr, core.ErrNotFound) {
					r.log.Warn("aiolib: rss metadata lookup failed", "catalog_key", mon.CatalogKey, "err", merr)
				}
			} else {
				meta = m
			}
		}
		expectedTitles := collectExpectedTitles(meta)

		rels, err := r.store.ListValidatedReleases(ctx, mon.CatalogKey)
		if err != nil {
			return nil, err
		}
		bySlot := make(map[EpisodeKey]ValidatedRelease, len(rels))
		for _, rel := range rels {
			if rel.QualityProfile == mon.QualityProfile {
				bySlot[EpisodeKey{Season: rel.Season, Episode: rel.Episode}] = rel
			}
		}

		switch mon.MediaType {
		case MediaMovie:
			existing, ok := bySlot[EpisodeKey{Season: 0, Episode: 0}]
			if ok && existing.Status == ReleaseReady {
				if r.quality.BelowCutoff(mon.QualityProfile, existing) {
					cp := existing
					targets = append(targets, rssTarget{
						monitor:        mon,
						meta:           meta,
						kind:           RSSMatchUpgrade,
						existing:       &cp,
						expectedTitles: expectedTitles,
					})
				}
			} else if mon.MonitorMode != ModeExisting {
				targets = append(targets, rssTarget{
					monitor:        mon,
					meta:           meta,
					kind:           RSSMatchMissing,
					expectedTitles: expectedTitles,
				})
			}

		case MediaShow:
			eps, err := r.store.ListEpisodeMonitors(ctx, mon.CatalogKey, true)
			if err != nil {
				return nil, err
			}
			for _, ep := range eps {
				existing, ok := bySlot[EpisodeKey{Season: ep.Season, Episode: ep.Episode}]
				if ok && existing.Status == ReleaseReady {
					if r.quality.BelowCutoff(mon.QualityProfile, existing) {
						cp := existing
						targets = append(targets, rssTarget{
							monitor:        mon,
							meta:           meta,
							season:         ep.Season,
							episode:        ep.Episode,
							airDate:        ep.AirDate,
							kind:           RSSMatchUpgrade,
							existing:       &cp,
							expectedTitles: expectedTitles,
						})
					}
				} else {
					targets = append(targets, rssTarget{
						monitor:        mon,
						meta:           meta,
						season:         ep.Season,
						episode:        ep.Episode,
						airDate:        ep.AirDate,
						kind:           RSSMatchMissing,
						expectedTitles: expectedTitles,
					})
				}
			}
		}
	}
	return targets, nil
}

func (r *RSSSyncer) matchesTarget(item core.Release, tgt rssTarget) bool {
	info := ensureParsedInfo(item)
	if releaseparse.IsNonVideoRelease(item.Name, item.FileName, tgt.expectedTitles...) {
		return false
	}

	switch tgt.monitor.MediaType {
	case MediaMovie:
		if len(info.Seasons) > 0 || len(info.Episodes) > 0 || info.FullSeason || info.AirDate != "" {
			return false
		}
		if item.Category >= 5000 && item.Category < 6000 {
			return false
		}
		if !matchesMediaIdentity(item, info, tgt.monitor, tgt.meta) {
			return false
		}

	case MediaShow:
		if info.FullSeason {
			return false
		}
		if item.Category >= 2000 && item.Category < 3000 && len(info.Seasons) == 0 && len(info.Episodes) == 0 && info.AirDate == "" {
			return false
		}
		if !matchesEpisodeSlot(info, tgt) {
			return false
		}
		if !matchesMediaIdentity(item, info, tgt.monitor, tgt.meta) {
			return false
		}

	default:
		return false
	}

	if tgt.kind == RSSMatchUpgrade && tgt.existing != nil {
		return r.quality.IsUpgrade(tgt.monitor.QualityProfile, *tgt.existing, item)
	}
	return r.quality.Acceptable(tgt.monitor.QualityProfile, item)
}

func matchesEpisodeSlot(info core.ReleaseInfo, tgt rssTarget) bool {
	if releaseparse.EpisodeMatches(info, tgt.season, tgt.episode) {
		return true
	}
	if len(info.Episodes) == 0 && info.AirDate != "" {
		if d := tgt.meta.AirDates[EpisodeKey{Season: tgt.season, Episode: tgt.episode}]; d != "" && d == info.AirDate {
			return true
		}
		if tgt.airDate > 0 && time.Unix(tgt.airDate, 0).UTC().Format("2006-01-02") == info.AirDate {
			return true
		}
	}
	return false
}

func matchesMediaIdentity(item core.Release, info core.ReleaseInfo, mon Monitor, meta MonitorMetadata) bool {
	ids := item.ReportedTitleIDs()
	idMatched := false
	if ids.TMDB > 0 && mon.TMDBID > 0 {
		if ids.TMDB != mon.TMDBID {
			return false
		}
		idMatched = true
	}
	if ids.TVDB > 0 && mon.TVDBID > 0 {
		if ids.TVDB != mon.TVDBID {
			return false
		}
		idMatched = true
	}
	if ids.IMDB != "" && meta.IMDBID != "" {
		if !strings.EqualFold(strings.TrimSpace(ids.IMDB), strings.TrimSpace(meta.IMDBID)) {
			return false
		}
		idMatched = true
	}
	if idMatched {
		return true
	}
	if strings.TrimSpace(meta.Title) == "" {
		return false
	}
	if releaseparse.IsObfuscated(info.Title) {
		return false
	}
	if !releaseparse.TitleMatchesAny(info, meta.Title, meta.AltTitles) {
		return false
	}
	if mon.MediaType == MediaShow {
		return releaseparse.SeriesYearMatches(releaseparse.EpisodeSeriesYear(item.Name, info.Year), meta.Year)
	}
	return releaseparse.YearMatches(info.Year, meta.Year)
}

func (r *RSSSyncer) processMatchedTarget(ctx context.Context, tgt rssTarget, matched []core.Release, sourceByIdx map[string]RSSFeedSource) (RSSSlotResult, error) {
	started := r.opts.Now()
	res := RSSSlotResult{
		CatalogKey:        tgt.monitor.CatalogKey,
		Season:            tgt.season,
		Episode:           tgt.episode,
		QualityProfile:    tgt.monitor.QualityProfile,
		Kind:              tgt.kind,
		CandidatesMatched: len(matched),
	}
	defer func() {
		r.log.Debug("aiolib: rss target processed",
			"catalog_key", res.CatalogKey,
			"season", res.Season,
			"episode", res.Episode,
			"kind", res.Kind,
			"outcome", res.Outcome,
			"reason", res.Reason,
			"candidates_matched", res.CandidatesMatched,
			"candidates_tried", res.CandidatesTried,
			"candidates_skipped_blocked", res.CandidatesSkippedBlocked,
			"duration", r.opts.Now().Sub(started),
		)
	}()
	if tgt.existing != nil {
		cp := *tgt.existing
		res.PreviousRelease = &cp
		res.Release = &cp // default preserved release unless swapped
	}

	// Sort candidates best quality first.
	ranked := append([]core.Release(nil), matched...)
	sort.SliceStable(ranked, func(i, j int) bool {
		return r.quality.Compare(tgt.monitor.QualityProfile, ranked[i], ranked[j]) > 0
	})

	candidates, skippedBlocked, err := r.filterBlocked(ctx, ranked)
	if err != nil {
		if ctx.Err() != nil {
			res.Outcome = RSSOutcomeYielded
			res.Err = ctx.Err()
			return res, ctx.Err()
		}
		res.Outcome = failureOutcomeForKind(tgt.kind)
		res.Reason = fmt.Sprintf("blocklist lookup: %v", err)
		res.Err = err
		return res, err
	}
	res.CandidatesSkippedBlocked = skippedBlocked
	if len(candidates) == 0 {
		res.Outcome = RSSOutcomeSkipped
		res.Reason = "all matched candidates are blocklisted"
		return res, nil
	}

	var (
		tried            int
		budgetDeferred   bool
		lastBadReason    string
		lastTransientErr error
	)

	for _, cand := range candidates {
		if tried >= r.opts.MaxCandidatesPerTarget {
			break
		}
		if err := ctx.Err(); err != nil {
			res.Outcome = RSSOutcomeYielded
			res.Err = err
			return res, err
		}
		if r.isPlaybackActive() {
			res.Outcome = RSSOutcomeYielded
			res.Err = ErrPlaybackActive
			return res, ErrPlaybackActive
		}

		cand.ID = releaseIDFor(cand)
		nzbData, fetchedCopy, fetchState, ferr := r.fetchCandidateNZB(ctx, cand, sourceByIdx)
		switch fetchState {
		case fetchBudgetExhausted:
			budgetDeferred = true
			continue
		case fetchCanceled:
			res.Outcome = RSSOutcomeYielded
			res.Err = ctx.Err()
			return res, ctx.Err()
		case fetchNotFound:
			tried++
			reason := fmt.Sprintf("nzb unavailable: %v", ferr)
			lastBadReason = reason
			r.log.Debug("aiolib: rss candidate rejected; nzb unavailable",
				"catalog_key", tgt.monitor.CatalogKey,
				"release_id", cand.ID,
				"indexer", cand.Indexer,
				"err", ferr,
			)
			r.markBad(ctx, cand.ID, reason, &res)
			continue
		case fetchTransientError:
			tried++
			lastTransientErr = ferr
			r.log.Debug("aiolib: rss candidate nzb fetch failed",
				"catalog_key", tgt.monitor.CatalogKey,
				"release_id", cand.ID,
				"indexer", cand.Indexer,
				"err", ferr,
			)
			continue
		}

		tried++
		valCtx := r.validationContext(ctx)
		verdict, verr := r.validator.Validate(valCtx, nzbData)
		if ctx.Err() != nil {
			res.Outcome = RSSOutcomeYielded
			res.Err = ctx.Err()
			return res, ctx.Err()
		}
		if errors.Is(verr, ErrPlaybackActive) {
			res.Outcome = RSSOutcomeYielded
			res.Err = ErrPlaybackActive
			return res, ErrPlaybackActive
		}
		if verr != nil {
			if errors.Is(verr, nzb.ErrInvalid) {
				reason := fmt.Sprintf("invalid nzb: %v", verr)
				lastBadReason = reason
				r.log.Debug("aiolib: rss candidate rejected; invalid nzb",
					"catalog_key", tgt.monitor.CatalogKey,
					"release_id", cand.ID,
					"err", verr,
				)
				r.markBad(ctx, cand.ID, reason, &res)
				continue
			}
			r.log.Debug("aiolib: rss candidate validation error",
				"catalog_key", tgt.monitor.CatalogKey,
				"release_id", cand.ID,
				"err", verr,
			)
			lastTransientErr = verr
			continue
		}
		if !verdict.Playable() {
			reason := strings.TrimSpace(verdict.Reason)
			if reason == "" {
				reason = string(verdict.Status)
			}
			if reason == "" {
				reason = "unrepairable"
			}
			lastBadReason = reason
			r.log.Debug("aiolib: rss candidate rejected; unplayable",
				"catalog_key", tgt.monitor.CatalogKey,
				"release_id", cand.ID,
				"status", verdict.Status,
				"reason", reason,
			)
			r.markBad(ctx, cand.ID, reason, &res)
			continue
		}

		// Optional head/tail container probe before storing & swapping.
		var probeRes ProbeResult
		if r.prober != nil {
			pr, perr := r.prober.Probe(valCtx, fetchedCopy, nzbData, verdict)
			if ctx.Err() != nil {
				r.cleanupStagedBlobs(context.Background(), "", pr.HeadBlobKey, pr.TailBlobKey)
				res.Outcome = RSSOutcomeYielded
				res.Err = ctx.Err()
				return res, ctx.Err()
			}
			if errors.Is(perr, ErrPlaybackActive) {
				r.cleanupStagedBlobs(context.Background(), "", pr.HeadBlobKey, pr.TailBlobKey)
				res.Outcome = RSSOutcomeYielded
				res.Err = ErrPlaybackActive
				return res, ErrPlaybackActive
			}
			if perr != nil {
				r.cleanupStagedBlobs(ctx, "", pr.HeadBlobKey, pr.TailBlobKey)
				if errors.Is(perr, ErrProbeRejected) || IsProbeRejection(perr) {
					reason := perr.Error()
					lastBadReason = reason
					r.markBad(ctx, cand.ID, reason, &res)
					continue
				}
				lastTransientErr = perr
				continue
			}
			probeRes = pr
		}

		storedID := releaseIDFor(fetchedCopy)
		newNZBKey, perr := r.nzbStore.PutNZB(ctx, storedID, nzbData)
		if perr != nil {
			r.cleanupStagedBlobs(context.Background(), "", probeRes.HeadBlobKey, probeRes.TailBlobKey)
			if ctx.Err() != nil {
				res.Outcome = RSSOutcomeYielded
				res.Err = ctx.Err()
				return res, ctx.Err()
			}
			lastTransientErr = fmt.Errorf("store nzb blob: %w", perr)
			continue
		}

		now := r.opts.Now()
		var expectedPrevID int64
		var expectedPrevReleaseID string
		if tgt.existing != nil {
			expectedPrevID = tgt.existing.ID
			expectedPrevReleaseID = tgt.existing.ReleaseID
		}

		stored, prev, serr := r.store.SwapValidatedRelease(ctx, ValidatedRelease{
			CatalogKey:     tgt.monitor.CatalogKey,
			Season:         tgt.season,
			Episode:        tgt.episode,
			ReleaseID:      storedID,
			ReleaseTitle:   fetchedCopy.Name,
			Indexer:        fetchedCopy.Indexer,
			QualityProfile: tgt.monitor.QualityProfile,
			SizeBytes:      fetchedCopy.Size,
			NZBBlobKey:     newNZBKey,
			Status:         ReleaseReady,
			PAR2Repairable: verdict.Status == StatusRepairable,
			ProbeJSON:      probeRes.ProbeJSON,
			HeadBlobKey:    probeRes.HeadBlobKey,
			TailBlobKey:    probeRes.TailBlobKey,
			CheckedAt:      now.Unix(),
			NextCheckAt:    now.Add(r.opts.InitialRecheckInterval).Unix(),
			CheckStage:     0,
		}, expectedPrevID, expectedPrevReleaseID)
		if serr != nil {
			// Roll back newly staged blobs on swap failure or conflict; never
			// disturb the existing ready release.
			r.cleanupStagedBlobs(context.Background(), newNZBKey, probeRes.HeadBlobKey, probeRes.TailBlobKey)
			res.CandidatesTried = tried
			if errors.Is(serr, ErrReleaseConflict) {
				res.Outcome = RSSOutcomeConflict
				res.Reason = serr.Error()
				return res, nil
			}
			res.Outcome = failureOutcomeForKind(tgt.kind)
			res.Reason = fmt.Sprintf("swap validated release: %v", serr)
			res.Err = serr
			return res, serr
		}

		// Atomic swap succeeded: drop superseded .nzb and head/tail blobs if
		// they are distinct from the new release and no longer referenced.
		if prev != nil {
			res.PreviousRelease = prev
			res.DroppedBlobs = r.dropSupersededBlobs(ctx, *prev, stored)
		}

		res.CandidatesTried = tried
		res.Release = &stored
		res.Verdict = &verdict
		if tgt.kind == RSSMatchUpgrade {
			res.Outcome = RSSOutcomeUpgraded
		} else {
			res.Outcome = RSSOutcomeInstalled
		}
		return res, nil
	}

	res.CandidatesTried = tried
	if budgetDeferred && tried == 0 {
		res.Outcome = RSSOutcomeBudgetExhausted
		res.Reason = "indexer background budget exhausted for nzb fetch"
		return res, nil
	}
	res.Outcome = failureOutcomeForKind(tgt.kind)
	switch {
	case lastBadReason != "":
		res.Reason = lastBadReason
	case lastTransientErr != nil:
		res.Reason = lastTransientErr.Error()
		res.Err = lastTransientErr
	case budgetDeferred:
		res.Outcome = RSSOutcomeBudgetExhausted
		res.Reason = "indexer background budget exhausted for remaining candidates"
	default:
		res.Reason = "no candidate succeeded"
	}
	return res, nil
}

func (r *RSSSyncer) fetchCandidateNZB(ctx context.Context, cand core.Release, sourceByIdx map[string]RSSFeedSource) ([]byte, core.Release, fetchOutcome, error) {
	copies := make([]core.Release, 0, 1+len(cand.Fallbacks))
	copies = append(copies, cand)
	copies = append(copies, cand.Fallbacks...)

	var (
		anyBudgetExhausted bool
		anyNotFound        bool
		lastErr            error
	)
	for _, rel := range copies {
		src, ok := sourceByIdx[rel.Indexer]
		if !ok {
			continue
		}
		capVal := r.effectiveCap(src.DailyCap())
		allowed, berr := r.store.TryReserveBackgroundCapped(ctx, src.Name(), capVal, r.opts.InteractiveReserve)
		if berr != nil {
			lastErr = berr
			continue
		}
		if !allowed {
			anyBudgetExhausted = true
			continue
		}
		data, err := src.FetchNZB(ctx, rel)
		if err == nil {
			return data, rel, fetchOK, nil
		}
		if ctx.Err() != nil {
			return nil, rel, fetchCanceled, ctx.Err()
		}
		if errors.Is(err, core.ErrBudgetExhausted) {
			anyBudgetExhausted = true
			continue
		}
		if errors.Is(err, core.ErrNotFound) {
			anyNotFound = true
			lastErr = err
			continue
		}
		lastErr = err
	}
	if anyBudgetExhausted {
		return nil, cand, fetchBudgetExhausted, core.ErrBudgetExhausted
	}
	if anyNotFound {
		return nil, cand, fetchNotFound, lastErr
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("aiolib: rss indexer %q not available", cand.Indexer)
	}
	return nil, cand, fetchTransientError, lastErr
}

func (r *RSSSyncer) dropSupersededBlobs(ctx context.Context, prev, current ValidatedRelease) []string {
	var dropped []string
	if r.nzbDeleter != nil && prev.NZBBlobKey != "" && prev.NZBBlobKey != current.NZBBlobKey {
		inUse, err := r.store.BlobKeyInUse(ctx, prev.NZBBlobKey)
		if err != nil {
			r.log.Warn("aiolib: failed checking old nzb blob references", "blob_key", prev.NZBBlobKey, "err", err)
		} else if !inUse {
			if derr := r.nzbDeleter.DeleteNZB(ctx, prev.NZBBlobKey); derr != nil {
				r.log.Warn("aiolib: failed deleting superseded nzb blob", "blob_key", prev.NZBBlobKey, "err", derr)
			} else {
				dropped = append(dropped, prev.NZBBlobKey)
			}
		}
	}
	if r.cacheBlobs != nil {
		seen := make(map[string]struct{}, 2)
		for _, oldKey := range []string{prev.HeadBlobKey, prev.TailBlobKey} {
			if oldKey == "" || oldKey == current.HeadBlobKey || oldKey == current.TailBlobKey {
				continue
			}
			if _, dup := seen[oldKey]; dup {
				continue
			}
			seen[oldKey] = struct{}{}
			inUse, err := r.store.BlobKeyInUse(ctx, oldKey)
			if err != nil {
				r.log.Warn("aiolib: failed checking old cache blob references", "blob_key", oldKey, "err", err)
				continue
			}
			if inUse {
				continue
			}
			if derr := r.cacheBlobs.DeleteBlob(ctx, oldKey); derr != nil {
				r.log.Warn("aiolib: failed deleting superseded cache blob", "blob_key", oldKey, "err", derr)
			} else {
				dropped = append(dropped, oldKey)
			}
		}
	}
	return dropped
}

func (r *RSSSyncer) cleanupStagedBlobs(ctx context.Context, nzbKey, headKey, tailKey string) {
	if r.nzbDeleter != nil && nzbKey != "" {
		if inUse, err := r.store.BlobKeyInUse(ctx, nzbKey); err == nil && !inUse {
			_ = r.nzbDeleter.DeleteNZB(ctx, nzbKey)
		}
	}
	if r.cacheBlobs != nil {
		seen := make(map[string]struct{}, 2)
		for _, k := range []string{headKey, tailKey} {
			if k == "" {
				continue
			}
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			if inUse, err := r.store.BlobKeyInUse(ctx, k); err == nil && !inUse {
				_ = r.cacheBlobs.DeleteBlob(ctx, k)
			}
		}
	}
}

func (r *RSSSyncer) filterBlocked(ctx context.Context, ranked []core.Release) ([]core.Release, int, error) {
	if r.blocklist == nil {
		return ranked, 0, nil
	}
	ids := make([]string, 0, len(ranked))
	for _, rel := range ranked {
		if id := releaseIDFor(rel); id != "" {
			ids = append(ids, id)
		}
	}
	var blocked map[string]bool
	if batch, ok := r.blocklist.(core.ReleaseBatchBlockChecker); ok {
		var err error
		blocked, err = batch.ReleasesBlocked(ctx, ids)
		if err != nil {
			return nil, 0, err
		}
	} else {
		blocked = make(map[string]bool, len(ids))
		for _, id := range ids {
			if _, seen := blocked[id]; seen {
				continue
			}
			isBad, err := r.blocklist.ReleaseBlocked(ctx, id)
			if err != nil {
				return nil, 0, err
			}
			blocked[id] = isBad
		}
	}
	out := make([]core.Release, 0, len(ranked))
	skipped := 0
	for _, rel := range ranked {
		if blocked[releaseIDFor(rel)] {
			skipped++
			continue
		}
		out = append(out, rel)
	}
	return out, skipped, nil
}

func (r *RSSSyncer) markBad(ctx context.Context, releaseID, reason string, res *RSSSlotResult) {
	if r.blocklist == nil || releaseID == "" {
		return
	}
	if err := r.blocklist.MarkBad(ctx, releaseID, reason); err != nil {
		r.log.Warn("aiolib: failed to blocklist rss release", "release_id", releaseID, "reason", reason, "err", err)
		return
	}
	res.Blocklisted = append(res.Blocklisted, releaseID)
}

func (r *RSSSyncer) validationContext(ctx context.Context) context.Context {
	if r.playbackActive == nil {
		if core.IsBackgroundCheck(ctx) {
			return ctx
		}
		return core.WithBackgroundBudget(ctx, func(context.Context, string, string, int64) error { return nil })
	}
	parent := ctx
	return core.WithBackgroundBudget(ctx, func(_ context.Context, resource, source string, amount int64) error {
		if amount > 0 && r.isPlaybackActive() {
			return ErrPlaybackActive
		}
		return core.SpendBackground(parent, resource, source, amount)
	})
}

func (r *RSSSyncer) effectiveCap(dailyCap int) int {
	if dailyCap > 0 {
		return dailyCap
	}
	return r.opts.DefaultDailyCap
}

func (r *RSSSyncer) isPlaybackActive() bool {
	return r.playbackActive != nil && r.playbackActive()
}

func failureOutcomeForKind(kind RSSMatchKind) RSSActionOutcome {
	if kind == RSSMatchUpgrade {
		return RSSOutcomeFailedPreserved
	}
	return RSSOutcomeFailed
}

func ensureParsedInfo(rel core.Release) core.ReleaseInfo {
	info := rel.Info
	if info.Title == "" && info.Height == 0 && info.Source == "" && len(info.Seasons) == 0 && len(info.Episodes) == 0 && info.AirDate == "" && rel.Name != "" {
		return releaseparse.Parse(rel.Name)
	}
	return info
}

func collectExpectedTitles(meta MonitorMetadata) []string {
	var out []string
	if t := strings.TrimSpace(meta.Title); t != "" {
		out = append(out, t)
	}
	for _, alt := range meta.AltTitles {
		if t := strings.TrimSpace(alt); t != "" {
			out = append(out, t)
		}
	}
	return out
}
