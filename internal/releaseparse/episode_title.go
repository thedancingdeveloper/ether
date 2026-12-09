package releaseparse

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

var reMiniseriesPart = regexp.MustCompile(`(?i)\b(?:Part|Pt)\s*(0?[1-9]|[12]\d|I|II|III|IV|V|VI|VII|VIII|IX|X|One|Two|Three|Four|Five|Six|Seven|Eight|Nine|Ten)\b`)

var partNumbers = map[string]int{
	"i": 1, "ii": 2, "iii": 3, "iv": 4, "v": 5,
	"vi": 6, "vii": 7, "viii": 8, "ix": 9, "x": 10,
	"one": 1, "two": 2, "three": 3, "four": 4, "five": 5,
	"six": 6, "seven": 7, "eight": 8, "nine": 9, "ten": 10,
}

// MiniseriesPart extracts the series title and 1-based part number from a
// miniseries release named "Show.Name.Part.3.Episode.Title.1080p.BluRay" or
// "Show.Name.1990.Pt.01.720p". It is used only when resolving a Season 1
// episode so movie titles ("Dune Part Two") are unaffected.
func MiniseriesPart(name string) (seriesTitle string, part int, ok bool) {
	spaced := spacify(name)
	loc := reMiniseriesPart.FindStringSubmatchIndex(spaced)
	if loc == nil || loc[0] == 0 {
		return "", 0, false
	}
	tok := strings.ToLower(strings.TrimSpace(spaced[loc[2]:loc[3]]))
	if n, err := strconv.Atoi(tok); err == nil && n > 0 {
		part = n
	} else if n, found := partNumbers[tok]; found {
		part = n
	}
	if part <= 0 {
		return "", 0, false
	}
	prefix := strings.Trim(spaced[:loc[0]], " -")
	// Strip a trailing series premiere year from the prefix ("It 1990 Part 1").
	if y, yAt := parseYearAt(prefix); y > 0 && yAt > 0 {
		prefix = strings.Trim(prefix[:yAt], " -")
	}
	if prefix == "" {
		return "", 0, false
	}
	return prefix, part, true
}

func isGenericEpisodeLabel(word string) bool {
	switch word {
	case "episode", "episodio", "capitulo", "capítulo", "серия", "эпизод", "folge", "épisode":
		return true
	}
	return false
}

// EpisodeTitleMatches rejects an explicitly different episode title between
// SxxExx and the technical metadata. Unnamed scene releases remain eligible.
// A title is only extracted when a recognized metadata boundary follows it.
func EpisodeTitleMatches(name, want string) bool {
	return episodeTitleMatches(name, want, false)
}

// EpisodeTitleEvidence reports a positively matching episode subtitle. Unlike
// EpisodeTitleMatches, missing or generic subtitles carry no evidence.
func EpisodeTitleEvidence(name, want string) bool {
	return episodeTitleMatches(name, want, true)
}

func episodeTitleMatches(name, want string, requireEvidence bool) bool {
	match, _ := extractEpisodeTitleMatcher(name, requireEvidence)
	return match(want)
}

