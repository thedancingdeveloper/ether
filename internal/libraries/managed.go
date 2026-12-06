package libraries

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// ErrReadOnly is returned (by API callers) for a structural edit of a library
// that a plugin created and manages.
var ErrReadOnly = errors.New("libraries: this library is managed by a plugin and is read-only")

func init() {
	const mig = `CREATE TABLE plugin_managed_libraries (
	library_id  INTEGER PRIMARY KEY,
	plugin_id   TEXT    NOT NULL DEFAULT '',
	plugin_name TEXT    NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL
);`
	store.Register("libraries", 17, mig)
	store.RegisterDialect("libraries", 17, store.Postgres, `CREATE TABLE plugin_managed_libraries (
	library_id  BIGINT PRIMARY KEY,
	plugin_id   TEXT   NOT NULL DEFAULT '',
	plugin_name TEXT   NOT NULL DEFAULT '',
	created_at  BIGINT NOT NULL
);`)
}

// ManagedInfo says which plugin manages a read-only library.
type ManagedInfo struct {
	PluginID   string
	PluginName string
}

// Label is the name shown to owners: the plugin name, else its id.
func (m ManagedInfo) Label() string {
	if n := strings.TrimSpace(m.PluginName); n != "" {
		return n
	}
	return strings.TrimSpace(m.PluginID)
}

// MarkPluginManaged records that a plugin created library id through
// libraries.ensure. It is idempotent and keeps the first recorded plugin.
func (s *Service) MarkPluginManaged(ctx context.Context, id core.LibraryID, pluginID, pluginName string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO plugin_managed_libraries(library_id, plugin_id, plugin_name, created_at)
VALUES(?, ?, ?, ?) ON CONFLICT(library_id) DO NOTHING`,
		int64(id), strings.TrimSpace(pluginID), strings.TrimSpace(pluginName), s.now().Unix())
	if err == nil {
		s.gen.Add(1)
	}
	return err
}

// PluginManaged reports whether library id was created by a plugin and is
// therefore read-only for structural edits.
func (s *Service) PluginManaged(ctx context.Context, id core.LibraryID) (ManagedInfo, bool, error) {
	var m ManagedInfo
	err := s.db.QueryRowContext(ctx, `SELECT plugin_id, plugin_name FROM plugin_managed_libraries WHERE library_id=?`, int64(id)).
		Scan(&m.PluginID, &m.PluginName)
	if errors.Is(err, sql.ErrNoRows) {
		return ManagedInfo{}, false, nil
	}
	if err != nil {
		return ManagedInfo{}, false, err
	}
	return m, true, nil
}
