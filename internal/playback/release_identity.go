package playback

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const debridPayloadPrefix = "ETHER-DEBRID/1\n"

// payloadMatchesTitle verifies that a cached or resumed debrid payload's
// chosen file path matches the requested episode.
func payloadMatchesTitle(nzb []byte, title *core.Title) bool {
	ok, _ := payloadMatchReason(nzb, title)
	return ok
}

// payloadMatchReason is payloadMatchesTitle with the stable code of the clause
// that rejected the payload ("" when it matches). The clauses keep their order.
func payloadMatchReason(nzb []byte, title *core.Title) (bool, string) {
	if title == nil || title.Type != core.TypeEpisode || !bytes.HasPrefix(nzb, []byte(debridPayloadPrefix)) {
		return true, ""
	}
	var p struct {
		OnDemand bool                `json:"onDemand"`
		Path     string              `json:"path"`
		Target   *core.ReleaseTarget `json:"target"`
	}
	if err := json.Unmarshal(nzb[len(debridPayloadPrefix):], &p); err != nil || p.Path == "" {
		return true, ""
	}
	if p.Target != nil && p.Target.SeasonSplit && title.EpisodeOrder.Source == core.MetadataTVDB {
		return false, "payload_season_split"
	}
	season, episode := title.Season, title.Episode
	if episode <= 0 {
		return true, ""
	}
	origSeason, origEpisode := season, episode
	absolute := playbackAbsoluteEpisode(title, season, episode)
	var targetReason string
	season, episode, targetReason = targetEpisodeNumbersReason(p.Target, season, episode)
	if targetReason != "" {
		return false, "payload_" + targetReason
	}
	if season == 0 {
		if p.Target == nil || p.Target.Season != 0 || p.Target.Episode != episode {
			return false, "payload_special_target"
		}
		if !releaseparse.SpecialMatches(p.Path, title.Title, p.Target.SpecialTitles, p.Target.ShowTitles) {
			return false, "payload_special_title"
		}
		actual := episode
		if p.Target.AddonSpecialEpisode > 0 {
			actual = p.Target.AddonSpecialEpisode
		}
		info := releaseparse.Parse(path.Base(strings.ReplaceAll(p.Path, "\\", "/")))
		if releaseparse.EpisodeMatches(info, 0, actual) || (len(info.Seasons) == 0 && len(info.Episodes) == 0 && len(info.AbsoluteEpisodes) == 0 && releaseparse.SpecialTitleEvidence(path.Base(strings.ReplaceAll(p.Path, "\\", "/")), title.Title, p.Target.ShowTitles...)) {
			return true, ""
		}
		return false, "payload_special_episode"
	}
	normPath := strings.ReplaceAll(p.Path, "\\", "/")
	baseInfo := releaseparse.Parse(path.Base(normPath))
	fullInfo := releaseparse.Parse(strings.ReplaceAll(normPath, "/", " "))
	if p.OnDemand && !title.IsAnime() && len(baseInfo.Seasons) > 0 && len(baseInfo.Episodes) > 0 &&
		addonEpisodeSeriesConflict(baseInfo.Title, title) {
		return false, "payload_addon_series_conflict"
	}
	// The file's own season, else the one its nearest season folder
	// names: in a range pack "Show.S01-S05/S02/..." the whole path reads
	// as seasons 1 to 5 and would accept another season's file.
	folderSeasons := releaseparse.FolderSeasons(normPath)
	if len(baseInfo.Seasons) == 0 && len(folderSeasons) > 0 {
		baseInfo.Seasons = folderSeasons
		fullInfo.Seasons = folderSeasons
	}
	// episodeReason returns "" when info matches the wanted episode.
	episodeReason := func(info core.ReleaseInfo) string {
		if releaseparse.AbsoluteConflict(info, absolute) {
			return "payload_absolute_conflict"
		}
		anime := p.Target != nil && p.Target.Anime
		if releaseparse.EpisodeMatchesReleaseNumbering(info, season, episode, absolute, anime) {
			return ""
		}
		if p.Target != nil && p.Target.CanonicalSeason == origSeason && p.Target.CanonicalEpisode == origEpisode {
			if releaseparse.EpisodeMatches(info, origSeason, origEpisode) {
				return ""
			}
			for _, n := range p.Target.Aliases {
				if releaseparse.EpisodeMatches(info, n.Season, n.Episode) {
					return ""
				}
			}
		}
		if season > 0 && !info.FullSeason && releaseparse.EpisodeMatchesAirDate(info, cmp.Or(title.EpisodeAirDate, title.Released)) {
			if len(info.Episodes) == 0 && len(info.AbsoluteEpisodes) == 0 {
				return ""
			}
			if season > 1 && absolute <= 0 && len(info.Seasons) == 0 && len(info.AbsoluteEpisodes) == 0 && len(info.Episodes) == 1 && info.Episodes[0] > episode {
				return ""
			}
		}
		return "payload_episode_numbers"
	}
	if len(baseInfo.Episodes) > 0 || len(baseInfo.AbsoluteEpisodes) > 0 || baseInfo.AirDate != "" {
		reason := episodeReason(baseInfo)
		return reason == "", reason
	}
	if len(fullInfo.Episodes) > 0 || len(fullInfo.AbsoluteEpisodes) > 0 || fullInfo.AirDate != "" {
		reason := episodeReason(fullInfo)
		return reason == "", reason
	}
	// A classic "Season 1/05 - Title.mkv" carries no episode Parse reads,
	// but its season folder still has to be the wanted season.
	if len(baseInfo.Seasons) > 0 {
		if slices.Contains(baseInfo.Seasons, season) || slices.Contains(baseInfo.Seasons, origSeason) ||
			p.Target != nil && slices.ContainsFunc(p.Target.Aliases, func(n core.EpisodeNumber) bool { return slices.Contains(baseInfo.Seasons, n.Season) }) {
			return true, ""
		}
		return false, "payload_season_folder"
	}
	return true, ""
}

