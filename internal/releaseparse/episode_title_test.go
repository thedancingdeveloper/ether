package releaseparse

import "testing"

func TestEpisodeTitleIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		ok         bool
	}{
		{"Space.Pilot.S02E02.Light.1080p.WEB.H264-GRP", "Stone and Sky", false},
		{"Example.Show.S01E01.Q.R.S.T.1080p.WEB-DL", "Q.R.S.T.", true},
		{"Example.Show.S01E01.Q.R.S.T.1080p.WEB-DL", "A Different Episode", false},
		{"Space.Pilot.S02E02.Stone.and.Sky.1080p.WEB.H264-GRP", "Stone & Sky", true},
		{"Space.Pilot.S02E02.1080p.WEB.H264-GRP", "Stone and Sky", true},
		{"Space.Pilot.S02E02.REPACK.1080p.WEB.H264-GRP", "Stone and Sky", true},
		{"Space.Pilot.S02E02.ENG.1080p.WEB.H264-GRP", "Stone and Sky", true},
		{"Space.Pilot.S02E02.Light.1080p.WEB.H264-GRP", "Episode 2", true},
		{"Space.Pilot.S02E02.Stone.and.Sky.Part.2.720p.WEB.H264-GRP", "Stone and Sky (2)", true},
		{"Space.Pilot.S02E02.Stone.and.Sky.Pt02.720p.WEB.H264-GRP", "Stone and Sky (2)", true},
		{"Space.Pilot.S02E02.Stone.and.Sky.2.720p.WEB.H264-GRP", "Stone and Sky Part 2", true},
		{"Space.Pilot.S02E02.Stone.and.Sky.Part.1.720p.WEB.H264-GRP", "Stone and Sky (2)", false},
		{"Space.Pilot.S02E02.A.Part.of.Me.720p.WEB.H264-GRP", "A Part of Me", true},
	} {
		if got := EpisodeTitleMatches(tc.name, tc.want); got != tc.ok {
			t.Errorf("%q vs %q: %v", tc.name, tc.want, got)
		}
	}
	if got := EpisodeSeriesYear("Space.Pilot.2005.S02E02.2006.1080p", 2005); got != 2005 {
		t.Fatalf("series year %d", got)
	}
	if got := EpisodeSeriesYear("Space.Pilot.S02E02.2006.1080p", 2006); got != 0 {
		t.Fatalf("episode title became series year: %d", got)
	}
}

// Real scene and streaming names whose episode subtitle was rejected: a
// streaming source tag not in the tail list, a repeated show title ahead of
// the subtitle, and a catalogue subtitle that differs by one word.
func TestEpisodeTitleRealReleaseTails(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		ok         bool
		evidence   bool
	}{
		{"Grand.Designs.S28E02.ALL4.1080p.WEB-DL.AAC.2.0.H264-WoKE", "Kentish Town 2026", true, false},
		{"Georgie.and.Mandys.First.Marriage.S02E13.Georgie..Mandys.First.Marriage.A.Big.Birthday.and.Tequila.Shots.2160p.AMZN.WEB-DL.DD+5.1.H.265-playWEB", "A Big Birthday and Tequila Shots", true, true},
		{"Georgie.and.Mandys.First.Marriage.S02E05.A.Pregnancy.Test.and.an.Old.Mans.Gallbladder.2160p.REPACK.AMZN.WEB-DL.DDP5.1.H.265-NTb", "A Pregnancy Test and an Old Man’s Prostate", true, false},
		{"Show.S01E02.The.Wrong.Episode.1080p.WEB-DL", "Kentish Town 2026", false, false},
		{"Show.S01E02.Big.Birthday.Dinner.1080p.WEB-DL", "Big Birthday Party", false, false},
		{"Show.S01E02.Kentish.Town.2026.ITVX.1080p.WEB-DL", "Kentish Town 2026", true, true},
	} {
		if got := EpisodeTitleMatches(tc.name, tc.want); got != tc.ok {
			t.Errorf("EpisodeTitleMatches(%q, %q) = %v, want %v", tc.name, tc.want, got, tc.ok)
		}
		if got := EpisodeTitleEvidence(tc.name, tc.want); got != tc.evidence {
			t.Errorf("EpisodeTitleEvidence(%q, %q) = %v, want %v", tc.name, tc.want, got, tc.evidence)
		}
	}
}

// Scene tags that follow SxxEyy without being a title (a Nordic subtitle
// tag, a French subtitle tag), and a numeric version or timestamp pair ahead
// of the resolution, must not be read as the episode subtitle.
func TestEpisodeTitleTagsAndNumericTails(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		ok         bool
	}{
		{"Deadliest.Catch.S22E05.NORDiC.REPACK.1080p.WEB.H265-EGEN", "Pacific Pressure", true},
		{"Deadliest.Catch.S22E05.NORDIC.1080p.WEB.H265-EGEN", "Pacific Pressure", true},
		{"Deadliest.Catch.S22E05.VOSTFR.1080p.WEB.H265-EGEN", "Pacific Pressure", true},
		{"Deadliest.Catch.S22E05.DOCU.1080p.WEB.H265-EGEN", "Pacific Pressure", true},
		{"Cyberpunk.Edgerunners.S02E03.0.21.2160p.NF.WEB-DL.DDP5.1.DV.HDR.HEVC-NTb", "Night City", true},
		{"Cyberpunk.Edgerunners.S02E03.1.0.1080p.WEB-DL", "Night City", true},
		{"Cyberpunk.Edgerunners.S02E03.0.21.2160p.NF.WEB-DL", "1984", false},
		{"Show.S01E02.0.21.1080p.WEB-DL", "1984", false},
		{"Show.S01E02.The.Wrong.Episode.1080p.WEB-DL", "Kentish Town 2026", false},
		{"Show.S01E02.Pacific.Pressure.1080p.WEB-DL", "Night City", false},
	} {
		if got := EpisodeTitleMatches(tc.name, tc.want); got != tc.ok {
			t.Errorf("EpisodeTitleMatches(%q, %q) = %v, want %v", tc.name, tc.want, got, tc.ok)
		}
	}
	if EpisodeTitleEvidence("Cyberpunk.Edgerunners.S02E03.0.21.2160p.NF.WEB-DL", "Night City") {
		t.Error("numeric version pair is positive episode-title evidence")
	}
}

