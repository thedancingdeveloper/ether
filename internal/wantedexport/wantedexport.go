// Package wantedexport answers the read-only wanted export: the titles an
// external download feeder should keep, read from Ether's own libraries,
// owner playback pins and cached TMDB catalogue. Every read is a local SQL
// query or an in-memory list; it never searches an indexer, contacts a
// metadata provider or starts background work.
package wantedexport

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Tiers and modes of an exported item.
const (
	TierOwned    = "owned"
	TierCurated  = "curated"
	TierDiscover = "discover"

	ModeAll          = "all"
	ModeLatestSeason = "latest_season"

	KindMovie  = "movie"
	KindSeries = "series"
)

// MaxLimit is the largest page the export serves.
const MaxLimit = 1000

// ErrBadCursor reports a cursor this export did not issue.
var ErrBadCursor = errors.New("wantedexport: invalid cursor")

// Item is one exported want.
type Item struct {
	Kind           string   `json:"kind"`
	TMDBID         int64    `json:"tmdb_id"`
	TVDBID         int64    `json:"tvdb_id"`
	IMDBID         string   `json:"imdb_id"`
	Title          string   `json:"title"`
	Year           int      `json:"year"`
	Libraries      []string `json:"libraries"`
	LibrarySources []string `json:"library_sources"`
	Pinned         bool     `json:"pinned"`
	Tier           string   `json:"tier"`
	Mode           string   `json:"mode"`
	Rank           int      `json:"rank"`

	key        core.RatingKey
	popularity float64
}

// Episode is one cached episode of a series.
type Episode struct {
	Season  int    `json:"season"`
	Episode int    `json:"episode"`
	AirDate string `json:"air_date"`
	Title   string `json:"title"`
}

// Series is a series' cached episode list.
type Series struct {
	TVDBID   int64     `json:"tvdb_id"`
	TMDBID   int64     `json:"tmdb_id"`
	Title    string    `json:"title"`
	Episodes []Episode `json:"episodes"`
}

// Service reads the export from the shared Ether database.
type Service struct {
	DB *sql.DB
	// Libraries lists the owner's libraries.
	Libraries func(context.Context) ([]core.Library, error)
	// Pins lists the title keys (movies or episodes) the owner pinned for
	// playback. Nil means no pins.
	Pins func() []core.RatingKey
}

// Excluded reports whether a library, plugin or source name belongs to the
// feeder's own list plugin. Exporting those titles would feed the feeder's
// output back to it as wants.
func Excluded(name string) bool {
	n := strings.ToLower(name)
	return strings.Contains(n, "nzbvault-lists") || strings.HasPrefix(n, "nzbvault-") ||
		strings.Contains(n, ":nzbvault-")
}

func libraryExcluded(lib core.Library) bool {
	return Excluded(lib.Key) || Excluded(lib.Name) || Excluded(lib.PluginID)
}

// sourceTier says which tier a catalogue source's members get, or "" when
// the source is not exported: the whole TMDB catalogue (source=catalogue
// serves it), Radarr/Sonarr (polled directly) and the feeder's own lists.
func sourceTier(id string) string {
	switch {
	case id == "" || id == "tmdb-movies" || id == "tmdb-tv" || id == "tvdb" || id == string(core.MetadataManual):
		return ""
	case core.IsArrCatalogueSource(id), Excluded(id):
		return ""
	}
	return TierCurated
}

func mediaType(media string) core.MediaType {
	switch media {
	case "movie":
		return core.TypeMovie
	case "tv":
		return core.TypeShow
	}
	return ""
}

type member struct {
	tier    string
	libName string
	source  string
	pinned  bool
}

