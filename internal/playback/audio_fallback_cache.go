package playback

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("playback_audio_fallback", "playback")
	store.Register("playback_audio_fallback", 1, `
CREATE TABLE IF NOT EXISTS playback_audio_fallback (
	rating_key INTEGER NOT NULL,
	profile TEXT NOT NULL,
	release_id TEXT NOT NULL,
	langs TEXT NOT NULL,
	revision TEXT NOT NULL,
	eligibility TEXT NOT NULL,
	expires_at INTEGER NOT NULL,
	PRIMARY KEY (rating_key, profile, release_id, langs, revision, eligibility)
);
CREATE INDEX IF NOT EXISTS playback_audio_fallback_exp ON playback_audio_fallback(expires_at);
`)
}

const (
	audioFallbackTTL    = 6 * time.Hour
	audioFallbackMaxLen = 4096
)

// candidateRevisioner is an optional Resolver capability: a cheap per-title
// digest of the pool the resolver last ranked for the title (indexer, feed,
// library and rescue releases alike).
type candidateRevisioner interface {
	CandidateRevision(*core.Title) (string, bool)
}

// audioFallbackScope is everything a verdict depends on besides the title,
// profile and release: the languages searched, the candidate set searched, and
// the client limits that decide which candidates are eligible.
type audioFallbackScope struct {
	langs       string // every language the viewer's audio search accepts
	revision    string // candidate set the search ran against
	eligibility string // client limits that filter candidates
}

type audioFallbackKey struct {
	key       core.RatingKey
	profile   string
	releaseID string
	scope     audioFallbackScope
}

// audioFallbackScope returns the cache scope for a session, or ok=false when
// nothing sound can be keyed (no languages, the resolver has no candidate
// revision for the title, or the client's limits can't be identified). It
// reads only in-memory state: no library or indexer lookup.
func (m *Manager) audioFallbackScope(s *session, wanted []string) (sc audioFallbackScope, ok bool) {
	rv, can := m.deps.Resolver.(candidateRevisioner)
	if !can || s == nil || s.title == nil {
		return sc, false
	}
	sc.revision, ok = rv.CandidateRevision(s.title)
	if !ok || sc.revision == "" {
		return sc, false
	}
	all := slices.Clone(wanted)
	all = append(all, m.effectiveResolveUser(m.ctx, s.user).AudioLanguages...)
	for i := range all {
		all[i] = strings.ToLower(strings.TrimSpace(all[i]))
	}
	all = slices.DeleteFunc(all, func(l string) bool { return l == "" })
	if len(all) == 0 {
		return sc, false
	}
	// Order is preference order; adding or reordering a language must miss.
	sc.langs = strings.Join(all, ",")
	if sc.eligibility, ok = clientEligibility(s.caps); !ok {
		return sc, false
	}
	return sc, true
}

// clientEligibility digests the client capability and limit fields that filter
// candidates (height, bitrate, codecs, containers, HDR, ...), leaving out only
// identity and display fields. A stricter client's fallback must not be reused
// by a more capable one that could play a better release.
func clientEligibility(caps core.ClientCaps) (string, bool) {
	hidden := []*string{&caps.ClientIP, &caps.DeviceName, &caps.Model, &caps.ClientID, &caps.Version, &caps.MultiviewGroup}
	for _, f := range hidden {
		*f = ""
	}
	caps.MultiviewTile = 0
	b, err := json.Marshal(caps)
	if err != nil {
		return "", false
	}
	// Fields hidden from JSON still bound eligibility.
	// The excluded releases themselves, not their count: two different
	// one-item exclusion lists remove different candidates.
	excluded := slices.Clone(caps.BroadcastExclude)
	slices.Sort(excluded)
	excluded = slices.Compact(excluded)
	extra := fmt.Sprintf("|%d|%d|%d|%d|%d|%q|%v|%v|%d", caps.DeviceMaxHeight, caps.QualityRuleMaxHeight, caps.QualityRuleMaxBitrateKbps,
		caps.UploadBudgetCapKbps, caps.BroadcastBitrateKbps, excluded, caps.DVProfilesForced, caps.DeviceMaxHeightCaptured, caps.PreferredSourceHeight)
	sum := sha256.Sum256(append(b, extra...))
	return hex.EncodeToString(sum[:12]), true
}

