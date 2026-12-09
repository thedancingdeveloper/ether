package resolver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ReadyBindingFetcher returns the exact NZB bytes of one ready binding: the
// release releaseID whose NZB hashes to sha (lowercase or uppercase hex).
type ReadyBindingFetcher func(ctx context.Context, releaseID, sha string) ([]byte, error)

// SetReadyBindingFetcher installs the source of pinned ready NZBs. A nil fn
// removes it; pinned ready requests then fail closed.
func (s *Service) SetReadyBindingFetcher(fn ReadyBindingFetcher) {
	if fn == nil {
		s.readyFetch.Store(nil)
		return
	}
	s.readyFetch.Store(&fn)
}

// resolvePinnedReady resolves a WebDAV ready file bound to an exact release
// and NZB. It fetches only that NZB and never searches an indexer, ranks
// candidates or picks a substitute; every failure is a PinnedReleaseError.
func (s *Service) resolvePinnedReady(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	pin := req.Client.PinnedReady
	fail := func(reason string, cause error) error {
		return &core.PinnedReleaseError{Release: pin.ReleaseID, Reason: reason, Cause: errors.Join(core.ErrNotAvailable, cause)}
	}
	fp := s.readyFetch.Load()
	if fp == nil || *fp == nil {
		return nil, fail("no ready source is configured", nil)
	}
	nzb, err := (*fp)(ctx, pin.ReleaseID, pin.NZBSHA)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fail("the bound NZB could not be fetched", err)
	}
	if len(nzb) == 0 {
		return nil, fail("the bound NZB is empty", nil)
	}
	sum := sha256.Sum256(nzb)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), pin.NZBSHA) {
		return nil, fail("the bound NZB does not match its checksum", nil)
	}
	rel := core.Release{
		ID:       pin.ReleaseID,
		Name:     pin.ReleaseID,
		Protocol: core.ProtocolUsenet,
		Size:     pin.AdvertisedSize,
		PlanSize: pin.AdvertisedSize,
	}
	return &core.Resolution{Title: req.Title.Key, Release: rel, NZB: nzb, ResolvedAt: time.Now()}, nil
}