// releaseMatchesTitle applies the same episode identity constraints to fresh,
// warmed, remembered and failover choices. Unknown filename metadata is not
// proof of identity; it only permits the resolver/file selector to continue.
func releaseMatchesTitle(rel core.Release, title *core.Title) bool {
	ok, _ := releaseMatchReason(rel, title)
	return ok
}

// releaseMatchReason is releaseMatchesTitle with the stable code of the clause
// that rejected the release ("" when it matches). The clauses keep their order.
func releaseMatchReason(rel core.Release, title *core.Title) (bool, string) {
	if title == nil {
		return true, ""
	}
	expected := title.IDs
	if title.Type == core.TypeEpisode {
		expected = title.ShowIDs
	}
	idMatch, idConflict := releaseparse.CompareTitleIDs(rel.ReportedTitleIDs(), expected)
	if idConflict {
		return false, "id_conflict"
	}
	if title.Type != core.TypeEpisode {
		return true, ""
	}
	if rel.Target != nil && rel.Target.SeasonSplit && title.EpisodeOrder.Source == core.MetadataTVDB {
		return false, "season_split"
	}
	season, episode := title.Season, title.Episode
	origSeason, origEpisode := season, episode
	absolute := playbackAbsoluteEpisode(title, season, episode)
	var targetReason string
	season, episode, targetReason = targetEpisodeNumbersReason(rel.Target, season, episode)
	if targetReason != "" {
		return false, targetReason
	}
	// Zero season denotes a special only when an episode number is known.
	// Partially hydrated titles still carry usable series/year identity.
	if season == 0 && episode > 0 {
		shows := append([]string{title.ShowTitle, title.ShowOriginalTitle}, title.ShowAlternativeTitles...)
		var siblings []string
		if rel.Target != nil {
			siblings = rel.Target.SpecialTitles
		}
		if !releaseparse.SpecialMatches(rel.Name, title.Title, siblings, shows) {
			return false, "special_title"
		}
	}
	info := effectiveReleaseInfo(rel)
	if episode > 0 && (len(info.Episodes) > 0 || len(info.AbsoluteEpisodes) > 0 || info.FullSeason || info.AirDate != "") {
		if info.FullSeason {
			if len(info.Seasons) > 0 {
				found := false
				for _, n := range info.Seasons {
					found = found || n == season
				}
				if !found && rel.Target != nil && rel.Target.CanonicalSeason == origSeason && rel.Target.CanonicalEpisode == origEpisode {
					for _, alias := range rel.Target.Aliases {
						for _, n := range info.Seasons {
							found = found || n == alias.Season
						}
					}
				}
				if !found {
					return false, "season_pack_season"
				}
			}
		} else {
			matched := releaseparse.EpisodeMatchesReleaseNumbering(info, season, episode, absolute, rel.Target != nil && rel.Target.Anime)
			if !matched && !releaseparse.AbsoluteConflict(info, absolute) && rel.Target != nil && rel.Target.CanonicalSeason == origSeason && rel.Target.CanonicalEpisode == origEpisode {
				for _, alias := range rel.Target.Aliases {
					if releaseparse.EpisodeMatches(info, alias.Season, alias.Episode) {
						matched = true
						break
					}
				}
			}
			if !matched && season > 0 && !releaseparse.AbsoluteConflict(info, absolute) && releaseparse.EpisodeMatchesAirDate(info, cmp.Or(title.EpisodeAirDate, title.Released)) {
				if len(info.Episodes) == 0 && len(info.AbsoluteEpisodes) == 0 {
					matched = true
				} else if season > 1 && absolute <= 0 && len(info.Seasons) == 0 && len(info.AbsoluteEpisodes) == 0 && len(info.Episodes) == 1 && info.Episodes[0] > episode {
					matched = true
				}
			}
			if !matched {
				if releaseparse.AbsoluteConflict(info, absolute) {
					return false, "absolute_conflict"
				}
				return false, "episode_numbers"
			}
		}
	}
	if rel.Target != nil && episode > 0 &&
		(rel.Target.Episode != episode || rel.Target.Season != season) {
		return false, "target_mismatch"
	}
	addonEpisode, lookupConflict := releaseparse.CompareTitleIDs(core.IDs{IMDB: rel.StremioEpisodeIMDb}, title.ShowIDs)
	if lookupConflict {
		return false, "lookup_id_conflict"
	}
	addonEpisode = addonEpisode && season > 0
	if (rel.OpensOnDemand() || addonEpisode) && season > 0 && !title.IsAnime() && addonEpisodeSeriesConflict(info.Title, title) {
		return false, "addon_series_conflict"
	}
	year := releaseparse.EpisodeSeriesYear(rel.Name, rel.Info.Year)
	// A dated TVDB release can identify itself with a series name and
	// broadcast date even when its filename omits an episode title.
	daily := title.EpisodeOrder.Source == core.MetadataTVDB && info.AirDate != "" &&
		len(info.Episodes) == 0 && len(info.AbsoluteEpisodes) == 0 && !info.FullSeason
	dailyMatch := daily && releaseparse.EpisodeMatchesAirDate(info, cmp.Or(title.EpisodeAirDate, title.Released)) &&
		(releaseparse.TitleMatchesAny(info, title.ShowTitle, title.ShowAlternativeTitles) ||
			releaseparse.TitleMatchesAny(info, title.ShowOriginalTitle, []string{title.ShowEnglishTitle}))
	if daily && !idMatch && !dailyMatch {
		return false, "daily_unmatched"
	}
	if !releaseparse.SeriesYearMatches(year, title.ShowYear) {
		return false, "series_year"
	}
	if (season != 0 || episode <= 0) && year == 0 && !idMatch && !dailyMatch && !addonEpisode && namesOtherEpisode(rel.Name, info, title) {
		return false, "year_episode_title"
	}
	// A torrent descriptor embeds the expected identity for file selection.
	// Older cached descriptors must be resolved again to acquire that target.
	if rel.Protocol != core.ProtocolTorrent || title.ShowYear <= 0 {
		return true, ""
	}
	if rel.Target != nil && rel.Target.ShowYear == title.ShowYear && rel.Target.EpisodeTitle == title.Title {
		return true, ""
	}
	return false, "torrent_only"
}

