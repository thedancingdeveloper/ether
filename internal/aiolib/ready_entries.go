package aiolib

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/blobcache"
)

// ReadyEntry is one playable ready slot with exact, stable file metadata
// taken from validated_releases and its cached container probe. It is what a
// scoped read-only file tree (such as WebDAV's /ready root) lists.
type ReadyEntry struct {
	CatalogKey int64
	MediaType  string // MediaMovie or MediaShow
	Title      string // movie title, or the show title for episodes
	Year       int
	Season     int
	Episode    int
	ReleaseID  string
	// Size is the exact probed file size (MediaInfo.Size), never an estimate.
	Size      int64
	CheckedAt time.Time
}

// ReadyEntries lists exactly one entry per ready (catalog_key, season,
// episode) slot whose monitor has a title and whose cached probe decodes with
// a positive exact size. Slot selection matches ReadyReleaseForSlot with an
// empty profile: an unprofiled row first, then the most recently checked.
// Only monitored titles are listed, and never keep-local ones
// (Monitor.ExposeOverWebDAV); the TMDB catalogue is never consulted.
//
// When NZBBlobs or ProbeBlobs is configured, a row whose .nzb blob or
// head/tail probe blob is missing or evicted is unplayable and is skipped, so
// the slot falls through to its next intact candidate or is left out. The
// check is a presence check only: no blob bytes are read and LRU access
// times are not touched.
func (l *Library) ReadyEntries(ctx context.Context) ([]ReadyEntry, error) {
	if l == nil || l.Store == nil {
		return nil, nil
	}
	rows, err := l.Store.db.QueryContext(ctx, `SELECT v.catalog_key, v.season, v.episode, v.release_id, v.probe_json, v.nzb_blob_key, v.head_blob_key, v.tail_blob_key, v.checked_at, m.media_type, m.title, m.year, m.arr_ownership
FROM validated_releases v JOIN library_monitors m ON m.catalog_key = v.catalog_key
WHERE v.status = ? AND m.title <> ''
ORDER BY v.catalog_key, v.season, v.episode, CASE WHEN v.quality_profile = '' THEN 0 ELSE 1 END, v.checked_at DESC, v.id DESC`, ReleaseReady)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type slot struct {
		key      int64
		season   int
		episode  int
		consumed bool
	}
	var (
		out  []ReadyEntry
		last slot
		seen bool
	)
	for rows.Next() {
		var (
			e         ReadyEntry
			probeJSON string
			nzbKey    string
			headKey   string
			tailKey   string
			checkedAt int64
			ownership string
		)
		if err := rows.Scan(&e.CatalogKey, &e.Season, &e.Episode, &e.ReleaseID, &probeJSON, &nzbKey, &headKey, &tailKey, &checkedAt, &e.MediaType, &e.Title, &e.Year, &ownership); err != nil {
			return nil, err
		}
		// keep-local titles are served from disk by their Arr app.
		if !(Monitor{ArrOwnership: ownership}).ExposeOverWebDAV() {
			continue
		}
		cur := slot{key: e.CatalogKey, season: e.Season, episode: e.Episode}
		if seen && cur.key == last.key && cur.season == last.season && cur.episode == last.episode {
			if last.consumed {
				continue
			}
		} else {
			last, seen = cur, true
		}
		// The first decodable row of a slot wins; a row whose probe is
		// stale or undecodable falls through to the next candidate.
		cached, derr := DecodeProbeJSON(probeJSON)
		if derr != nil || cached == nil || cached.Info.Size <= 0 {
			continue
		}
		if !l.readyBlobsPresent(nzbKey, headKey, tailKey) {
			continue
		}
		if e.MediaType == MediaShow && (e.Season < 0 || e.Episode <= 0) {
			last.consumed = true
			continue
		}
		e.Size = cached.Info.Size
		e.CheckedAt = time.Unix(checkedAt, 0).UTC()
		out = append(out, e)
		last.consumed = true
	}
	return out, rows.Err()
}

// readyBlobsPresent reports whether a ready row's stored blobs are still
// cached: its .nzb in NZBBlobs and its head/tail windows in ProbeBlobs. A
// store that is not configured is not checked.
func (l *Library) readyBlobsPresent(nzbKey, headKey, tailKey string) bool {
	if l.NZBBlobs != nil && !l.NZBBlobs.Has(blobcache.Ref(nzbKey)) {
		return false
	}
	if l.ProbeBlobs != nil && (!l.ProbeBlobs.Has(blobcache.Ref(headKey)) || !l.ProbeBlobs.Has(blobcache.Ref(tailKey))) {
		return false
	}
	return true
}
