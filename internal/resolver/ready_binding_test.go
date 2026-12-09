package resolver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestResolvePinnedReadyNeverSearches(t *testing.T) {
	nzb := []byte("<nzb>exact</nzb>")
	sum := sha256.Sum256(nzb)
	sha := hex.EncodeToString(sum[:])
	title := &core.Title{Key: core.MovieKey(603), Type: core.TypeMovie, Title: "The Matrix", Year: 1999}
	pin := core.PinnedReadyRelease{ReleaseID: "rel-1", NZBSHA: sha, AdvertisedSize: 4_000_000_000}

	cases := []struct {
		name    string
		fetch   ReadyBindingFetcher
		wantErr bool
	}{
		{"happy", func(context.Context, string, string) ([]byte, error) { return nzb, nil }, false},
		{"fetch error", func(context.Context, string, string) ([]byte, error) { return nil, errors.New("down") }, true},
		{"sha mismatch", func(context.Context, string, string) ([]byte, error) { return []byte("other"), nil }, true},
		{"no fetcher", nil, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			idx := &fakeIndexer{releases: []core.Release{{ID: "rel-sub", Name: "The.Matrix.1999.1080p", Protocol: core.ProtocolUsenet}}}
			svc := New(idx, fakeHealth{}, store.OpenTest(t), testCfg(), Options{})
			defer svc.Close()
			var gotID, gotSHA string
			if tc.fetch != nil {
				fetch := tc.fetch
				svc.SetReadyBindingFetcher(func(ctx context.Context, id, s string) ([]byte, error) {
					gotID, gotSHA = id, s
					return fetch(ctx, id, s)
				})
			}
			res, err := svc.Resolve(context.Background(), core.ResolveRequest{Title: title, Client: core.ClientCaps{PinnedReady: pin}})
			if n := idx.searches.Load(); n != 0 {
				t.Fatalf("indexer searches = %d, want 0", n)
			}
			if tc.wantErr {
				var pinErr *core.PinnedReleaseError
				if !errors.As(err, &pinErr) || res != nil {
					t.Fatalf("Resolve = %+v, %v; want PinnedReleaseError", res, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if gotID != "rel-1" || gotSHA != sha {
				t.Fatalf("fetched (%q, %q)", gotID, gotSHA)
			}
			if res.Release.ID != "rel-1" || res.Release.Size != pin.AdvertisedSize || res.Release.PlanSize != pin.AdvertisedSize ||
				res.Release.Protocol != core.ProtocolUsenet || string(res.NZB) != string(nzb) || len(res.Alternates) != 0 {
				t.Fatalf("resolution = %+v", res)
			}
			if id := svc.PinnedReleaseID(core.ResolveRequest{Title: title, Client: core.ClientCaps{PinnedReady: pin}}); id != "rel-1" {
				t.Fatalf("PinnedReleaseID = %q", id)
			}
		})
	}
}