// namesOtherEpisode reports whether the release's episode subtitle positively
// matches the title of a different episode of the same season. Only that is
// grounds to reject: a subtitle that is the requested episode's own title
// (after normalisation, with its part marker ignored) names no other episode,
// and so does one the release itself covers. A subtitle that merely differs
// from the requested title, or that is unknown, is not a rejection.
func namesOtherEpisode(name string, info core.ReleaseInfo, title *core.Title) bool {
	if releaseparse.EpisodeTitleIsTitle(name, title.Title) {
		return false
	}
	for n, other := range title.SeasonEpisodeTitles {
		if n == title.Episode || other == "" || slices.Contains(info.Episodes, n) || slices.Contains(info.AbsoluteEpisodes, n) {
			continue
		}
		if releaseparse.EpisodeTitleIsTitle(name, other) {
			return true
		}
	}
	return false
}

// episodeIdentityCatalog is implemented by the catalogue: the local mirror's
// identity read for one show, season and episode. A nil names list asks for
// the season's titles only, with no namesake lookup.
type episodeIdentityCatalog interface {
	EpisodeIdentity(context.Context, core.RatingKey, int, int, []string) (core.EpisodeIdentity, error)
}

// withSeasonEpisodeTitles returns t carrying the other episode titles of its
// season for release identity. It is t itself when t is not a catalogue
// episode, when they are loaded already, or when the catalogue has no read.
func (m *Manager) withSeasonEpisodeTitles(ctx context.Context, t *core.Title) *core.Title {
	if t == nil || t.Type != core.TypeEpisode || t.ShowKey == 0 || t.Season <= 0 || t.Episode <= 0 || t.SeasonEpisodeTitles != nil {
		return t
	}
	cat, ok := m.deps.Catalog.(episodeIdentityCatalog)
	if !ok {
		return t
	}
	id, err := cat.EpisodeIdentity(ctx, t.ShowKey, t.Season, t.Episode, nil)
	if err != nil {
		m.log.Debug("season episode titles unavailable", "key", t.Key, "err", err)
		return t
	}
	cp := *t
	cp.SeasonEpisodeTitles = id.Episodes
	if cp.SeasonEpisodeTitles == nil {
		cp.SeasonEpisodeTitles = map[int]string{}
	}
	return &cp
}

