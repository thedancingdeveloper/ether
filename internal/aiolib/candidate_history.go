package aiolib

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// MaxStoredCandidates caps how many ranked releases PutCandidateHistory keeps
// for one slot.
const MaxStoredCandidates = 15

// DefaultCandidateHistoryTTL is the default QueueWorkerOptions.CandidateHistoryTTL.
const DefaultCandidateHistoryTTL = 14 * 24 * time.Hour

// storedRelease is the persisted form of a ranked candidate. core.Release
// omits Fallbacks and NZBRef from its JSON form, but both are needed to fetch
// the NZB from an alternate indexer copy later.
type storedRelease struct {
	Release   core.Release    `json:"r"`
	NZBRef    string          `json:"ref,omitempty"`
	Fallbacks []storedRelease `json:"fb,omitempty"`
}

func toStoredRelease(r core.Release) storedRelease {
	out := storedRelease{Release: r, NZBRef: r.NZBRef}
	for _, fb := range r.Fallbacks {
		out.Fallbacks = append(out.Fallbacks, toStoredRelease(fb))
	}
	return out
}

func (sr storedRelease) release() core.Release {
	r := sr.Release
	r.NZBRef = sr.NZBRef
	r.Fallbacks = nil
	for _, fb := range sr.Fallbacks {
		r.Fallbacks = append(r.Fallbacks, fb.release())
	}
	return r
}

// PutCandidateHistory upserts the ranked candidates of a fresh indexer search
// for the slot, keeping at most MaxStoredCandidates. An empty list removes the
// slot's history.
func (s *Store) PutCandidateHistory(ctx context.Context, catalogKey int64, season, episode int, qualityProfile string, candidates []core.Release) error {
	if len(candidates) == 0 {
		return s.DeleteCandidateHistory(ctx, catalogKey, season, episode, qualityProfile)
	}
	if len(candidates) > MaxStoredCandidates {
		candidates = candidates[:MaxStoredCandidates]
	}
	stored := make([]storedRelease, len(candidates))
	for i, c := range candidates {
		stored[i] = toStoredRelease(c)
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		return fmt.Errorf("aiolib: encode candidate history: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO search_candidate_history(catalog_key,season,episode,quality_profile,candidates_json,searched_at)
VALUES(?,?,?,?,?,?)
ON CONFLICT(catalog_key,season,episode,quality_profile) DO UPDATE SET candidates_json=excluded.candidates_json, searched_at=excluded.searched_at`,
		catalogKey, season, episode, qualityProfile, string(raw), s.unix())
	return err
}

// GetCandidateHistory returns the stored ranked candidates and the unix time
// of the search that produced them, or ErrNotFound.
func (s *Store) GetCandidateHistory(ctx context.Context, catalogKey int64, season, episode int, qualityProfile string) ([]core.Release, int64, error) {
	var raw string
	var searchedAt int64
	err := s.db.QueryRowContext(ctx, `SELECT candidates_json, searched_at FROM search_candidate_history WHERE catalog_key=? AND season=? AND episode=? AND quality_profile=?`,
		catalogKey, season, episode, qualityProfile).Scan(&raw, &searchedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	var stored []storedRelease
	if err := json.Unmarshal([]byte(raw), &stored); err != nil {
		return nil, 0, fmt.Errorf("aiolib: decode candidate history: %w", err)
	}
	out := make([]core.Release, len(stored))
	for i, sr := range stored {
		out[i] = sr.release()
	}
	return out, searchedAt, nil
}

// DeleteCandidateHistory removes the slot's stored candidates. Deleting an
// absent row is not an error.
func (s *Store) DeleteCandidateHistory(ctx context.Context, catalogKey int64, season, episode int, qualityProfile string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM search_candidate_history WHERE catalog_key=? AND season=? AND episode=? AND quality_profile=?`,
		catalogKey, season, episode, qualityProfile)
	return err
}

// PruneCandidateHistory deletes rows searched before olderThan (unix seconds)
// and returns how many it removed.
func (s *Store) PruneCandidateHistory(ctx context.Context, olderThan int64) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM search_candidate_history WHERE searched_at < ?`, olderThan)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