// rememberAudioFallback records that a completed search under `scope` on
// (key, profile) found nothing better than `releaseID`. Within
// audioFallbackTTL, replaying the same release skips the dead-end failover
// probe loop, while a changed candidate set, language list, client limit,
// profile or release misses and searches again.
func (m *Manager) rememberAudioFallback(key core.RatingKey, profile string, scope audioFallbackScope, releaseID string) {
	if key == 0 || scope.langs == "" || scope.revision == "" || scope.eligibility == "" || releaseID == "" {
		return
	}
	now := m.now()
	exp := now.Add(audioFallbackTTL)
	k := audioFallbackKey{key: key, profile: profile, releaseID: releaseID, scope: scope}
	m.mu.Lock()
	if m.audioFallbacks == nil {
		m.audioFallbacks = map[audioFallbackKey]time.Time{}
	}
	if len(m.audioFallbacks) >= audioFallbackMaxLen {
		for existing, existingExp := range m.audioFallbacks {
			if !now.Before(existingExp) {
				delete(m.audioFallbacks, existing)
			}
		}
		if len(m.audioFallbacks) >= audioFallbackMaxLen {
			clear(m.audioFallbacks)
		}
	}
	m.audioFallbacks[k] = exp
	m.mu.Unlock()

	if m.resume != nil && m.resume.db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = m.resume.db.ExecContext(ctx,
			`INSERT INTO playback_audio_fallback (rating_key, profile, release_id, langs, revision, eligibility, expires_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT(rating_key, profile, release_id, langs, revision, eligibility) DO UPDATE SET expires_at=excluded.expires_at`,
			int64(key), profile, releaseID, scope.langs, scope.revision, scope.eligibility, exp.Unix(),
		)
		_, _ = m.resume.db.ExecContext(ctx, `DELETE FROM playback_audio_fallback WHERE expires_at <= ?`, now.Unix())
	}
}

func (m *Manager) audioFallbackCached(key core.RatingKey, profile string, scope audioFallbackScope, releaseID string) bool {
	if key == 0 || scope.langs == "" || scope.revision == "" || scope.eligibility == "" || releaseID == "" {
		return false
	}
	now := m.now()
	k := audioFallbackKey{key: key, profile: profile, releaseID: releaseID, scope: scope}
	m.mu.Lock()
	exp, ok := m.audioFallbacks[k]
	if ok {
		if now.Before(exp) {
			m.mu.Unlock()
			return true
		}
		delete(m.audioFallbacks, k)
	}
	m.mu.Unlock()

	if m.resume == nil || m.resume.db == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var expUnix int64
	err := m.resume.db.QueryRowContext(ctx,
		`SELECT expires_at FROM playback_audio_fallback
		 WHERE rating_key=? AND profile=? AND release_id=? AND langs=? AND revision=? AND eligibility=?`,
		int64(key), profile, releaseID, scope.langs, scope.revision, scope.eligibility,
	).Scan(&expUnix)
	if err != nil {
		if err != sql.ErrNoRows {
			return false
		}
		return false
	}
	dbExp := time.Unix(expUnix, 0)
	if !now.Before(dbExp) {
		_, _ = m.resume.db.ExecContext(ctx,
			`DELETE FROM playback_audio_fallback
			 WHERE rating_key=? AND profile=? AND release_id=? AND langs=? AND revision=? AND eligibility=?`,
			int64(key), profile, releaseID, scope.langs, scope.revision, scope.eligibility,
		)
		return false
	}
	m.mu.Lock()
	if m.audioFallbacks == nil {
		m.audioFallbacks = map[audioFallbackKey]time.Time{}
	}
	m.audioFallbacks[k] = dbExp
	m.mu.Unlock()
	return true
}