// identityRejectLog keeps the release-identity WARN from repeating: the same
// rejected release, reason and episode logs once per window, and the next line
// logged for it counts the repeats it suppressed. It holds at most
// identityRejectMax keys; expired ones go first, then everything if still full.
type identityRejectLog struct {
	mu   sync.Mutex
	seen map[identityRejectKey]identityRejectEntry
}

type identityRejectKey struct {
	release, reason string
	season, episode int
}

type identityRejectEntry struct {
	at         time.Time
	suppressed int
}

const (
	identityRejectWindow = 10 * time.Minute
	identityRejectMax    = 1024
)

// allow reports whether the line for k is logged now, and how many repeats
// were suppressed since the last logged line for k.
func (l *identityRejectLog) allow(k identityRejectKey, now time.Time) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[identityRejectKey]identityRejectEntry{}
	}
	e, ok := l.seen[k]
	if ok && now.Sub(e.at) < identityRejectWindow {
		e.suppressed++
		l.seen[k] = e
		return false, 0
	}
	if !ok && len(l.seen) >= identityRejectMax {
		for key, old := range l.seen {
			if now.Sub(old.at) >= identityRejectWindow {
				delete(l.seen, key)
			}
		}
		if len(l.seen) >= identityRejectMax {
			clear(l.seen)
		}
	}
	l.seen[k] = identityRejectEntry{at: now}
	return true, e.suppressed
}

// effectiveReleaseInfo is the parse the identity clauses read: the resolver's
// own fields, or a fresh parse of the release name when those carry no episode.
func effectiveReleaseInfo(rel core.Release) core.ReleaseInfo {
	info := rel.Info
	if len(info.Episodes) == 0 && !info.FullSeason && info.AirDate == "" {
		info = releaseparse.Parse(rel.Name)
	}
	return info
}

// noteReleaseIdentityRejected explains a rejection openGeneration already
// made: one WARN line with the clause's reason and, when telemetry is on, the
// reason on the open span. It changes no verdict.
func (m *Manager) noteReleaseIdentityRejected(span trace.Span, s *session, rel core.Release, nzb []byte, reason string) {
	if telemetry.Enabled() {
		span.SetAttributes(attribute.String("playback.release_identity_reason", reason))
	}
	title := s.title
	logged, suppressed := m.identityRejects.allow(identityRejectKey{release: rel.Name, reason: reason, season: title.Season, episode: title.Episode}, m.now())
	if !logged {
		return
	}
	info := effectiveReleaseInfo(rel)
	pinned := false
	if pins, ok := m.deps.Resolver.(interface {
		PinnedReleaseID(core.ResolveRequest) string
	}); ok {
		pinned = pins.PinnedReleaseID(core.ResolveRequest{Title: title, Client: s.caps, User: &s.user, Prefer: s.prefer}) != ""
	}
	args := []any{
		"reason", reason,
		"release", rel.Name,
		"pinned", pinned,
		"payload", bytes.HasPrefix(nzb, []byte(debridPayloadPrefix)),
		"kind", title.Type,
		"season", title.Season,
		"episode", title.Episode,
		"show_year", title.ShowYear,
		"episode_title", clipIdentityLog(title.Title, 60),
		"rel_seasons", info.Seasons,
		"rel_episodes", info.Episodes,
		"rel_year", releaseparse.EpisodeSeriesYear(rel.Name, rel.Info.Year),
		"rel_full_season", info.FullSeason,
	}
	if suppressed > 0 {
		args = append(args, "suppressed", suppressed)
	}
	m.log.Warn("playback: release identity rejected", args...)
}