// LibraryItems exports owner pins and collection libraries (owned) and
// plugin and list libraries (curated), filtered to media ("movie", "tv" or
// "" for both). Items are ranked owned first, then by popularity.
func (s *Service) LibraryItems(ctx context.Context, media string) ([]Item, error) {
	members := map[core.RatingKey][]member{}
	if s.Pins != nil {
		if pins := s.Pins(); len(pins) > 0 {
			shows, err := s.showsOf(ctx, pins)
			if err != nil {
				return nil, err
			}
			for _, k := range pins {
				if sk, ok := shows[k]; ok {
					k = sk
				}
				members[k] = append(members[k], member{tier: TierOwned, source: "pin", pinned: true})
			}
		}
	}
	var libs []core.Library
	if s.Libraries != nil {
		var err error
		if libs, err = s.Libraries(ctx); err != nil {
			return nil, err
		}
	}
	for _, lib := range libs {
		if libraryExcluded(lib) || lib.Source == core.LibraryBuiltin || lib.ArrBacked() {
			continue
		}
		if lib.Source == core.LibraryCollection {
			if lib.CollectionID <= 0 {
				continue
			}
			keys, err := s.keys(ctx, `SELECT DISTINCT key FROM collections_members WHERE spec_id=? AND shared=1`, lib.CollectionID)
			if err != nil {
				return nil, err
			}
			src := "collection:" + strconv.FormatInt(lib.CollectionID, 10)
			for _, k := range keys {
				members[k] = append(members[k], member{tier: TierOwned, libName: lib.Name, source: src})
			}
			continue
		}
		if lib.Source != core.LibraryPlugin && lib.Source != core.LibraryCatalog {
			continue
		}
		sources := lib.Sources
		if lib.Source == core.LibraryPlugin && len(sources) == 0 {
			sources = []string{"plugin:" + lib.PluginID + ":" + lib.KindKey}
		}
		for _, src := range sources {
			tier := sourceTier(src)
			if tier == "" {
				continue
			}
			keys, err := s.keys(ctx, `SELECT key FROM libraries_catalogue_members WHERE source_id=?`, core.CatalogueSourceStorageKey(src))
			if err != nil {
				return nil, err
			}
			for _, k := range keys {
				members[k] = append(members[k], member{tier: tier, libName: lib.Name, source: src})
			}
		}
	}
	if len(members) == 0 {
		return []Item{}, nil
	}
	keys := make([]core.RatingKey, 0, len(members))
	for k := range members {
		keys = append(keys, k)
	}
	titles, err := s.titles(ctx, keys)
	if err != nil {
		return nil, err
	}
	want := mediaType(media)
	out := make([]Item, 0, len(titles))
	for k, ms := range members {
		it, ok := titles[k]
		if !ok || (want != "" && kindType(it.Kind) != want) {
			continue
		}
		it.Tier, it.Mode = TierCurated, ModeLatestSeason
		it.Libraries, it.LibrarySources = []string{}, []string{}
		for _, m := range ms {
			if m.tier == TierOwned {
				it.Tier, it.Mode = TierOwned, ModeAll
			}
			it.Pinned = it.Pinned || m.pinned
			if m.libName != "" {
				it.Libraries = appendUnique(it.Libraries, m.libName)
			}
			it.LibrarySources = appendUnique(it.LibrarySources, m.source)
		}
		sort.Strings(it.Libraries)
		sort.Strings(it.LibrarySources)
		out = append(out, it)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.Tier == TierOwned) != (b.Tier == TierOwned) {
			return a.Tier == TierOwned
		}
		if a.popularity != b.popularity {
			return a.popularity > b.popularity
		}
		return a.key < b.key
	})
	for i := range out {
		out[i].Rank = i + 1
	}
	return out, nil
}