func extractEpisodeTitleMatcher(name string, requireEvidence bool) (func(string) bool, bool) {
	if absolute, start, end := seasonAbsoluteAnnotation(name); absolute > 0 {
		name = name[:start] + " " + name[end:]
	}
	normName := normalizeSpanishCapRange(name)
	spacedRaw := spacify(normName)
	if ad, ok := parseAirDate(normName, spacedRaw); ok {
		normName = normName[:ad.stemStart] + " " + normName[ad.stemEnd:]
	}
	spaced := spacify(normName)
	usedMiniseriesPart := false
	loc := reSE.FindStringIndex(spaced)
	if loc == nil {
		loc = reSeasonAndEp.FindStringIndex(spaced)
	}
	if loc == nil {
		loc = reXEpisode.FindStringIndex(spaced)
	}
	if loc == nil {
		loc = reBareEpisode.FindStringIndex(spaced)
	}
	if loc == nil {
		loc = reKoreanEpisode.FindStringIndex(spaced)
	}
	if loc == nil {
		loc = spanishEpisodeIndexWithRaw(name, spaced)
	}
	if loc == nil {
		if loc = reMiniseriesPart.FindStringIndex(spaced); loc != nil {
			usedMiniseriesPart = true
		}
	}
	if loc == nil {
		return func(string) bool { return !requireEvidence }, false
	}
	words, _, boundary := episodeTail(spaced, loc)
	if len(words) == 0 || (!boundary && !requireEvidence) {
		return func(string) bool { return !requireEvidence }, false
	}
	got := normalizeEpisodeTitle(strings.Join(words, " "))
	multi := multiEpisodeName(spaced)
	if requireEvidence {
		got = joinEpisodePossessives(got)
	}
	return func(want string) bool {
		if strings.TrimSpace(want) == "" {
			return !requireEvidence
		}
		generic := strings.Fields(strings.ToLower(want))
		if len(generic) == 2 && isGenericEpisodeLabel(generic[0]) {
			if _, err := strconv.Atoi(generic[1]); err == nil {
				return !requireEvidence
			}
		}
		expected := normalizeEpisodeTitle(want)
		// A hyphenated catalogue word ("Expo-tations") is sometimes written
		// joined in a release name ("Expotations"); keep that form as an
		// alternative spelling of the same title.
		expectedJoined := ""
		if strings.Contains(want, "-") {
			expectedJoined = normalizeEpisodeTitle(strings.ReplaceAll(want, "-", ""))
		}
		if requireEvidence {
			expected = joinEpisodePossessives(expected)
			if expectedJoined != "" {
				expectedJoined = joinEpisodePossessives(expectedJoined)
			}
		}
		if got == "" || got == "the" || got == "a" || got == "an" {
			return !requireEvidence
		}
		// Russian and P2P releases frequently place the season/air year right
		// after SxxExx ("Doktor.Krasnov.S01.E01.2023.WEB-DLRip", "s02.E01.(2025).WEBRip").
		// When the wanted episode title is not itself a year, that bare year is
		// release metadata rather than a conflicting episode title.
		if len(words) == 1 && reYear.MatchString(got) && !reYear.MatchString(expected) {
			return !requireEvidence
		}
		if usedMiniseriesPart {
			// When "Part N" was the episode marker itself ("Band.of.Brothers.Part.1.Currahee"),
			// a catalogue episode titled "Part 1" / "Part One" (normalized to "1") or
			// "Part 1: Currahee" (normalized to "1 currahee") matches the subtitle tail.
			if _, err := strconv.Atoi(expected); err == nil {
				return !requireEvidence
			}
			if strings.HasSuffix(expected, " "+got) {
				return true
			}
		}
		if equivalentEpisodeTitles(got, expected) || (expectedJoined != "" && got == expectedJoined) || (!requireEvidence && strings.HasPrefix(expected, got+" ")) {
			return true
		}
		if !requireEvidence && episodeTitleNear(got, expected) {
			return true
		}
		// A combined release ("S01E01-E02.First.Title.Second.Title") carries
		// every covered episode's title in the tail, so the wanted title
		// appears there as one whole phrase among the others.
		if !multi {
			return false
		}
		return strings.Contains(" "+got+" ", " "+expected+" ") ||
			(expectedJoined != "" && strings.Contains(" "+got+" ", " "+expectedJoined+" "))
	}, got != "" && got != "the" && got != "a" && got != "an"
}

// splitEpisodeTail divides what follows an episode marker into subtitle words
// and the release metadata from the first technical word on. boundary reports
// that such a word was found.
func splitEpisodeTail(tailWords []string) (words, rest []string, boundary bool) {
	for i, w := range tailWords {
		u := strings.ToUpper(strings.Trim(w, "-"))
		base := strings.SplitN(u, "-", 2)[0]
		technical := false
		for _, kw := range boundaryKeywords {
			if u == kw || base == kw {
				technical = true
				break
			}
		}
		for _, l := range languages {
			if u == l.token {
				technical = true
				break
			}
		}
		if shortLanguageName(u) != "" && reAudioAfterLanguage.MatchString(" "+strings.Join(tailWords[i+1:], " ")) {
			technical = true
		}
		switch u {
		case "AAC", "AC3", "EAC3", "DDP", "DDP5", "DTS", "TRUEHD", "MP3", "FLAC", "OPUS",
			"READNFO", "UNCENSORED", "EXTENDED", "WS", "FS", "NTSC", "PAL",
			// Release tags that can precede the resolution; they are not
			// episode title words ("Show.S01E01.DV.2160p.WEB").
			"DV", "DOVI", "HDR10PLUS", "SDR", "HYBRID", "RERIP", "REAL", "10BIT", "DUAL", "DL",
			"SUBT", "SUBTITULADO", "VOSE", "VOS",
			"UNCUT", "REMASTERED", "IMAX",
			"BW", "FINAL", "REPACK2", "REPACK3", "PROPER2",
			"ALL4", "IP", "ITVX", "MY5", "NORDIC", "DSNP", "AMZN", "ATVP", "NF", "HMAX", "MAX",
			"PCOK", "HULU", "STAN", "CRAV", "APTV", "APTV+", "CR", "PMTP", "PPLUS", "SHO", "RKTN", "VIKI",
			// French subtitle and documentary tags that follow SxxEyy.
			"VOSTFR", "DOCU":
			technical = true
		}
		if technical {
			return words, tailWords[i:], true
		}
		words = append(words, w)
	}
	return words, nil, false
}

