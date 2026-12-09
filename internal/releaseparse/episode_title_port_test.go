package releaseparse

import "testing"

// Real release names whose episode subtitle was rejected: a repeated show
// title that drops the show's "and", a catalogue subtitle that differs in
// its last word, and subtitle or documentary tags right after SxxEyy.
func TestEpisodeTitleRealReleaseTails(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		evidence   bool
	}{
		{"Georgie.and.Mandys.First.Marriage.S02E13.Georgie..Mandys.First.Marriage.A.Big.Birthday.and.Tequila.Shots.2160p.AMZN.WEB-DL.DD+5.1.H.265-playWEB", "A Big Birthday and Tequila Shots", true},
		{"Georgie.and.Mandys.First.Marriage.S02E05.A.Pregnancy.Test.and.an.Old.Mans.Gallbladder.2160p.REPACK.AMZN.WEB-DL.DDP5.1.H.265-NTb", "A Pregnancy Test and an Old Man’s Prostate", false},
		{"Deadliest.Catch.S22E05.VOSTFR.1080p.WEB.H265-EGEN", "Pacific Pressure", false},
		{"Deadliest.Catch.S22E05.DOCU.1080p.WEB.H265-EGEN", "Pacific Pressure", false},
	} {
		if !EpisodeTitleMatches(tc.name, tc.want) {
			t.Errorf("EpisodeTitleMatches(%q, %q) = false, want true", tc.name, tc.want)
		}
		if got := EpisodeTitleEvidence(tc.name, tc.want); got != tc.evidence {
			t.Errorf("EpisodeTitleEvidence(%q, %q) = %v, want %v", tc.name, tc.want, got, tc.evidence)
		}
	}
}
