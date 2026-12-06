package aiolib

import (
	"context"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.Register("aio_library_tags", 1, schemaMonitorTagsV1)
}

// Monitor tags are free-form labels a plugin attaches to a monitor (for
// example the feed it came from). They only ever grow through MergeMonitorTags
// so several feeds adding the same title never clobber each other.
const schemaMonitorTagsV1 = `
CREATE TABLE library_monitor_tags (
	catalog_key INTEGER NOT NULL,
	tag TEXT NOT NULL,
	PRIMARY KEY (catalog_key, tag)
);
`

func cleanMonitorTags(tags []string) []string {
	seen := make(map[string]struct{}, len(tags))
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		t = strings.ToLower(strings.TrimSpace(t))
		if t == "" {
			continue
		}
		if _, dup := seen[t]; dup {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// MergeMonitorTags adds tags to the monitor's existing tag set (trimmed,
// lowercased, deduplicated) and returns the merged sorted set. Existing tags
// are never removed.
func (s *Store) MergeMonitorTags(ctx context.Context, catalogKey int64, tags []string) ([]string, error) {
	tags = cleanMonitorTags(tags)
	if len(tags) > 0 {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		for _, t := range tags {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO library_monitor_tags(catalog_key, tag) VALUES(?,?) ON CONFLICT DO NOTHING`, catalogKey, t); err != nil {
				return nil, err
			}
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	return s.MonitorTags(ctx, catalogKey)
}

// MonitorTags returns the monitor's tags, sorted. It is never nil.
func (s *Store) MonitorTags(ctx context.Context, catalogKey int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT tag FROM library_monitor_tags WHERE catalog_key=? ORDER BY tag`, catalogKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ListMonitorTags returns every monitor's tags keyed by catalog key.
func (s *Store) ListMonitorTags(ctx context.Context) (map[int64][]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT catalog_key, tag FROM library_monitor_tags ORDER BY catalog_key, tag`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]string{}
	for rows.Next() {
		var k int64
		var t string
		if err := rows.Scan(&k, &t); err != nil {
			return nil, err
		}
		out[k] = append(out[k], t)
	}
	return out, rows.Err()
}