func episodeTail(spaced string, marker []int) (words, rest []string, boundary bool) {
	tail := strings.Fields(strings.Trim(spaced[marker[1]:], " -"))
	prefix := strings.Trim(spaced[:marker[0]], " -")
	if _, at := parseYearAt(prefix); at > 0 {
		prefix = strings.Trim(prefix[:at], " -")
	}
	if show := strings.Fields(prefix); len(show) > 0 && len(show) <= len(tail) &&
		NormalizeTitle(prefix) == NormalizeTitle(strings.Join(tail[:len(show)], " ")) {
		tail = tail[len(show):]
	} else if n := seriesRepeatLength(tail, show); n > 0 {
		tail = tail[n:]
	}
	words, rest, boundary = splitEpisodeTail(tail)
	if len(words) > 1 && slices.IndexFunc(words, func(word string) bool {
		return strings.Trim(word, "0123456789") != ""
	}) < 0 {
		return nil, tail, boundary
	}
	return words, rest, boundary
}

// seriesRepeatLength returns how many leading tail words repeat the series
// name when the repeat drops the series' "and" or "&" ("Georgie.and.Mandys.
// First.Marriage.S02E13.Georgie..Mandys.First.Marriage.A.Big.Birthday"). It
// returns 0 unless the tail starts with every word of the series name.
func seriesRepeatLength(tail, show []string) int {
	want := seriesKeyWords(show)
	if len(want) == 0 {
		return 0
	}
	j := 0
	for i, w := range tail {
		k := NormalizeTitle(w)
		if k == "" || k == "and" {
			continue
		}
		if k != want[j] {
			return 0
		}
		if j++; j == len(want) {
			return i + 1
		}
	}
	return 0
}

func seriesKeyWords(show []string) []string {
	var out []string
	for _, w := range show {
		if k := NormalizeTitle(w); k != "" && k != "and" {
			out = append(out, k)
		}
	}
	return out
}

// episodeTitleNear accepts a subtitle that differs slightly from the
// catalogue title: one word sequence is a prefix of the other covering at
// least three quarters of the longer, or at least three quarters of a longer
// title of four words or more is shared. It is never evidence.
func episodeTitleNear(got, want string) bool {
	g := strings.Fields(joinEpisodePossessives(got))
	w := strings.Fields(joinEpisodePossessives(want))
	if len(g) == 0 || len(w) == 0 ||
		!slices.Equal(episodeTitleDigits.FindAllString(got, -1), episodeTitleDigits.FindAllString(want, -1)) {
		return false
	}
	short, long := g, w
	if len(short) > len(long) {
		short, long = long, short
	}
	if len(short)*4 >= len(long)*3 && slices.Equal(short, long[:len(short)]) {
		return true
	}
	if len(long) < 4 {
		return false
	}
	counts := make(map[string]int, len(w))
	for _, word := range w {
		counts[word]++
	}
	shared := 0
	for _, word := range g {
		if counts[word] > 0 {
			counts[word]--
			shared++
		}
	}
	return shared*4 >= len(long)*3
}

var episodeTitleDigits = regexp.MustCompile(`[0-9]+`)

func equivalentEpisodeTitles(a, b string) bool {
	if a == b {
		return true
	}
	left, right := []rune(a), []rune(b)
	// Keep the threshold conservative and preserve numbers such as part numbers.
	if min(len(left), len(right)) < 12 || !slices.Equal(episodeTitleDigits.FindAllString(a, -1), episodeTitleDigits.FindAllString(b, -1)) {
		return false
	}
	if len(left) > len(right) {
		left, right = right, left
	}
	// One insertion, deletion or substitution per comparison. Short titles
	// and different numbered parts need an exact match.
	if len(right)-len(left) > 1 {
		return false
	}
	for i, r := range left {
		if r != right[i] {
			if len(left) == len(right) {
				return slices.Equal(left[i+1:], right[i+1:])
			}
			return slices.Equal(left[i:], right[i+1:])
		}
	}
	return true
}