func clipIdentityLog(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func addonEpisodeSeriesConflict(name string, title *core.Title) bool {
	aliases := append([]string{title.ShowOriginalTitle, title.ShowEnglishTitle}, title.ShowAlternativeTitles...)
	return releaseparse.SeriesTitleConflicts(name, title.ShowTitle, title.Countries, aliases)
}

// rememberedReleaseMatchesTitle delegates to current resolver identity rules
// when supported, including its owner-pin exemption.
func (m *Manager) rememberedReleaseMatchesTitle(ctx context.Context, rel core.Release, title *core.Title) bool {
	if checker, ok := m.deps.Resolver.(interface {
		RememberedReleaseAllowed(context.Context, *core.Title, core.Release) bool
	}); ok {
		return checker.RememberedReleaseAllowed(ctx, title, rel)
	}
	return releaseMatchesTitle(rel, title)
}

// Use the same known absolute number as the resolver, including season one's
// natural count. Unknown later-season counts provide no fallback evidence.
func playbackAbsoluteEpisode(title *core.Title, season, episode int) int {
	if title.AbsoluteEpisode > 0 {
		return title.AbsoluteEpisode
	}
	if season == 1 {
		return episode
	}
	return 0
}

// An owner pin is checked at use time so warm entries, persisted resume picks
// and old alternates cannot bypass a pin installed after they were created.
func (m *Manager) ownerPinAllows(s *session, releaseID string) bool {
	return m.ownerPinAllowsRequest(core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user, Prefer: s.prefer}, releaseID)
}

func (m *Manager) ownerPinAllowsRequest(req core.ResolveRequest, releaseID string) bool {
	if pins, ok := m.deps.Resolver.(interface {
		PinnedReleaseID(core.ResolveRequest) string
	}); ok {
		id := pins.PinnedReleaseID(req)
		return id == "" || id == releaseID
	}
	return true
}

// preferredRelease is the owner's preferred release (a pin with fallback)
// that applies to this session, and whether it may be tried now. Unlike a
// strict pin it never forbids another release; it only orders the first try.
func (m *Manager) preferredRelease(s *session) (string, bool) {
	if s == nil {
		return "", false
	}
	return m.preferredReleaseRequest(core.ResolveRequest{Title: s.title, Client: s.caps, User: &s.user, Prefer: s.preferenceSelector()})
}

func (m *Manager) preferredReleaseRequest(req core.ResolveRequest) (string, bool) {
	if pins, ok := m.deps.Resolver.(interface {
		PreferredRelease(core.ResolveRequest) (string, bool)
	}); ok && req.Title != nil {
		return pins.PreferredRelease(req)
	}
	return "", false
}

// notePreferredOpenFailure reports to the resolver that releaseID, the
// preferred release (preferred) that this Play's resolution selected, failed
// to open, so the pin no longer reads as playing. A cancelled open, a closing
// session, an exact pick, an offline download, a provisional probe outcome,
// a detail-page probe and a background analysis report nothing. A failure markBad handled already shows on the pin
// through the blocklist. A rejection for this title, or content that is not
// this title, is a rejection; anything else is unavailable.
func (m *Manager) notePreferredOpenFailure(ctx context.Context, s *session, preferred, releaseID string, err error) {
	if preferred == "" || releaseID != preferred || s.exact || s.offlineOriginal != nil || ctx.Err() != nil || m.ctx.Err() != nil ||
		core.IndexerPurpose(ctx) == core.IndexerPurposeDetail || core.IsBackgroundAnalysis(ctx) ||
		errors.Is(err, context.Canceled) || errors.Is(err, errRuntimeMismatchDeferred) || errors.Is(err, frontend.ErrTrackSourceUnavailable) {
		return
	}
	rejected := errors.Is(err, core.ErrWrongContent)
	if permanentSourceFailure(err) {
		if !errors.Is(err, core.ErrReleaseRejected) || m.releaseBlockedLocally(releaseID) {
			return
		}
		rejected = true
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if id, _ := m.preferredRelease(s); !closed && id == releaseID {
		reason := OwnerError(err)
		m.log.Info("preferred pin failed to open", "session", s.id, "release", releaseID, "reason", reason)
		m.recordTimeline(s, TimelineEvent{Kind: "source_selection", Level: "warn", Message: "Preferred pin could not open", Detail: reason})
	}
	if pins, ok := m.deps.Resolver.(interface {
		NotePreferredOpenFailure(context.Context, core.ResolveRequest, string, string, bool)
	}); ok && !closed {
		pins.NotePreferredOpenFailure(ctx, core.ResolveRequest{Title: s.title, Client: s.caps}, releaseID, OwnerError(err), rejected)
	}
}

// preferenceSelector is the selector the owner's preference is looked up with:
// an Auto start that opened its release by id (bound as Auto) is still Auto,
// not an explicit pick of that release.
func (s *session) preferenceSelector() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.binding == core.SourceBindingAuto {
		return ""
	}
	return s.prefer
}

