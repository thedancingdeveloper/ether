package playback

import (
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// episodeTitleRuleTitle is a catalogue episode whose season's other episode
// titles are set, as the catalogue supplies them at playback open.
func episodeTitleRuleTitle(show string, season, episode int, title string, siblings map[int]string) *core.Title {
	return &core.Title{
		Key:                 core.EpisodeKey(2001, season, episode),
		Type:                core.TypeEpisode,
		ShowTitle:           show,
		Season:              season,
		Episode:             episode,
		Title:               title,
		SeasonEpisodeTitles: siblings,
	}
}

// A release whose subtitle is a tag, a year, a wording variant or a spelling
// variant of the requested episode's title is accepted, and so is one whose
// subtitle matches no other episode of the season.
func TestReleaseEpisodeTitleVariantsAccepted(t *testing.T) {
	for _, tc := range []struct {
		name  string
		title *core.Title
	}{
		{"Spider-Noir.S01E01.BW.2160p.AMZN.WEB-DL.DUAL.DDP5.1.Atmos.DoVi.HDR.H.265-TURG",
			episodeTitleRuleTitle("Spider-Noir", 1, 1, "Step into My Office", map[int]string{2: "Cold Open"})},
		{"Star.Wars.Visions.Presents.The.Ninth.Jedi.S01E08.FiNAL.The.Ninth.Jedi.MULTi.AD.2160p.DSNP.WEB.DV.HDR.H265-BYOR",
			episodeTitleRuleTitle("Star Wars Visions Presents", 1, 8, "The Ninth Jedi", map[int]string{7: "Ronin"})},
		{"The.Walking.Dead.S01E04.Vatos.2010.BluRay.1080p.AVC.TrueHD.5.1.REMUX-FraMeSToR",
			episodeTitleRuleTitle("The Walking Dead", 1, 4, "Vatos", map[int]string{5: "Wildfire", 6: "TS-19"})},
		{"Silo.S02E02.Order.REPACK2.2160p.ATVP.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-Kitsune",
			episodeTitleRuleTitle("Silo", 2, 2, "Order", map[int]string{1: "Freeze", 3: "Cliffs"})},
		{"Slow.Horses.S06E06.Judgment.Day.2160p.ATVP.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-Kitsune",
			episodeTitleRuleTitle("Slow Horses", 6, 6, "Judgement Day", map[int]string{5: "Hung Over", 7: "Hot Leak"})},
		{"Taskmaster.Australia.S05E04.Jesus.would.have.nailed.this.1080p.WEB.H264-GRP",
			episodeTitleRuleTitle("Taskmaster Australia", 5, 4, "Jesus Would've Nailed This", map[int]string{3: "Dinner Party"})},
		{"The.Chelsea.Detective.S01E02.Mrs.and.Mrs.Romano.1080p.WEB.H264-GRP",
			episodeTitleRuleTitle("The Chelsea Detective", 1, 2, "Mrs Romano", map[int]string{1: "Pilot", 3: "Shadows"})},
		{"The.Middle.S09E13.Mamapalooza.1080p.WEB.H264-GRP",
			episodeTitleRuleTitle("The Middle", 9, 13, "Mommapalooza", map[int]string{12: "Cheese Diet"})},
		{"The.First.48.S29E02.Betrayed.1080p.WEB.H264-GRP",
			episodeTitleRuleTitle("The First 48", 29, 2, "Betrayal", map[int]string{1: "Bad Blood"})},
		{"Avatar.Seven.Havens.S01E13.The.Root.of.Chakra.1080p.WEB.H264-GRP",
			episodeTitleRuleTitle("Avatar: Seven Havens", 1, 13, "The Root Chakra", map[int]string{12: "Fire Nation Bounty"})},
		{"Chad.Powers.S02E01.7deg.Quarto.2160p.DSNP.WEB-DL.DDP5.1.DV.HDR.H.265.DUAL-Full3R",
			episodeTitleRuleTitle("Chad Powers", 2, 1, "Seventh Quarter", map[int]string{2: "Pitch Meeting", 3: "Lupus"})},
	} {
		rel := core.Release{ID: tc.name, Name: tc.name, Info: releaseparse.Parse(tc.name)}
		if ok, reason := releaseMatchReason(rel, tc.title); !ok {
			t.Errorf("%s rejected for %q: %s", tc.name, tc.title.Title, reason)
		}
	}
}

// A release whose subtitle positively matches the title of a different
// episode of the same season is still rejected as year_episode_title.
func TestReleaseEpisodeTitleNamesOtherEpisodeRejected(t *testing.T) {
	for _, tc := range []struct {
		name  string
		title *core.Title
	}{
		{"The.Chelsea.Detective.S04E02.The.13th.Earl.1080p.AMZN.WEB-DL.DDP5.1.H.264-playWEB",
			episodeTitleRuleTitle("The Chelsea Detective", 4, 2, "Death on the Aether (2)", map[int]string{3: "The 13th Earl (1)"})},
		{"The.Chelsea.Detective.S04E03.Beauty.Costs.1080p.AMZN.WEB-DL.DDP5.1.H.264-playWEB",
			episodeTitleRuleTitle("The Chelsea Detective", 4, 3, "The 13th Earl (1)", map[int]string{2: "Death on the Aether (2)", 5: "Beauty Costs"})},
		{"Coven.Academy.S01E10.Time.Warp.MULTI.1080p.DSNP.US.WEB-DL.DDP5.1.x264-AndreMor",
			episodeTitleRuleTitle("Coven Academy", 1, 10, "Bloodlines / After the Ashes", map[int]string{5: "Time Warp / The Night It Happened"})},
	} {
		rel := core.Release{ID: tc.name, Name: tc.name, Info: releaseparse.Parse(tc.name)}
		if ok, reason := releaseMatchReason(rel, tc.title); ok || reason != "year_episode_title" {
			t.Errorf("%s: ok=%v reason=%q, want year_episode_title", tc.name, ok, reason)
		}
	}
}

// A same-named show from another series year is still rejected by the
// series-year clause, whatever the episode title says.
func TestReleaseSeriesYearStillRejectsOtherSeries(t *testing.T) {
	name := "Doctor.Who.1963.S01E01.An.Unearthly.Child.1080p.BluRay.x264-GRP"
	title := episodeTitleRuleTitle("Doctor Who", 1, 1, "An Unearthly Child", map[int]string{2: "The Cave of Skulls"})
	title.ShowYear = 2005
	rel := core.Release{ID: name, Name: name, Info: releaseparse.Parse(name)}
	if ok, reason := releaseMatchReason(rel, title); ok || reason != "series_year" {
		t.Fatalf("ok=%v reason=%q, want series_year", ok, reason)
	}
}

// The release-identity WARN logs a repeat of the same rejection once per
// window; the next line counts what it suppressed, and the set stays bounded.
func TestIdentityRejectLogDedupes(t *testing.T) {
	var l identityRejectLog
	k := identityRejectKey{release: "Show.S01E02.Other.Story", reason: "year_episode_title", season: 1, episode: 2}
	now := time.Unix(1_700_000_000, 0)
	if logged, _ := l.allow(k, now); !logged {
		t.Fatal("first rejection not logged")
	}
	for range 3 {
		if logged, _ := l.allow(k, now.Add(time.Minute)); logged {
			t.Fatal("repeat inside the window logged")
		}
	}
	if logged, suppressed := l.allow(k, now.Add(identityRejectWindow)); !logged || suppressed != 3 {
		t.Fatalf("after window: logged=%v suppressed=%d, want true 3", logged, suppressed)
	}
	other := k
	other.reason = "series_year"
	if logged, _ := l.allow(other, now.Add(time.Minute)); !logged {
		t.Fatal("different reason suppressed")
	}
	for i := range identityRejectMax + 10 {
		l.allow(identityRejectKey{release: strconv.Itoa(i)}, now)
	}
	if n := len(l.seen); n > identityRejectMax {
		t.Fatalf("set holds %d keys, want at most %d", n, identityRejectMax)
	}
}
