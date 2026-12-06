package sessions

import (
	"context"
	"database/sql"
	"errors"
	"sort"

	"github.com/braedonsaunders/ether/internal/handles/capability"
)

// maxViewerPruneRounds bounds the expired-row drain for one viewer and surface.
// Each round deletes at most capability.HeaderBatchMax headers.
const maxViewerPruneRounds = 20

func viewerLazyUsedInTx(ctx context.Context, tx *sql.Tx, viewerID int64) (int, error) {
	var used int
	err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT used FROM sessions_lazy_viewer_capacity WHERE viewer_id=?),0)`, viewerID).Scan(&used)
	return used, err
}

// pruneExpiredViewerLazyInTx drops this viewer's expired lazy headers, round by
// round, until a round deletes nothing or the round bound is reached. It then
// deletes the viewer's expired stream rows that no longer have a header, so
// the quota recount sees them gone. Protected headers are never pruned.
func pruneExpiredViewerLazyInTx(ctx context.Context, tx *sql.Tx, viewerID, cutoff int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT surface FROM capability_headers WHERE namespace='lazy-stream' AND viewer_id=? AND expires<=?`, viewerID, cutoff)
	if err != nil {
		return err
	}
	var surfaces []string
	for rows.Next() {
		var surface string
		if err := rows.Scan(&surface); err != nil {
			rows.Close()
			return err
		}
		surfaces = append(surfaces, surface)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, surface := range surfaces {
		for round := 0; round < maxViewerPruneRounds; round++ {
			n, err := capability.PruneScopedHeadersInTx(ctx, tx, "lazy-stream", viewerID, surface, cutoff, capability.HeaderBatchMax)
			if err != nil {
				return err
			}
			if n == 0 {
				break
			}
		}
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM sessions_lazy_streams WHERE viewer_id=? AND expires<=? AND NOT EXISTS(SELECT 1 FROM capability_headers WHERE namespace='lazy-stream' AND digest=sessions_lazy_streams.hash)`, viewerID, cutoff)
	return err
}

// tagCapacityDomain names the quota that refused an admission, so logs and
// callers can tell a lazy-stream refusal from a transfer one.
func tagCapacityDomain(err error, domain string) error {
	var capacity *capability.CapacityError
	if errors.As(err, &capacity) && capacity.Domain == "" {
		tagged := *capacity
		tagged.Domain = domain
		return &tagged
	}
	return err
}

// The admission shard lock serializes this transaction with cluster-wide
// transfer claims. Locally the lazy gate also protects a request preparing to
// register a transfer, before its durable claim exists.
func (s *lazyStreams) evictIdleWebDAVInTx(ctx context.Context, tx *sql.Tx, scope capability.HeaderScope) (func(), error) {
	if err := capability.LockHeaderScopeInTx(ctx, s.db, tx, scope); err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT hash FROM sessions_lazy_streams s
		WHERE protocol='webdav' AND viewer_id=?
		AND NOT EXISTS (SELECT 1 FROM capability_claims c
			WHERE c.namespace='lazy-stream' AND c.digest=s.hash)
		ORDER BY expires, hash LIMIT ?`, scope.ViewerID, maxLazyViewerCapabilities)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []string
	for rows.Next() {
		var hash string
		if err := rows.Scan(&hash); err != nil {
			return nil, err
		}
		candidates = append(candidates, hash)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, hash := range candidates {
		unlock, idle := s.broker.lockIdleWebDAV(hash)
		if !idle {
			continue
		}
		if err := capability.DropHeadersInTx(ctx, tx, scope, []string{hash}); err != nil {
			unlock()
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions_lazy_streams WHERE hash=? AND protocol='webdav' AND viewer_id=?`, hash, scope.ViewerID); err != nil {
			unlock()
			return nil, err
		}
		return unlock, nil
	}
	return nil, nil
}

// Try the gate without waiting: a request holding it may need the database
// transaction or another request's gate before it can finish.
func (b *Broker) lockIdleWebDAV(hash string) (func(), bool) {
	unlock, ok := b.gates.TryAcquire("lazy/" + hash)
	if !ok {
		return nil, false
	}
	b.mu.Lock()
	idle := !b.closed && len(b.lazyTransfers[b.lazySessions[hash].id]) == 0
	b.mu.Unlock()
	if !idle {
		unlock()
		return nil, false
	}
	return unlock, true
}

func (s *lazyStreams) evictIdleWebDAVBinding(ctx context.Context, viewerID int64) bool {
	b := s.broker
	type candidate struct {
		hash string
		lazySession
	}
	var candidates []candidate
	b.mu.Lock()
	for hash, entry := range b.lazySessions {
		session := b.sessions[entry.id]
		if entry.viewer == viewerID && session != nil && session.public.Protocol == "webdav" &&
			len(b.lazyTransfers[entry.id]) == 0 {
			candidates = append(candidates, candidate{hash, entry})
		}
	}
	b.mu.Unlock()
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].idleSince.Equal(candidates[j].idleSince) {
			return candidates[i].hash < candidates[j].hash
		}
		return candidates[i].idleSince.Before(candidates[j].idleSince)
	})
	for _, candidate := range candidates {
		unlock, idle := b.lockIdleWebDAV(candidate.hash)
		if !idle {
			continue
		}
		b.mu.Lock()
		entry := b.lazySessions[candidate.hash]
		session := b.sessions[entry.id]
		b.mu.Unlock()
		// A transfer could have finished since the snapshot and changed the
		// idle order. Leave the refreshed binding for the next admission.
		if session == nil || entry != candidate.lazySession {
			unlock()
			continue
		}
		unlockOwner, ok := b.gates.TryAcquire(ownerGateKey(viewerID, session.clientID))
		if !ok {
			unlock()
			continue
		}
		err := b.stopLocked(ctx, session)
		unlockOwner()
		if err != nil {
			unlock()
			if b.deps.OnEventError != nil {
				b.deps.OnEventError(err)
			}
			return false
		}
		b.mu.Lock()
		delete(b.lazySessions, candidate.hash)
		b.mu.Unlock()
		unlock()
		return true
	}
	return false
}
