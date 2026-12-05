package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/aiolib"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

// pluginAIOLib implements plugins.AIOLibBackend on top of the AIO Library
// store, the libraries service and the collections writer. It carries no feed
// or list logic: plugins decide what to monitor, Ether only stores it.
type pluginAIOLib struct {
	app *App
	// mu serialises library creation and collection membership edits so two
	// feeds racing on the same library cannot lose each other's titles or
	// create duplicate libraries.
	mu sync.Mutex
}

func newPluginAIOLib(a *App) *pluginAIOLib { return &pluginAIOLib{app: a} }

func aiolibBadInput(format string, args ...any) error {
	return &wasm.Fault{Code: string(wasm.StatusInvalidInput), Message: fmt.Sprintf(format, args...)}
}

func (p *pluginAIOLib) ready() error {
	a := p.app
	if a == nil || a.db == nil || a.libraries == nil || a.users == nil || a.aiolibStore == nil {
		return plugins.ErrUnavailable
	}
	return nil
}

func pluginMediaType(mt string) (core.MediaType, bool) {
	switch mt {
	case aiolib.MediaMovie:
		return core.TypeMovie, true
	case aiolib.MediaShow:
		return core.TypeShow, true
	}
	return "", false
}

// arrManaged returns the collection ids owned by Sonarr/Radarr sync, whose
// membership Ether rewrites on every sync: plugins must not attach to them.
func (p *pluginAIOLib) arrManaged(ctx context.Context) (map[int64]bool, error) {
	recs, err := p.app.aiolibStore.ListArrSourceLibraries(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]bool, len(recs))
	for _, r := range recs {
		out[r.CollectionID] = true
	}
	return out, nil
}

func (p *pluginAIOLib) listCollectionLibraries(ctx context.Context) ([]core.Library, error) {
	all, err := p.app.libraries.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []core.Library
	for _, l := range all {
		if l.Source == core.LibraryCollection && l.CollectionID > 0 {
			out = append(out, l)
		}
	}
	return out, nil
}

func (p *pluginAIOLib) ListLibraries(ctx context.Context) ([]plugins.AIOLibLibrary, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	all, err := p.app.libraries.List(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]plugins.AIOLibLibrary, 0, len(all))
	for _, l := range all {
		out = append(out, plugins.AIOLibLibrary{
			ID: int64(l.ID), Name: l.Name, MediaType: string(l.MediaType), CollectionID: l.CollectionID,
		})
	}
	return out, nil
}

func ensureResult(l core.Library, created bool) plugins.AIOLibEnsureResult {
	return plugins.AIOLibEnsureResult{
		LibraryID: int64(l.ID), CollectionID: l.CollectionID, Name: l.Name, MediaType: string(l.MediaType), Created: created,
	}
}

func (p *pluginAIOLib) EnsureLibrary(ctx context.Context, req plugins.AIOLibEnsureRequest) (plugins.AIOLibEnsureResult, error) {
	if err := p.ready(); err != nil {
		return plugins.AIOLibEnsureResult{}, err
	}
	a := p.app
	req.Name = strings.TrimSpace(req.Name)
	req.MediaType = strings.ToLower(strings.TrimSpace(req.MediaType))
	p.mu.Lock()
	defer p.mu.Unlock()

	managed, err := p.arrManaged(ctx)
	if err != nil {
		return plugins.AIOLibEnsureResult{}, err
	}
	if req.LibraryID > 0 {
		lib, gerr := a.libraries.Get(ctx, core.LibraryID(req.LibraryID))
		if gerr != nil {
			return plugins.AIOLibEnsureResult{}, plugins.ErrNotFound
		}
		if lib.Source != core.LibraryCollection || lib.CollectionID <= 0 {
			return plugins.AIOLibEnsureResult{}, aiolibBadInput("library %d is not collection-backed", req.LibraryID)
		}
		if req.MediaType != "" && string(lib.MediaType) != req.MediaType {
			return plugins.AIOLibEnsureResult{}, aiolibBadInput("library %d holds %s titles, not %s", req.LibraryID, lib.MediaType, req.MediaType)
		}
		return ensureResult(lib, false), nil
	}

	mediaType, ok := pluginMediaType(req.MediaType)
	if !ok {
		return plugins.AIOLibEnsureResult{}, aiolibBadInput("media_type must be movie or show")
	}
	libs, err := p.listCollectionLibraries(ctx)
	if err != nil {
		return plugins.AIOLibEnsureResult{}, err
	}
	for _, l := range libs {
		if l.MediaType == mediaType && strings.EqualFold(strings.TrimSpace(l.Name), req.Name) && !managed[l.CollectionID] {
			return ensureResult(l, false), nil
		}
	}

	owner, err := a.users.Owner(ctx)
	if err != nil || owner == nil || owner.ID <= 0 {
		return plugins.AIOLibEnsureResult{}, plugins.ErrUnavailable
	}
	collID, err := p.importCollection(ctx, 0, owner.ID, req.Name, nil)
	if err != nil {
		return plugins.AIOLibEnsureResult{}, err
	}
	lib, err := a.libraries.CreateCollection(ctx, req.Name, collID, mediaType, arrLibraryPresentations(mediaType))
	if err != nil {
		return plugins.AIOLibEnsureResult{}, err
	}
	if err := a.libraries.MarkPluginManaged(ctx, lib.ID, req.PluginID, req.PluginName); err != nil {
		// Without the marker the library would be editable: undo the create.
		_ = a.libraries.Purge(ctx, lib.ID)
		return plugins.AIOLibEnsureResult{}, err
	}
	a.publishLibrarySections()
	return ensureResult(lib, true), nil
}

