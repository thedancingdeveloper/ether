package playback

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Each case is a crafted release/title pair that the identity check rejects
// through exactly one clause; want is that clause's reason code. The empty
// reason marks a pair the check accepts.
func TestReleaseMatchReasonCodes(t *testing.T) {
	episode := func(season, number int) *core.Title {
		return &core.Title{Type: core.TypeEpisode, Season: season, Episode: number, ShowTitle: "Show", Title: "Stone and Sky"}
	}
	tvdbTitle := episode(1, 2)
	tvdbTitle.EpisodeOrder = core.EpisodeOrder{Source: core.MetadataTVDB}
	dated := episode(1, 2)
	dated.EpisodeOrder = core.EpisodeOrder{Source: core.MetadataTVDB}
	dated.EpisodeAirDate = time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	absolute := episode(1, 2)
	absolute.AbsoluteEpisode = 100
	addon := episode(1, 2)
	addon.ShowTitle = "Neagley"
	addon.ShowIDs = core.IDs{IMDB: "tt0000001"}
	yearTitle := episode(1, 2)
	yearTitle.ShowYear = 2005
	tests := []struct {
		name  string
		rel   core.Release
		title *core.Title
		want  string
	}{
		{
			name:  "accepts plain episode",
			rel:   core.Release{Name: "Show.S01E02.1080p.WEB", Info: core.ReleaseInfo{Episodes: []int{2}}},
			title: episode(1, 2),
		},
		{
			name:  "id_conflict",
			rel:   core.Release{Name: "Show.S01E02.1080p.WEB", TitleIDs: core.IDs{TMDB: 2}, Info: core.ReleaseInfo{Episodes: []int{2}}},
			title: &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 2, ShowIDs: core.IDs{TMDB: 1}},
			want:  "id_conflict",
		},
		{
			name:  "season_split",
			rel:   core.Release{Name: "Show.S01E02.1080p.WEB", Target: &core.ReleaseTarget{SeasonSplit: true}, Info: core.ReleaseInfo{Episodes: []int{2}}},
			title: tvdbTitle,
			want:  "season_split",
		},
		{
			name:  "season_split_numbering",
			rel:   core.Release{Name: "Show.S02E03.1080p.WEB", Target: &core.ReleaseTarget{SeasonSplit: true, CanonicalSeason: 2, CanonicalEpisode: 3, Season: 2, Episode: 3}, Info: core.ReleaseInfo{Episodes: []int{3}}},
			title: episode(2, 3),
			want:  "season_split_numbering",
		},
		{
			name:  "canonical_mismatch",
			rel:   core.Release{Name: "Show.S01E05.1080p.WEB", Target: &core.ReleaseTarget{CanonicalSeason: 1, CanonicalEpisode: 5, Season: 1, Episode: 5}, Info: core.ReleaseInfo{Episodes: []int{5}}},
			title: episode(1, 4),
			want:  "canonical_mismatch",
		},
		{
			name:  "special_title",
			rel:   core.Release{Name: "Show.S00E01.Completely.Different.Special.1080p.WEB", Info: core.ReleaseInfo{Seasons: []int{0}, Episodes: []int{1}}},
			title: &core.Title{Type: core.TypeEpisode, Season: 0, Episode: 1, ShowTitle: "Show", Title: "Pilot"},
			want:  "special_title",
		},
		{
			name:  "season_pack_season",
			rel:   core.Release{Name: "Show.S02.1080p.WEB", Info: core.ReleaseInfo{Seasons: []int{2}, FullSeason: true}},
			title: episode(1, 1),
			want:  "season_pack_season",
		},
		{
			name:  "absolute_conflict",
			rel:   core.Release{Name: "Show.S01E07.050.1080p.WEB", Info: core.ReleaseInfo{Episodes: []int{7}, AbsoluteEpisodes: []int{50}}},
			title: absolute,
			want:  "absolute_conflict",
		},
		{
			name:  "episode_numbers",
			rel:   core.Release{Name: "Show.S01E05.1080p.WEB", Info: core.ReleaseInfo{Episodes: []int{5}}},
			title: episode(1, 2),
			want:  "episode_numbers",
		},
		{
			name:  "target_mismatch",
			rel:   core.Release{Name: "Show.S01E02.1080p.WEB", Target: &core.ReleaseTarget{Season: 1, Episode: 3}, Info: core.ReleaseInfo{Episodes: []int{2}}},
			title: episode(1, 2),
			want:  "target_mismatch",
		},
		{
			name:  "lookup_id_conflict",
			rel:   core.Release{Name: "Show.S01E02.1080p.WEB", StremioEpisodeIMDb: "tt0000001", Info: core.ReleaseInfo{Episodes: []int{2}}},
			title: &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 2, ShowTitle: "Show", Title: "Stone and Sky", ShowIDs: core.IDs{IMDB: "tt0000002"}},
			want:  "lookup_id_conflict",
		},
		{
			name:  "addon_series_conflict",
			rel:   core.Release{Name: "Other.Show.S01E02.1080p.WEB", StremioEpisodeIMDb: "tt0000001", Info: core.ReleaseInfo{Title: "Other Show", Episodes: []int{2}}},
			title: addon,
			want:  "addon_series_conflict",
		},
		{
			name:  "daily_unmatched",
			rel:   core.Release{Name: "Other.Show.2020.01.02.1080p.WEB", Info: core.ReleaseInfo{Title: "Other Show", AirDate: "2020-01-02"}},
			title: dated,
			want:  "daily_unmatched",
		},
		{
			name:  "series_year",
			rel:   core.Release{Name: "Show.2010.S01E02.1080p.WEB", Info: core.ReleaseInfo{Year: 2010, Episodes: []int{2}}},
			title: yearTitle,
			want:  "series_year",
		},
		{
			name: "year_episode_title",
			rel:  core.Release{Name: "Show.S01E02.Other.Story.1080p.WEB", Info: core.ReleaseInfo{Episodes: []int{2}}},
			// A subtitle is rejected only when it names another episode of the
			// season (the new rule); the season's episode 3 carries that title.
			title: &core.Title{Type: core.TypeEpisode, Season: 1, Episode: 2, ShowTitle: "Show", Title: "Stone and Sky", SeasonEpisodeTitles: map[int]string{3: "Other Story"}},
			want:  "year_episode_title",
		},
		{
			name:  "torrent_only",
			rel:   core.Release{Name: "Space.Pilot.2005.S02E02.1080p.WEB", Protocol: core.ProtocolTorrent},
			title: &core.Title{Type: core.TypeEpisode, Season: 2, Episode: 2, ShowYear: 2005, Title: "Stone and Sky"},
			want:  "torrent_only",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok, reason := releaseMatchReason(tc.rel, tc.title)
			if reason != tc.want {
				t.Fatalf("reason = %q, want %q", reason, tc.want)
			}
			if ok != (tc.want == "") {
				t.Fatalf("ok = %v with reason %q", ok, reason)
			}
			if releaseMatchesTitle(tc.rel, tc.title) != ok {
				t.Fatal("releaseMatchesTitle disagrees with releaseMatchReason")
			}
		})
	}
}

