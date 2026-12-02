package aiolib

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("aio_library_arr", 1, schemaArrLibrariesV1)
	store.Register("aio_library_arr", 2, schemaArrItemsV2)
}

const schemaArrLibrariesV1 = `
CREATE TABLE arr_source_libraries (
	source_id TEXT PRIMARY KEY,
	collection_id INTEGER NOT NULL,
	library_id INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
`

const schemaArrItemsV2 = `
CREATE TABLE arr_source_items (
	source_id TEXT NOT NULL,
	catalog_key INTEGER NOT NULL,
	PRIMARY KEY (source_id, catalog_key)
);
CREATE INDEX arr_source_items_key ON arr_source_items(catalog_key);
`

// ArrSourceLibrary links a configured Sonarr/Radarr sync source to the managed
// Ether collection and frontend library that present its titles in Plex and
// other apps.
type ArrSourceLibrary struct {
	SourceID     string
	CollectionID int64
	LibraryID    int64
	UpdatedAt    int64
}

// GetArrSourceLibrary returns the managed collection/library mapping for a
// Sonarr/Radarr sync source, or ErrNotFound if none has been provisioned yet.
func (s *Store) GetArrSourceLibrary(ctx context.Context, sourceID string) (ArrSourceLibrary, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return ArrSourceLibrary{}, ErrNotFound
	}
	var rec ArrSourceLibrary
	err := s.db.QueryRowContext(ctx,
		`SELECT source_id, collection_id, library_id, updated_at FROM arr_source_libraries WHERE source_id=?`,
		sourceID,
	).Scan(&rec.SourceID, &rec.CollectionID, &rec.LibraryID, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ArrSourceLibrary{}, ErrNotFound
	}
	return rec, err
}

// UpsertArrSourceLibrary stores or updates the collection/library mapping for a
// Sonarr/Radarr sync source.
func (s *Store) UpsertArrSourceLibrary(ctx context.Context, sourceID string, collectionID, libraryID int64) error {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" || collectionID <= 0 || libraryID <= 0 {
		return errors.New("aiolib: valid source_id, collection_id, and library_id required")
	}
	now := s.unix()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO arr_source_libraries(source_id, collection_id, library_id, updated_at) VALUES(?,?,?,?)
ON CONFLICT(source_id) DO UPDATE SET collection_id=excluded.collection_id, library_id=excluded.library_id, updated_at=excluded.updated_at`,
		sourceID, collectionID, libraryID, now,
	)
	return err
}

// ListArrSourceLibraries returns every recorded Arr source -> library mapping.
func (s *Store) ListArrSourceLibraries(ctx context.Context) ([]ArrSourceLibrary, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT source_id, collection_id, library_id, updated_at FROM arr_source_libraries ORDER BY source_id`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ArrSourceLibrary
	for rows.Next() {
		var rec ArrSourceLibrary
		if err := rows.Scan(&rec.SourceID, &rec.CollectionID, &rec.LibraryID, &rec.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ReplaceArrSourceItems atomically replaces the recorded monitored catalog keys
// belonging to sourceID.
func (s *Store) ReplaceArrSourceItems(ctx context.Context, sourceID string, keys []int64) error {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return errors.New("aiolib: source_id required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM arr_source_items WHERE source_id=?`, sourceID); err != nil {
		return err
	}
	if len(keys) > 0 {
		stmt, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO arr_source_items(source_id, catalog_key) VALUES(?,?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, k := range keys {
			if k == 0 {
				continue
			}
			if _, err := stmt.ExecContext(ctx, sourceID, k); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// ReadyKeysForArrSource returns the distinct catalog keys belonging to sourceID
// that currently have at least one ready validated release.
func (s *Store) ReadyKeysForArrSource(ctx context.Context, sourceID string) ([]int64, error) {
	sourceID = strings.TrimSpace(sourceID)
	if sourceID == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT asi.catalog_key
FROM arr_source_items asi
INNER JOIN validated_releases vr
	ON vr.catalog_key = asi.catalog_key AND vr.status = ?
WHERE asi.source_id = ?
ORDER BY asi.catalog_key`,
		ReleaseReady, sourceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var k int64
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// ArrSourceIDsForCatalogKey returns every Arr source ID that monitors catalogKey.
func (s *Store) ArrSourceIDsForCatalogKey(ctx context.Context, catalogKey int64) ([]string, error) {
	if catalogKey == 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT source_id FROM arr_source_items WHERE catalog_key=? ORDER BY source_id`,
		catalogKey,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// ReadyEpisodesForShow returns the set of (season, episode) pairs for catalogKey
// that currently have a ready validated release.
func (s *Store) ReadyEpisodesForShow(ctx context.Context, catalogKey int64) (map[[2]int]bool, error) {
	if catalogKey == 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT season, episode FROM validated_releases WHERE catalog_key=? AND status=?`,
		catalogKey, ReleaseReady,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[[2]int]bool)
	for rows.Next() {
		var season, ep int
		if err := rows.Scan(&season, &ep); err != nil {
			return nil, err
		}
		out[[2]int{season, ep}] = true
	}
	return out, rows.Err()
}
