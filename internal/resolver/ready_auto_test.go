package resolver

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

type gatedReadyIndexer struct {
	fakeIndexer
	finish <-chan struct{}
}

func (i *gatedReadyIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, _ func([]core.Release)) ([]core.Release, error) {
	select {
	case <-i.finish:
		return i.releases, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestPreparedAutoStartsVaultSDRCopyBeforeLiveSearchFinishes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		finish := make(chan struct{})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		clock := &fakeClock{t: time.Date(2026, 12, 4, 2, 52, 57, 0, time.UTC)}
		title := &core.Title{Key: core.MovieKey(438631), IDs: core.IDs{TMDB: 438631}, Type: core.TypeMovie, Title: "Dune", Year: 2021, Language: "en", Released: time.Date(2021, 9, 15, 0, 0, 0, 0, time.UTC)}
		cfg := testCfg()
		cfg.Resolver.PreferDirectVersions = "only"
		cfg.Resolver.OptimisticStart = true
		dv := withParsed(rel("stored", "Dune 2021 2160p BluRay REMUX DV HDR ENG LATINO CASTELLANO HINDI ITA FRE GER DDP5 1 H265 MP4 BEN THE MEN", 70000))
		hd := vault.Entry{Key: "bt:ade449279c83427964987c34c28ee1256adf2e3c", Kind: vault.KindTorrent,
			Name: "Dune 2021 BluRay 1080p DDP 5 1 x264-hallowed", Size: 12000 << 20, Health: vault.HealthOK}
		hdID := vault.ReleaseFor(hd).ID
		ix := &gatedReadyIndexer{
			finish:      finish,
			fakeIndexer: fakeIndexer{releases: []core.Release{rel("later", "Dune.2021.1080p.BluRay.x264-LATER", 14000)}},
		}
		s := New(ix, fakeHealth{}, nil, cfg, Options{
			Now:   clock.now,
			Vault: &replayVault{entries: []vault.Entry{hd}},
			ReleaseTitleIDs: func(_ context.Context, kind core.MediaType, name string) (core.IDs, error) {
				if kind == core.TypeMovie && name == "Dune 2021" {
					return title.IDs, nil
				}
				return core.IDs{}, nil
			},
			ProbedMedia: func(r core.Release) (core.MediaInfo, bool) {
				video := core.StreamInfo{Type: "video", Codec: "h264", Width: 1920, Height: 1080}
				switch r.ID {
				case dv.ID:
					video.Codec, video.Width, video.Height = "hevc", 3840, 2160
				case hdID:
				default:
					return core.MediaInfo{}, false
				}
				return core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{
					video, {Type: "audio", Codec: "eac3", Language: "en"},
				}}, true
			},
		})
		defer s.Close()
		caps := appleTVCaps()
		caps.Protocol = "vela"
		ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposePlayback)
		ctx, _ = core.WithAudioSearch(ctx, func(core.Release) bool { return false })
		ctx = core.WithSourceDecision(ctx, core.SourceDecision{
			Options: core.DecideOptions{DirectStream: true, AudioStream: -1, SubtitleStream: -1},
			Decide: func(info core.MediaInfo, _ *core.Resolution) core.Decision {
				if info.Video().Codec == "hevc" {
					return core.Decision{Kind: core.DecisionTranscode, ToneMap: true}
				}
				return core.Decision{Kind: core.DecisionRemux, VideoCopy: true}
			},
		})
		var got *core.Resolution
		var err error
		go func() {
			got, err = s.RecheckPreparedAuto(ctx, core.ResolveRequest{Title: title, Client: caps},
				&core.Resolution{Release: dv, NZB: []byte("stored-payload"), HealthVerified: true})
		}()
		synctest.Wait()
		if err != nil || got == nil || got.Release.ID != hdID || string(got.NZB) != "nzb:"+hdID {
			t.Fatalf("before releasing live search got %+v, %v, want prepared SDR vault payload %q", got, err, hdID)
		}
		if _, ok := s.peekSearchCacheFor(searchRequestFor(title)); ok {
			t.Fatal("live results appeared in cache before the indexer answered")
		}
		close(finish)
		synctest.Wait()
		if results, ok := s.peekSearchCacheFor(searchRequestFor(title)); !ok || len(results) != 1 || results[0].ID != "later" {
			t.Fatalf("background discovery did not populate the cache: %+v, hit=%t", results, ok)
		}
	})
}
