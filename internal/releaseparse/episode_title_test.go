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