func debridPayloadFixture(t *testing.T, onDemand bool, path string, target *core.ReleaseTarget) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{"onDemand": onDemand, "path": path, "target": target})
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte(debridPayloadPrefix), body...)
}

func TestPayloadMatchReasonCodes(t *testing.T) {
	episode := func(season, number int) *core.Title {
		return &core.Title{Type: core.TypeEpisode, Season: season, Episode: number, ShowTitle: "Show", Title: "Pilot"}
	}
	special := &core.Title{Type: core.TypeEpisode, Season: 0, Episode: 1, ShowTitle: "Show", Title: "Pilot"}
	tvdb := episode(1, 2)
	tvdb.EpisodeOrder = core.EpisodeOrder{Source: core.MetadataTVDB}
	absolute := episode(1, 2)
	absolute.AbsoluteEpisode = 100
	addon := episode(1, 2)
	addon.ShowTitle = "Neagley"
	tests := []struct {
		name  string
		nzb   []byte
		title *core.Title
		want  string
	}{
		{name: "accepts matching file", nzb: debridPayloadFixture(t, false, "Show.S01E02.mkv", nil), title: episode(1, 2)},
		{name: "payload_season_split", nzb: debridPayloadFixture(t, false, "Show.S01E02.mkv", &core.ReleaseTarget{SeasonSplit: true}), title: tvdb, want: "payload_season_split"},
		{name: "payload_season_split_numbering", nzb: debridPayloadFixture(t, false, "Show.S02E03.mkv", &core.ReleaseTarget{SeasonSplit: true, CanonicalSeason: 2, CanonicalEpisode: 3, Season: 2, Episode: 3}), title: episode(2, 3), want: "payload_season_split_numbering"},
		{name: "payload_canonical_mismatch", nzb: debridPayloadFixture(t, false, "Show.S01E05.mkv", &core.ReleaseTarget{CanonicalSeason: 1, CanonicalEpisode: 5, Season: 1, Episode: 5}), title: episode(1, 4), want: "payload_canonical_mismatch"},
		{name: "payload_special_target", nzb: debridPayloadFixture(t, false, "Show.S00E01.mkv", nil), title: special, want: "payload_special_target"},
		{name: "payload_special_title", nzb: debridPayloadFixture(t, false, "Show.S00E01.Completely.Different.Special.mkv", &core.ReleaseTarget{Season: 0, Episode: 1, ShowTitles: []string{"Show"}}), title: special, want: "payload_special_title"},
		{name: "payload_special_episode", nzb: debridPayloadFixture(t, false, "Pilot.S00E05.mkv", &core.ReleaseTarget{Season: 0, Episode: 1}), title: special, want: "payload_special_episode"},
		{name: "payload_addon_series_conflict", nzb: debridPayloadFixture(t, true, "Other.Show.S01E02.mkv", nil), title: addon, want: "payload_addon_series_conflict"},
		{name: "payload_absolute_conflict", nzb: debridPayloadFixture(t, false, "Show - 050.mkv", nil), title: absolute, want: "payload_absolute_conflict"},
		{name: "payload_episode_numbers", nzb: debridPayloadFixture(t, false, "Show.S01E09.mkv", nil), title: episode(1, 2), want: "payload_episode_numbers"},
		{name: "payload_season_folder", nzb: debridPayloadFixture(t, false, "Show/Season 2/Show.mkv", nil), title: episode(1, 2), want: "payload_season_folder"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ok, reason := payloadMatchReason(tc.nzb, tc.title)
			if reason != tc.want {
				t.Fatalf("reason = %q, want %q", reason, tc.want)
			}
			if ok != (tc.want == "") {
				t.Fatalf("ok = %v with reason %q", ok, reason)
			}
			if payloadMatchesTitle(tc.nzb, tc.title) != ok {
				t.Fatal("payloadMatchesTitle disagrees with payloadMatchReason")
			}
		})
	}
}

func TestTargetEpisodeNumbersReasonCodes(t *testing.T) {
	if s, e, reason := targetEpisodeNumbersReason(nil, 3, 4); s != 3 || e != 4 || reason != "" {
		t.Fatalf("nil target = (%d, %d, %q)", s, e, reason)
	}
	if s, e, reason := targetEpisodeNumbersReason(&core.ReleaseTarget{CanonicalSeason: 1, CanonicalEpisode: 2, Season: 1, Episode: 9}, 1, 2); s != 1 || e != 9 || reason != "" {
		t.Fatalf("mapped target = (%d, %d, %q)", s, e, reason)
	}
	if _, _, reason := targetEpisodeNumbersReason(&core.ReleaseTarget{SeasonSplit: true, CanonicalSeason: 2, CanonicalEpisode: 3, Season: 2, Episode: 3}, 2, 3); reason != "season_split_numbering" {
		t.Fatalf("split reason = %q", reason)
	}
	if _, _, reason := targetEpisodeNumbersReason(&core.ReleaseTarget{CanonicalSeason: 1, CanonicalEpisode: 2, Season: 1, Episode: 9}, 1, 3); reason != "canonical_mismatch" {
		t.Fatalf("canonical reason = %q", reason)
	}
}
