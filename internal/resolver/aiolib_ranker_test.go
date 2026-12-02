package resolver

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestRankCandidatesPrefers4KOverHigherGrabs1080p(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	title := matrixTitle()
	target := aiolib.SearchTarget{
		Request: core.SearchRequest{
			Type:  core.TypeMovie,
			Title: title.Title,
			Year:  title.Year,
			IDs:   title.IDs,
		},
		QualityProfile: "4K",
	}

	hd := rel("hd", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-FLUX", 8000)
	hd.Grabs = 500
	uhd := rel("uhd", "The.Signal.1999.2160p.WEB-DL.DDP5.1.HDR10.H.265-GRP", 18000)
	uhd.Grabs = 5

	ranked, err := svc.RankCandidates(context.Background(), title, target, []core.Release{hd, uhd})
	if err != nil {
		t.Fatalf("RankCandidates: %v", err)
	}
	if len(ranked) != 2 {
		t.Fatalf("len(ranked) = %d, want 2", len(ranked))
	}
	if ranked[0].ID != "uhd" {
		t.Fatalf("ranked[0].ID = %q, want %q (4K must beat higher-grab 1080p)", ranked[0].ID, "uhd")
	}
	if ranked[1].ID != "hd" {
		t.Fatalf("ranked[1].ID = %q, want %q", ranked[1].ID, "hd")
	}
}

func TestRankCandidatesRejectsScreenerNonUsenetAndPassword(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	title := matrixTitle()
	target := aiolib.SearchTarget{
		Request: core.SearchRequest{
			Type:  core.TypeMovie,
			Title: title.Title,
			Year:  title.Year,
			IDs:   title.IDs,
		},
		QualityProfile: "4K",
	}

	screener := rel("scr", "The.Signal.1999.1080p.SCREENER.WEB-DL.H264-GRP", 5000)
	screener.Grabs = 999
	torrent := rel("tor", "The.Signal.1999.2160p.BluRay.REMUX.HEVC-GRP", 50000)
	torrent.Protocol = core.ProtocolTorrent
	passworded := rel("pwd", "The.Signal.1999.2160p.WEB-DL.HDR10.H.265-PWD", 18000)
	passworded.Password = true
	good := rel("uhd", "The.Signal.1999.2160p.WEB-DL.DDP5.1.HDR10.H.265-GRP", 18000)
	good.Grabs = 1

	ranked, err := svc.RankCandidates(context.Background(), title, target, []core.Release{screener, torrent, passworded, good})
	if err != nil {
		t.Fatalf("RankCandidates: %v", err)
	}
	if len(ranked) != 1 || ranked[0].ID != "uhd" {
		t.Fatalf("ranked = %+v, want only uhd", ranked)
	}
}

func TestRankCandidatesUnknownProfileFallsBackToDefault(t *testing.T) {
	cfg := testCfg()
	cfg.Quality.Default = "4K"
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, cfg, Options{})
	title := matrixTitle()
	target := aiolib.SearchTarget{
		Request: core.SearchRequest{
			Type:  core.TypeMovie,
			Title: title.Title,
			Year:  title.Year,
			IDs:   title.IDs,
		},
		QualityProfile: "Deleted-Profile",
	}

	hd := rel("hd", "The.Signal.1999.1080p.WEB-DL.DDP5.1.H.264-FLUX", 8000)
	hd.Grabs = 500
	uhd := rel("uhd", "The.Signal.1999.2160p.WEB-DL.DDP5.1.HDR10.H.265-GRP", 18000)
	uhd.Grabs = 5

	ranked, err := svc.RankCandidates(context.Background(), title, target, []core.Release{hd, uhd})
	if err != nil {
		t.Fatalf("RankCandidates: %v", err)
	}
	if len(ranked) == 0 || ranked[0].ID != "uhd" {
		t.Fatalf("ranked = %+v, want uhd first via default 4K profile", ranked)
	}
}

func TestRankCandidatesEpisodeWithShowTitle(t *testing.T) {
	svc := New(&fakeIndexer{}, fakeHealth{}, nil, testCfg(), Options{})
	show := &core.Title{
		Key:      core.ShowKey(1437),
		Type:     core.TypeShow,
		IDs:      core.IDs{TMDB: 1437},
		Title:    "Firefly",
		Year:     2002,
		Language: "en",
	}
	target := aiolib.SearchTarget{
		Request: core.SearchRequest{
			Type:    core.TypeEpisode,
			Title:   "Firefly",
			Year:    2002,
			Season:  1,
			Episode: 5,
			IDs:     show.IDs,
		},
		QualityProfile: "4K",
	}

	hd := rel("hd", "Firefly.S01E05.1080p.WEB-DL.DDP5.1.H.264-GRP", 2500)
	hd.Grabs = 400
	uhd := rel("uhd", "Firefly.S01E05.2160p.WEB-DL.DDP5.1.HDR10.H.265-GRP", 5500)
	uhd.Grabs = 4
	wrongEp := rel("wrong", "Firefly.S01E06.2160p.WEB-DL.DDP5.1.HDR10.H.265-GRP", 5500)
	wrongEp.Grabs = 999

	ranked, err := svc.RankCandidates(context.Background(), show, target, []core.Release{hd, uhd, wrongEp})
	if err != nil {
		t.Fatalf("RankCandidates: %v", err)
	}
	if len(ranked) != 2 {
		t.Fatalf("len(ranked) = %d, want 2 (wrong episode rejected)", len(ranked))
	}
	if ranked[0].ID != "uhd" {
		t.Fatalf("ranked[0].ID = %q, want %q", ranked[0].ID, "uhd")
	}
}