// ExactNumberedEpisode identifies single SxxEyy names with the requested numbers.
func ExactNumberedEpisode(name string, info core.ReleaseInfo, season, episode int) bool {
	return season > 0 && episode > 0 && !info.FullSeason && len(info.Seasons) == 1 &&
		len(info.Episodes) == 1 && info.Seasons[0] == season && info.Episodes[0] == episode &&
		reSE.MatchString(spacify(name))
}

var (
	episodeTitleSeparators = strings.NewReplacer(" / ", "\n", " + ", "\n", "; ", "\n")
	episodeTitlePartSuffix = regexp.MustCompile(`(?i)\s+(?:\([0-9]+\)|(?:part\s+|pt\.?\s*)[0-9]+)$`)
)

// A catalogue can split numbered parts or combine segments under one title.
// Keep the full title as evidence and also recognize a named segment or
// a title whose release omits the catalogue's part suffix.
func matchesCatalogEpisodeTitle(title string, matches func(string) bool) bool {
	matchesPart := func(part string) bool {
		if matches(part) {
			return true
		}
		part = strings.TrimSpace(part)
		suffix := episodeTitlePartSuffix.FindStringIndex(part)
		return suffix != nil && matches(part[:suffix[0]])
	}
	if matchesPart(title) {
		return true
	}
	for segment := range strings.SplitSeq(episodeTitleSeparators.Replace(title), "\n") {
		if segment != title && matchesPart(segment) {
			return true
		}
	}
	return false
}

// EpisodeSubtitleConflict requires a known title of another episode. Titles
// shared with the requested episode do not distinguish the two.
func EpisodeSubtitleConflict(name string, title *core.Title, loadTitles func() map[core.RatingKey][]string) bool {
	if title == nil || title.Key == 0 {
		return false
	}
	matchSubtitle, hasSubtitle := extractEpisodeTitleMatcher(name, true)
	matches := func(storedTitle string) bool {
		return matchesCatalogEpisodeTitle(storedTitle, matchSubtitle)
	}
	if !hasSubtitle || matches(title.Title) || matches(title.OriginalTitle) || matches(title.EnglishTitle) ||
		slices.ContainsFunc(title.AlternativeTitles, matches) {
		return false
	}
	stored := loadTitles()
	if slices.ContainsFunc(stored[title.Key], matches) {
		return false
	}
	for key, titles := range stored {
		if key != title.Key && slices.ContainsFunc(titles, matches) {
			return true
		}
	}
	return false
}

var reChecksumTag = regexp.MustCompile(`[\[(][0-9A-Fa-f]{8}[\])]`)

// EpisodeNameParts divides an "SxxEyy" release name around its episode marker.
// style is the name without the marker and the episode subtitle, so episodes
// published alike share it; subtitle is the episode title the name appears to
// carry, "" when none.
func EpisodeNameParts(name string) (style, subtitle string, ok bool) {
	spaced := spacify(reChecksumTag.ReplaceAllString(name, " "))
	loc := reSE.FindStringIndex(spaced)
	if loc == nil {
		return "", "", false
	}
	words, rest, _ := episodeTail(spaced, loc)
	style = strings.Join(strings.Fields(spaced[:loc[0]]+" # "+strings.Join(rest, " ")), " ")
	return strings.ToLower(style), strings.Join(words, " "), true
}

// multiEpisodeName reports whether the spaced name's episode marker covers
// more than one episode (a chained "S01E01E02", a range "S01E01-E02", or
// the NxM equivalents).
func multiEpisodeName(spaced string) bool {
	if _, episodes, _, ok := parseSEEpisode(spaced); ok {
		return len(episodes) > 1
	}
	if _, episodes, _, _, ok := parseXEpisode(spaced); ok {
		return len(episodes) > 1
	}
	return false
}

