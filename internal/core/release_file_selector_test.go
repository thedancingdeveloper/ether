package core

import "testing"

func TestReleaseFileSelector(t *testing.T) {
	s := ReleaseFileSelector{
		Title: "fixture 2", Extensions: []string{"bin", "dat"},
		PreferredTags: []string{"usa", "world", "europe"},
		ExcludedTags:  []string{"beta", "demo"},
	}
	if !s.Valid() {
		t.Fatal("valid selector rejected")
	}
	for _, check := range []struct {
		name  string
		paths []string
		want  int
	}{
		{"region and format", []string{"Fixture 2 (USA).pdf", "Fixture 2 (Europe).bin", "Pack/Fixture 2 (USA).dat"}, 2},
		{"wrong edition", []string{"Fixture 2 (USA) (Beta 2).bin", "Fixture 3.bin"}, -1},
		{"ambiguous revisions", []string{"Fixture 2 (USA).bin", "Fixture 2 (USA) (Rev 1).dat"}, -1},
		{"unique archive", []string{"README.txt", "Set.7z"}, 1},
		{"named archive", []string{"Other.zip", "Fixture 2 (World).rar"}, 1},
		{"unrelated archives", []string{"Other.zip", "Also other.7z"}, -1},
	} {
		t.Run(check.name, func(t *testing.T) {
			if got := s.Best(check.paths, true); got != check.want {
				t.Errorf("selected %d, want %d", got, check.want)
			}
		})
	}
}