func (p *pluginAIOLib) importCollection(ctx context.Context, id, ownerID int64, name string, keys []core.RatingKey) (int64, error) {
	tx, err := p.app.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	id, err = collections.ImportTitlesTx(ctx, tx, id, ownerID, name, keys, time.Now().UTC())
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

func (p *pluginAIOLib) ListMonitors(ctx context.Context) ([]plugins.AIOLibMonitor, error) {
	if err := p.ready(); err != nil {
		return nil, err
	}
	st := p.app.aiolibStore
	mons, err := st.ListMonitors(ctx, aiolib.MonitorFilter{})
	if err != nil {
		return nil, err
	}
	tags, err := st.ListMonitorTags(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]plugins.AIOLibMonitor, 0, len(mons))
	for _, m := range mons {
		out = append(out, monitorView(m, tags[m.CatalogKey]))
	}
	return out, nil
}

func monitorView(m aiolib.Monitor, tags []string) plugins.AIOLibMonitor {
	if tags == nil {
		tags = []string{}
	}
	return plugins.AIOLibMonitor{
		CatalogKey: m.CatalogKey, MediaType: m.MediaType, TMDBID: m.TMDBID, TVDBID: m.TVDBID, Title: m.Title,
		Year: m.Year, QualityProfile: m.QualityProfile, MonitorMode: m.MonitorMode, Tags: tags,
	}
}

