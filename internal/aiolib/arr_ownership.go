package aiolib

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// Arr ownership tags. A Sonarr series or Radarr movie carrying one of these
// tag labels tells Ether who owns its playback copy:
//
//   - keep-local: the disk copy in the Arr app is authoritative. Ether does
//     not start managing the title, does not expose it over WebDAV and never
//     retires its disk copy.
//   - ether-stream: Ether owns the title. It is synced and kept monitored in
//     the AIO Library even when the Arr app has it unmonitored (which is how
//     a disk copy is retired to streaming).
//
// Titles without either tag follow the Arr monitored flag, except that a slot
// Ether already manages (a validated release exists) is never unmonitored by
// a sync. See SetArrEpisodeMonitors.
const (
	ArrOwnershipKeepLocal   = "keep-local"
	ArrOwnershipEtherStream = "ether-stream"
)

// ArrOwnershipTags configures the tag labels that mark ownership. Empty
// fields use the defaults above. Labels compare case-insensitively.
type ArrOwnershipTags struct {
	KeepLocal   string
	EtherStream string
}

func (t ArrOwnershipTags) keepLocal() string {
	if v := strings.ToLower(strings.TrimSpace(t.KeepLocal)); v != "" {
		return v
	}
	return ArrOwnershipKeepLocal
}

func (t ArrOwnershipTags) etherStream() string {
	if v := strings.ToLower(strings.TrimSpace(t.EtherStream)); v != "" {
		return v
	}
	return ArrOwnershipEtherStream
}

// arrTagResolver maps Sonarr/Radarr tag IDs to an ownership value. The tag
// list is fetched lazily, only once a title carrying tags is seen, so Arr
// libraries without tags cost no extra request. A failed fetch leaves every
// title without ownership (the pre-tag behaviour) and records one warning.
type arrTagResolver struct {
	ctx     context.Context
	cl      *http.Client
	appType string
	baseURL string
	apiKey  string
	tags    ArrOwnershipTags

	loaded bool
	labels map[int64]string
	err    error
}

type arrTag struct {
	ID    int64  `json:"id"`
	Label string `json:"label"`
}

func (r *arrTagResolver) load() {
	if r.loaded {
		return
	}
	r.loaded = true
	data, err := arrGET(r.ctx, r.cl, r.appType, r.baseURL+"/api/v3/tag", r.apiKey, "tag list")
	if err != nil {
		r.err = err
		return
	}
	var tags []arrTag
	if err := json.Unmarshal(data, &tags); err != nil {
		r.err = errors.New("invalid tag list response")
		return
	}
	r.labels = make(map[int64]string, len(tags))
	for _, t := range tags {
		r.labels[t.ID] = strings.ToLower(strings.TrimSpace(t.Label))
	}
}

// ownership returns the ownership for a title's tag IDs. keep-local wins when
// both tags are present, since it protects a disk copy.
func (r *arrTagResolver) ownership(tagIDs []int64, res *ArrImportResult) string {
	if r == nil || len(tagIDs) == 0 {
		return ""
	}
	first := !r.loaded
	r.load()
	if r.err != nil {
		if first {
			appendArrWarning(res, "Could not read "+arrDisplayName(r.appType)+" tags; ownership tags ignored this sync")
		}
		return ""
	}
	keep, stream := false, false
	for _, id := range tagIDs {
		switch r.labels[id] {
		case r.tags.keepLocal():
			keep = true
		case r.tags.etherStream():
			stream = true
		}
	}
	switch {
	case keep:
		return ArrOwnershipKeepLocal
	case stream:
		return ArrOwnershipEtherStream
	}
	return ""
}

// SetArrState records the Arr ownership tag and on-disk state for a monitored
// title. It returns ErrNotFound when the title is not monitored.
func (s *Store) SetArrState(ctx context.Context, catalogKey int64, ownership string, hasFile bool) error {
	res, err := s.db.ExecContext(ctx, `UPDATE library_monitors SET arr_ownership=?, arr_has_file=? WHERE catalog_key=?`,
		ownership, b2i(hasFile), catalogKey)
	return affected(res, err)
}

// SetArrEpisodeMonitors upserts episode monitors from a Sonarr sync, including
// HasFile. An episode Ether already manages (a validated release exists for
// it) stays monitored when Sonarr reports it unmonitored, so retiring a disk
// copy in Sonarr does not drop the streaming copy.
func (s *Store) SetArrEpisodeMonitors(ctx context.Context, eps []EpisodeMonitor) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, e := range eps {
		if _, err := tx.ExecContext(ctx, `INSERT INTO library_episode_monitors(catalog_key,season,episode,monitored,air_date,has_file) VALUES(?,?,?,?,?,?)
ON CONFLICT(catalog_key,season,episode) DO UPDATE SET
 monitored=CASE WHEN library_episode_monitors.monitored<>0 AND EXISTS(SELECT 1 FROM validated_releases vr WHERE vr.catalog_key=library_episode_monitors.catalog_key AND vr.season=library_episode_monitors.season AND vr.episode=library_episode_monitors.episode) THEN library_episode_monitors.monitored ELSE excluded.monitored END,
 air_date=excluded.air_date, has_file=excluded.has_file`,
			e.CatalogKey, e.Season, e.Episode, b2i(e.Monitored), e.AirDate, b2i(e.HasFile)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ExposeOverWebDAV reports whether a monitored title may be offered to Plex
// and other frontends through WebDAV. keep-local titles are served from disk
// by their Arr app and are excluded.
func (m Monitor) ExposeOverWebDAV() bool {
	return m.ArrOwnership != ArrOwnershipKeepLocal
}

// MayRetireDiskCopy reports whether the disk copy in Sonarr/Radarr may be
// retired in favour of streaming. keep-local titles never are.
func (m Monitor) MayRetireDiskCopy() bool {
	return m.ArrOwnership != ArrOwnershipKeepLocal
}

// ListWebDAVReadyReleases returns the ready validated releases of titles that
// may be exposed over WebDAV (ExposeOverWebDAV), for the WebDAV ready view and
// the disk/stream reconciler.
func (s *Store) ListWebDAVReadyReleases(ctx context.Context) ([]ValidatedRelease, error) {
	return s.queryReleases(ctx, `SELECT `+prefixedReleaseCols("vr")+` FROM validated_releases vr
JOIN library_monitors lm ON lm.catalog_key=vr.catalog_key
WHERE vr.status=? AND lm.arr_ownership<>?
ORDER BY vr.catalog_key, vr.season, vr.episode`, ReleaseReady, ArrOwnershipKeepLocal)
}

func prefixedReleaseCols(alias string) string {
	cols := strings.Split(releaseCols, ",")
	for i, c := range cols {
		cols[i] = alias + "." + strings.TrimSpace(c)
	}
	return strings.Join(cols, ", ")
}