// Catalogue and scene names express multipart suffixes differently:
// "Stone and Sky (2)", "Stone and Sky Part 2" and "Stone and Sky Pt02".
// Normalize the suffix without dropping its number, so different parts
// remain different episodes. Ordinary uses of the word "part" are kept.
func normalizeEpisodeTitle(title string) string {
	words := collapseEpisodeContractions(canonicalTokens(NormalizeTitle(title)))
	if len(words) == 0 {
		return ""
	}
	last := len(words) - 1
	if n, err := strconv.Atoi(words[last]); err == nil && n > 0 {
		words[last] = strconv.Itoa(n)
		if last > 0 && (words[last-1] == "part" || words[last-1] == "pt") {
			words = append(words[:last-1], words[last])
		}
	} else {
		for _, prefix := range []string{"part", "pt"} {
			if suffix, ok := strings.CutPrefix(words[last], prefix); ok {
				if n, err := strconv.Atoi(suffix); err == nil && n > 0 {
					words[last] = strconv.Itoa(n)
					break
				}
			}
		}
	}
	return strings.Join(words, " ")
}

// EpisodeSeriesYear reads only the series portion of a TV name. A year in
// an episode title or after a season/episode/air-date boundary must not be
// mistaken for the show's premiere year.
func EpisodeSeriesYear(name string, parsedYear int) int {
	normName := normalizeSpanishCapRange(name)
	spaced := spacify(normName)
	cut := -1
	consider := func(loc []int) {
		if loc != nil && loc[0] >= 0 && (cut < 0 || loc[0] < cut) {
			cut = loc[0]
		}
	}
	if ad, ok := parseAirDate(normName, spaced); ok {
		consider([]int{ad.spacedStart, ad.spacedEnd})
	}
	consider(reSE.FindStringIndex(spaced))
	consider(reSeasonAndEp.FindStringIndex(spaced))
	consider(reSeasonCourDashEp.FindStringIndex(spaced))
	consider(reSeasonDashEp.FindStringIndex(spaced))
	consider(reSeasonShortDashEp.FindStringIndex(spaced))
	consider(reOrdinalSeasonEp.FindStringIndex(spaced))
	consider(reXEpisode.FindStringIndex(spaced))
	consider(reBareEpisode.FindStringIndex(spaced))
	consider(reKoreanSeason.FindStringIndex(spaced))
	consider(reKoreanEpisode.FindStringIndex(spaced))
	consider(spanishEpisodeIndexWithRaw(name, spaced))
	consider(reSeasonOnly.FindStringIndex(spaced))
	consider(reSeasonWord.FindStringIndex(spaced))
	consider(reOrdinalSeasonWord.FindStringIndex(spaced))
	consider(reMiniseriesPart.FindStringIndex(spaced))
	consider(reRussianSeason.FindStringIndex(spaced))
	consider(reRussianSeasonSuffix.FindStringIndex(spaced))
	consider(reRussianEpisode.FindStringIndex(spaced))
	consider(reRussianEpisodeSuffix.FindStringIndex(spaced))
	if cut < 0 {
		return parsedYear
	}
	info := core.ReleaseInfo{}
	return parseYear(spaced[:cut], &info)
}

// Scene separators can split apostrophes ("I.ll"), while catalogue titles
// retain them ("I'll"). Normalize only familiar contraction pairs; do not
// merge arbitrary words or relax episode-title identity to token overlap.
func collapseEpisodeContractions(words []string) []string {
	out := make([]string, 0, len(words))
	for i := 0; i < len(words); i++ {
		if i+1 < len(words) {
			suffixes := ""
			switch words[i] {
			case "i":
				suffixes = "m ll d ve"
			case "you", "we", "they":
				suffixes = "re ll d ve"
			case "he", "she", "it", "that", "there", "what", "who", "how":
				suffixes = "s ll d"
			case "don", "doesn", "didn", "can", "won", "wouldn", "shouldn", "couldn", "isn", "aren", "wasn", "weren", "hasn", "haven", "hadn":
				suffixes = "t"
			case "let":
				suffixes = "s"
			}
			if suffixes != "" && strings.Contains(" "+suffixes+" ", " "+words[i+1]+" ") {
				out = append(out, words[i]+words[i+1])
				i++
				continue
			}
		}
		out = append(out, words[i])
	}
	return out
}

// Scene separators sometimes replace the apostrophe in a possessive:
// "Samantha s" and "Samanthas" carry the same subtitle evidence.
func joinEpisodePossessives(title string) string {
	words := strings.Fields(title)
	out := make([]string, 0, len(words))
	for _, word := range words {
		if word == "s" && len(out) > 0 {
			out[len(out)-1] += "s"
		} else {
			out = append(out, word)
		}
	}
	return strings.Join(out, " ")
}
