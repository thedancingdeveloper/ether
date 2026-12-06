package aiolib

import (
	"fmt"
	"sort"
)

// recentWindow is how far back the "recent" monitor mode reaches.
const recentWindow = 90 * 24 * 3600

// EpisodeInfo describes one known episode of a show for mode expansion.
type EpisodeInfo struct {
	Season  int
	Episode int
	AirDate int64 // unix seconds; 0 unknown
	HasFile bool  // a validated/library file already exists
}

// ValidMode reports whether mode is a supported monitor mode.
func ValidMode(mode string) bool {
	switch mode {
	case ModeLatestSeason, ModeAll, ModeFuture, ModeMissing, ModeExisting,
		ModeRecent, ModePilot, ModeFirstSeason, ModeNone:
		return true
	}
	return false
}

// ExpandMonitorMode returns one EpisodeMonitor per input episode with
// Monitored set according to the Sonarr-style mode. Season 0 (specials) is
// monitored only when specials is true and the mode is not "none". now is
// unix seconds. Output is sorted by season, episode.
func ExpandMonitorMode(catalogKey int64, mode string, specials bool, eps []EpisodeInfo, now int64) ([]EpisodeMonitor, error) {
	if !ValidMode(mode) {
		return nil, fmt.Errorf("aiolib: unknown monitor mode %q", mode)
	}
	sorted := append([]EpisodeInfo(nil), eps...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Season != sorted[j].Season {
			return sorted[i].Season < sorted[j].Season
		}
		return sorted[i].Episode < sorted[j].Episode
	})
	first, latest := 0, 0 // lowest / highest regular (non-zero) season
	for _, e := range sorted {
		if e.Season <= 0 {
			continue
		}
		if first == 0 || e.Season < first {
			first = e.Season
		}
		if e.Season > latest {
			latest = e.Season
		}
	}
	aired := func(e EpisodeInfo) bool { return e.AirDate > 0 && e.AirDate <= now }
	out := make([]EpisodeMonitor, 0, len(sorted))
	pilotSeen := false
	for _, e := range sorted {
		on := false
		switch mode {
		case ModeAll:
			on = true
		case ModeFuture:
			on = !aired(e) // unaired or undated
		case ModeMissing:
			on = !e.HasFile && aired(e)
		case ModeExisting:
			on = e.HasFile
		case ModeRecent:
			on = e.AirDate == 0 || e.AirDate >= now-recentWindow
		case ModePilot:
			if e.Season > 0 && e.Season == first && !pilotSeen {
				on, pilotSeen = true, true
			}
		case ModeFirstSeason:
			on = e.Season > 0 && e.Season == first
		case ModeLatestSeason:
			on = e.Season > 0 && e.Season == latest
		case ModeNone:
		}
		if e.Season == 0 {
			// Specials follow the toggle, not the season-based rules.
			on = specials && mode != ModeNone
			if specials && (mode == ModeMissing || mode == ModeExisting || mode == ModeFuture || mode == ModeRecent) {
				on = specialMatches(mode, e, now)
			}
		}
		out = append(out, EpisodeMonitor{CatalogKey: catalogKey, Season: e.Season, Episode: e.Episode, Monitored: on, AirDate: e.AirDate})
	}
	return out, nil
}

// specialMatches applies the per-episode modes to a season-0 episode.
func specialMatches(mode string, e EpisodeInfo, now int64) bool {
	aired := e.AirDate > 0 && e.AirDate <= now
	switch mode {
	case ModeFuture:
		return !aired
	case ModeMissing:
		return !e.HasFile && aired
	case ModeExisting:
		return e.HasFile
	case ModeRecent:
		return e.AirDate == 0 || e.AirDate >= now-recentWindow
	}
	return false
}