func (p *pluginAIOLib) UpsertMonitor(ctx context.Context, req plugins.AIOLibMonitorUpsertRequest) (plugins.AIOLibMonitorUpsertResult, error) {
	var res plugins.AIOLibMonitorUpsertResult
	if err := p.ready(); err != nil {
		return res, err
	}
	a := p.app
	st := a.aiolibStore
	if req.MonitorMode != "" && !aiolib.ValidMode(req.MonitorMode) {
		return res, aiolibBadInput("unknown monitor_mode %q", req.MonitorMode)
	}
	var key int64
	if req.MediaType == aiolib.MediaMovie {
		key = int64(core.MovieKey(req.TMDBID))
	} else {
		key = int64(core.ShowKey(req.TMDBID))
	}

	// Resolve the target before writing anything, so a bad library leaves no
	// half-applied monitor behind.
	var target struct {
		libraryID, collectionID int64
		name                    string
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if req.LibraryID > 0 || req.CollectionID > 0 {
		managed, err := p.arrManaged(ctx)
		if err != nil {
			return res, err
		}
		if req.LibraryID > 0 {
			lib, gerr := a.libraries.Get(ctx, core.LibraryID(req.LibraryID))
			if gerr != nil {
				return res, plugins.ErrNotFound
			}
			if lib.Source != core.LibraryCollection || lib.CollectionID <= 0 {
				return res, aiolibBadInput("library %d is not collection-backed", req.LibraryID)
			}
			if string(lib.MediaType) != req.MediaType {
				return res, aiolibBadInput("library %d holds %s titles, not %s", req.LibraryID, lib.MediaType, req.MediaType)
			}
			if req.CollectionID > 0 && req.CollectionID != lib.CollectionID {
				return res, aiolibBadInput("collection_id %d is not the backing collection of library %d", req.CollectionID, req.LibraryID)
			}
			target.libraryID, target.collectionID, target.name = int64(lib.ID), lib.CollectionID, lib.Name
		} else {
			target.collectionID = req.CollectionID
		}
		if managed[target.collectionID] {
			return res, aiolibBadInput("collection %d is managed by Sonarr/Radarr sync and cannot take plugin titles", target.collectionID)
		}
		if err := p.checkAttachable(ctx, target.collectionID); err != nil {
			return res, err
		}
	}

	existing, gerr := st.GetMonitor(ctx, key)
	created := errors.Is(gerr, aiolib.ErrNotFound)
	if gerr != nil && !created {
		return res, gerr
	}
	mon := aiolib.Monitor{
		CatalogKey: key, MediaType: req.MediaType, TMDBID: req.TMDBID, TVDBID: req.TVDBID,
		Title: req.Title, Year: req.Year, QualityProfile: req.QualityProfile, MonitorMode: req.MonitorMode,
	}
	if !created {
		// An upsert that omits a field keeps what the monitor already has.
		if mon.TVDBID == 0 {
			mon.TVDBID = existing.TVDBID
		}
		if mon.QualityProfile == "" {
			mon.QualityProfile = existing.QualityProfile
		}
		if mon.MonitorMode == "" {
			mon.MonitorMode = existing.MonitorMode
		}
		mon.MonitorSpecials = existing.MonitorSpecials
	}
	saved, err := st.UpsertMonitor(ctx, mon)
	if err != nil {
		return res, err
	}
	tags, err := st.MergeMonitorTags(ctx, key, req.Tags)
	if err != nil {
		return res, err
	}
	res.Monitor = monitorView(saved, tags)
	res.Created = created

	if target.collectionID > 0 {
		if err := p.attach(ctx, target.collectionID, core.RatingKey(key)); err != nil {
			return res, err
		}
		res.LibraryID, res.CollectionID, res.Attached = target.libraryID, target.collectionID, true
		a.publishLibrarySections()
	}

	if req.Enqueue == nil || *req.Enqueue {
		n, err := p.enqueue(ctx, saved)
		if err != nil {
			return res, err
		}
		res.Enqueued = n
		if n > 0 && a.aiolibQueue != nil {
			a.aiolibQueue.Wake()
		}
	}
	return res, nil
}

// enqueue queues validation for every wanted slot of mon that has no ready
// release yet and returns how many queue entries were newly created.
func (p *pluginAIOLib) enqueue(ctx context.Context, mon aiolib.Monitor) (int, error) {
	a := p.app
	st := a.aiolibStore
	if mon.MonitorMode == aiolib.ModeNone {
		return 0, nil
	}
	queue := func(season, episode int) (int, error) {
		ready, err := st.HasReadyRelease(ctx, mon.CatalogKey, season, episode, mon.QualityProfile)
		if err != nil || ready {
			return 0, err
		}
		_, created, err := st.Enqueue(ctx, mon.CatalogKey, season, episode, aiolib.ReasonInitial, 0)
		if created {
			return 1, err
		}
		return 0, err
	}
	if mon.MediaType == aiolib.MediaMovie {
		return queue(0, 0)
	}
	if eps, err := a.aiolibShowEpisodes(ctx, mon.CatalogKey); err == nil && len(eps) > 0 {
		if _, err := st.ApplyMonitorMode(ctx, mon.CatalogKey, eps); err != nil {
			return 0, err
		}
	}
	monitored, err := st.ListEpisodeMonitors(ctx, mon.CatalogKey, true)
	if err != nil {
		return 0, err
	}
	if len(monitored) == 0 {
		return queue(0, 0)
	}
	total := 0
	for _, e := range monitored {
		n, err := queue(e.Season, e.Episode)
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

type titlesSpec struct {
	owner int64
	name  string
}

// loadTitlesCollection returns the collection's owner and name when it is a
// plain hand-held titles list, the only shape plugins may add to: a smart or
// list-backed collection would have the attached title wiped on its next build.
func (p *pluginAIOLib) loadTitlesCollection(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id int64) (titlesSpec, error) {
	var owner int64
	var builtin bool
	var raw string
	if err := q.QueryRowContext(ctx, `SELECT owner_user_id, builtin, spec_json FROM collections_specs WHERE id=?`, id).Scan(&owner, &builtin, &raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return titlesSpec{}, plugins.ErrNotFound
		}
		return titlesSpec{}, err
	}
	var sp core.CollectionSpec
	if err := json.Unmarshal([]byte(raw), &sp); err != nil {
		return titlesSpec{}, err
	}
	if builtin || len(sp.Sources) != 1 || sp.Sources[0].Kind != "titles" {
		return titlesSpec{}, aiolibBadInput("collection %d is not a plain titles collection", id)
	}
	return titlesSpec{owner: owner, name: sp.Name}, nil
}

func (p *pluginAIOLib) checkAttachable(ctx context.Context, collectionID int64) error {
	_, err := p.loadTitlesCollection(ctx, p.app.db, collectionID)
	return err
}

// attach unions key into the collection's members; adding a title already
// present is a no-op, so feeds sharing a library never duplicate entries.
func (p *pluginAIOLib) attach(ctx context.Context, collectionID int64, key core.RatingKey) error {
	if !key.Valid() {
		return aiolibBadInput("invalid catalog key")
	}
	tx, err := p.app.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	spec, err := p.loadTitlesCollection(ctx, tx, collectionID)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT key FROM collections_members WHERE spec_id=? ORDER BY pos`, collectionID)
	if err != nil {
		return err
	}
	var keys []core.RatingKey
	present := false
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			_ = rows.Close()
			return err
		}
		if core.RatingKey(k) == key {
			present = true
		}
		keys = append(keys, core.RatingKey(k))
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	if present {
		return nil
	}
	keys = append(keys, key)
	if _, err := collections.ImportTitlesTx(ctx, tx, collectionID, spec.owner, spec.name, keys, time.Now().UTC()); err != nil {
		return err
	}
	return tx.Commit()
}