// notePreferenceLocked records the session's preference and, when the
// session plays another release, that it fell back from it for good.
// Callers hold s.mu.
func (s *session) notePreferenceLocked(pref, playing string) {
	if s.preference != pref {
		s.preference, s.preferenceFailed = pref, false
	}
	if s.preference != "" && playing != "" && playing != s.preference {
		s.preferenceFailed = true
		if !slices.Contains(s.tried, s.preference) {
			s.tried = append(s.tried, s.preference)
		}
	}
}

// untriedPreference is the eligible preferred release this session has not
// tried yet, or "". While it is set, warm and remembered sources and cached
// alternates give way so a Resolve tries the preference first. A preference
// the session tried, or fell back from, stays tried for the whole session.
func (m *Manager) untriedPreference(s *session, tried []string) string {
	id, eligible := m.preferredRelease(s)
	if id == "" || !eligible || slices.Contains(tried, id) {
		return ""
	}
	s.mu.Lock()
	done := slices.Contains(s.tried, id) || (s.preferenceFailed && s.preference == id)
	s.mu.Unlock()
	if done {
		return ""
	}
	return id
}

// preferenceGate orders stored sources around the preferred release: while it
// is untried only it may be used, and while it is inside its failure window it
// is not reused from warm, resume or cached alternates.
type preferenceGate struct{ untried, failed string }

func (g preferenceGate) blocks(releaseID string) bool {
	return (g.untried != "" && releaseID != g.untried) || (g.failed != "" && releaseID == g.failed)
}

func (m *Manager) preferenceGate(s *session, tried []string) preferenceGate {
	if id, eligible := m.preferredRelease(s); id != "" && !eligible {
		return preferenceGate{failed: id}
	}
	return preferenceGate{untried: m.untriedPreference(s, tried)}
}

// preferenceAllows reports whether releaseID may be used without first
// trying an eligible, untried preferred release, and is not a preference
// inside its failure window.
func (m *Manager) preferenceAllows(s *session, releaseID string, tried []string) bool {
	return !m.preferenceGate(s, tried).blocks(releaseID)
}

// ownerChoiceCovers reports whether releaseID plays under an owner pin's
// exemptions: any release while a strict pin applies (nothing else can open),
// or the preferred release itself when it is the one being used.
func (m *Manager) ownerChoiceCovers(s *session, releaseID string) bool {
	if !m.ownerPinAllows(s, "") {
		return true
	}
	id, _ := m.preferredRelease(s)
	return id != "" && id == releaseID
}

// Alternate file numbers are valid only for the canonical episode the resolver
// explicitly attached them to. Plain targets retain the existing checks.
// targetEpisodeNumbersReason maps the requested numbers through the release
// target. The reason is "" when they are usable, else a stable code.
func targetEpisodeNumbersReason(target *core.ReleaseTarget, season, episode int) (int, int, string) {
	if target != nil && target.SeasonSplit &&
		(target.CanonicalSeason != 1 || target.CanonicalEpisode <= 1 || target.Season <= 1) {
		return season, episode, "season_split_numbering"
	}
	if target == nil || target.CanonicalEpisode <= 0 {
		return season, episode, ""
	}
	if target.CanonicalSeason != season || target.CanonicalEpisode != episode || target.Episode <= 0 {
		return season, episode, "canonical_mismatch"
	}
	return target.Season, target.Episode, ""
}