// Release tags that follow SxxEyy (a black-and-white edition, a FiNAL cut, a
// REPACK<n>), a show year before a source tag, and wording or spelling
// variants of the catalogue title are the same episode title: each must
// count as positive evidence for the requested episode.
func TestEpisodeTitleTagsYearsAndWordingVariants(t *testing.T) {
	for _, tc := range []struct {
		name, want string
	}{
		{"Star.Wars.Visions.Presents.The.Ninth.Jedi.S01E08.FiNAL.The.Ninth.Jedi.MULTi.AD.2160p.DSNP.WEB.DV.HDR.H265-BYOR", "The Ninth Jedi"},
		{"The.Walking.Dead.S01E04.Vatos.2010.BluRay.1080p.AVC.TrueHD.5.1.REMUX-FraMeSToR", "Vatos"},
		{"The.Walking.Dead.S01E05.Wildfire.2010.BluRay.1080p.AVC.TrueHD.5.1.REMUX-FraMeSToR", "Wildfire"},
		{"The.Walking.Dead.S01E06.TS-19.2010.BluRay.1080p.AVC.TrueHD.5.1.REMUX-FraMeSToR", "TS-19"},
		{"Silo.S02E02.Order.REPACK2.2160p.ATVP.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-Kitsune", "Order"},
		{"Silo.S02E03.Order.REPACK3.2160p.ATVP.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-Kitsune", "Order"},
		{"Slow.Horses.S06E06.Judgment.Day.2160p.ATVP.WEB-DL.DDP5.1.Atmos.DV.HDR.H.265-Kitsune", "Judgement Day"},
		{"Taskmaster.Australia.S05E04.Jesus.would.have.nailed.this.1080p.WEB.H264-GRP", "Jesus Would've Nailed This"},
		{"The.Chelsea.Detective.S01E02.Mrs.and.Mrs.Romano.1080p.WEB.H264-GRP", "Mrs Romano"},
		{"The.Middle.S09E13.Mamapalooza.1080p.WEB.H264-GRP", "Mommapalooza"},
		{"The.First.48.S29E02.Betrayed.1080p.WEB.H264-GRP", "Betrayal"},
		{"Avatar.Seven.Havens.S01E13.The.Root.of.Chakra.1080p.WEB.H264-GRP", "The Root Chakra"},
	} {
		if !EpisodeTitleMatches(tc.name, tc.want) {
			t.Errorf("EpisodeTitleMatches(%q, %q) = false", tc.name, tc.want)
		}
		if !EpisodeTitleEvidence(tc.name, tc.want) {
			t.Errorf("EpisodeTitleEvidence(%q, %q) = false", tc.name, tc.want)
		}
	}
}

// A release that carries only a black-and-white tag and no subtitle is not
// rejected for its missing title (lenient match), but it is no positive
// evidence for the catalogue title either.
func TestEpisodeTitleTagOnlyNameIsNotEvidence(t *testing.T) {
	name := "Spider-Noir.S01E01.BW.2160p.AMZN.WEB-DL.DUAL.DDP5.1.Atmos.DoVi.HDR.H.265-TURG"
	if !EpisodeTitleMatches(name, "Step into My Office") {
		t.Error("tag-only name rejected by the lenient match")
	}
	if EpisodeTitleEvidence(name, "Step into My Office") {
		t.Error("tag-only name is positive evidence for the episode title")
	}
}

// The other-episode test is exact: a title that differs only by one word
// spelling is not the same episode, and "/" separates alternative titles.
func TestEpisodeTitleIsTitleIsExact(t *testing.T) {
	for _, tc := range []struct {
		name, title string
		ok          bool
	}{
		{"The.Middle.S09E13.Mamapalooza.1080p.WEB.H264-GRP", "Mommapalooza", false},
		{"Slow.Horses.S06E06.Judgment.Day.2160p.ATVP.WEB-DL", "Judgement Day", true},
		{"The.Chelsea.Detective.S04E03.The.13th.Earl.1080p.AMZN.WEB-DL", "The 13th Earl (1)", true},
		{"The.Chelsea.Detective.S04E02.The.13th.Earl.1080p.AMZN.WEB-DL", "Death on the Aether (2)", false},
		{"Coven.Academy.S01E10.Time.Warp.MULTI.1080p.DSNP.US.WEB-DL.DDP5.1.x264-AndreMor", "Time Warp / The Night It Happened", true},
		{"Coven.Academy.S01E10.Time.Warp.MULTI.1080p.DSNP.US.WEB-DL.DDP5.1.x264-AndreMor", "Bloodlines / After the Ashes", false},
	} {
		if got := EpisodeTitleIsTitle(tc.name, tc.title); got != tc.ok {
			t.Errorf("EpisodeTitleIsTitle(%q, %q) = %v, want %v", tc.name, tc.title, got, tc.ok)
		}
	}
}