func kindType(kind string) core.MediaType {
	if kind == KindSeries {
		return core.TypeShow
	}
	return core.TypeMovie
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// catalogueCursor is the position after the last item of a page.
type catalogueCursor struct {
	Popularity float64 `json:"p"`
	Key        int64   `json:"k"`
}

// EncodeCursor and DecodeCursor keep cursors opaque to clients.
func encodeCursor(c catalogueCursor) string {
	raw, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func decodeCursor(s string) (*catalogueCursor, error) {
	if s == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, ErrBadCursor
	}
	var c catalogueCursor
	if err := json.Unmarshal(raw, &c); err != nil || c.Key <= 0 {
		return nil, ErrBadCursor
	}
	return &c, nil
}

// Catalogue pages the builtin TMDB catalogue: the browsable titles the
// catalogue's popularity and vote bars already admitted, ordered by
// popularity (then key, so paging is stable). It returns the next cursor,
// empty on the last page. Ranks are 1-based positions in the whole order.
func (s *Service) Catalogue(ctx context.Context, media, cursor string, limit int) ([]Item, string, error) {
	if limit <= 0 || limit > MaxLimit {
		limit = MaxLimit
	}
	after, err := decodeCursor(cursor)
	if err != nil {
		return nil, "", err
	}
	base := "browsable=1 AND adult=0 AND type IN ('movie','show')"
	var baseArgs []any
	if t := mediaType(media); t != "" {
		base = "browsable=1 AND adult=0 AND type=?"
		baseArgs = append(baseArgs, string(t))
	}
	where, args := base, append([]any(nil), baseArgs...)
	rankBase := 0
	if after != nil {
		where += " AND (popularity<? OR (popularity=? AND key>?))"
		args = append(args, after.Popularity, after.Popularity, after.Key)
		// Rank continues from the cursor position.
		countArgs := append(append([]any(nil), baseArgs...), after.Popularity, after.Popularity, after.Key)
		if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles WHERE `+base+
			` AND (popularity>? OR (popularity=? AND key<=?))`, countArgs...).Scan(&rankBase); err != nil {
			return nil, "", err
		}
	}
	args = append(args, limit+1)
	rows, err := s.DB.QueryContext(ctx, `SELECT key,type,tmdb_id,tvdb,imdb,title,year,popularity FROM catalog_titles WHERE `+
		where+` ORDER BY popularity DESC, key ASC LIMIT ?`, args...)
	if err != nil {
		return nil, "", err
	}
	items, err := scanItems(rows)
	if err != nil {
		return nil, "", err
	}
	next := ""
	if len(items) > limit {
		items = items[:limit]
		last := items[len(items)-1]
		next = encodeCursor(catalogueCursor{Popularity: last.popularity, Key: int64(last.key)})
	}
	if items == nil {
		items = []Item{}
	}
	for i := range items {
		items[i].Tier, items[i].Mode, items[i].Rank = TierDiscover, ModeLatestSeason, rankBase+i+1
		items[i].Libraries, items[i].LibrarySources = []string{}, []string{"tmdb"}
	}
	return items, next, nil
}

// Episodes lists a series' cached episodes by TVDB or TMDB id. It returns
// nil when the catalogue does not hold the series.
func (s *Service) Episodes(ctx context.Context, tvdbID, tmdbID int64) (*Series, error) {
	if tvdbID <= 0 && tmdbID <= 0 {
		return nil, nil
	}
	var (
		key    int64
		series Series
	)
	err := s.DB.QueryRowContext(ctx, `SELECT key,tvdb,tmdb_id,title FROM catalog_titles
WHERE type='show' AND ((?>0 AND tvdb=?) OR (?>0 AND tmdb_id=?)) ORDER BY key LIMIT 1`,
		tvdbID, tvdbID, tmdbID, tmdbID).Scan(&key, &series.TVDBID, &series.TMDBID, &series.Title)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT season,episode,released_ts,title FROM catalog_titles
WHERE show_key=? AND type='episode' ORDER BY season, episode, key`, key)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	series.Episodes = []Episode{}
	for rows.Next() {
		var (
			e  Episode
			ts int64
		)
		if err := rows.Scan(&e.Season, &e.Episode, &ts, &e.Title); err != nil {
			return nil, err
		}
		if ts != 0 {
			e.AirDate = time.Unix(ts, 0).UTC().Format(time.DateOnly)
		}
		series.Episodes = append(series.Episodes, e)
	}
	return &series, rows.Err()
}

func (s *Service) keys(ctx context.Context, query string, args ...any) ([]core.RatingKey, error) {
	rows, err := s.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.RatingKey
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, core.RatingKey(k))
	}
	return out, rows.Err()
}

// chunk bounds each IN list well under SQLite's variable limit.
const chunk = 500

// showsOf maps episode and season keys to their show.
func (s *Service) showsOf(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]core.RatingKey, error) {
	out := map[core.RatingKey]core.RatingKey{}
	for start := 0; start < len(keys); start += chunk {
		part := keys[start:min(start+chunk, len(keys))]
		rows, err := s.DB.QueryContext(ctx, `SELECT key,show_key FROM catalog_titles WHERE show_key<>0 AND key IN (`+marks(len(part))+`)`, keyArgs(part)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var k, sk int64
			if err := rows.Scan(&k, &sk); err != nil {
				rows.Close()
				return nil, err
			}
			out[core.RatingKey(k)] = core.RatingKey(sk)
		}
		if err := rows.Close(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// titles reads the movie and show rows for keys; other keys are skipped.
func (s *Service) titles(ctx context.Context, keys []core.RatingKey) (map[core.RatingKey]Item, error) {
	out := make(map[core.RatingKey]Item, len(keys))
	for start := 0; start < len(keys); start += chunk {
		part := keys[start:min(start+chunk, len(keys))]
		rows, err := s.DB.QueryContext(ctx, `SELECT key,type,tmdb_id,tvdb,imdb,title,year,popularity FROM catalog_titles
WHERE type IN ('movie','show') AND key IN (`+marks(len(part))+`)`, keyArgs(part)...)
		if err != nil {
			return nil, err
		}
		items, err := scanItems(rows)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			out[it.key] = it
		}
	}
	return out, nil
}

func scanItems(rows *sql.Rows) ([]Item, error) {
	defer rows.Close()
	var out []Item
	for rows.Next() {
		var (
			it  Item
			key int64
			typ string
		)
		if err := rows.Scan(&key, &typ, &it.TMDBID, &it.TVDBID, &it.IMDBID, &it.Title, &it.Year, &it.popularity); err != nil {
			return nil, err
		}
		it.key = core.RatingKey(key)
		switch core.MediaType(typ) {
		case core.TypeMovie:
			it.Kind = KindMovie
		case core.TypeShow:
			it.Kind = KindSeries
		default:
			return nil, fmt.Errorf("wantedexport: unexpected title type %q", typ)
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

func marks(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func keyArgs(keys []core.RatingKey) []any {
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = int64(k)
	}
	return out
}
