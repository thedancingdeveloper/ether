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
}

const schemaArrLibrariesV1 = `
CREATE TABLE arr_source_libraries (
	source_id TEXT PRIMARY KEY,
	collection_id INTEGER NOT NULL,
	library_id INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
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
