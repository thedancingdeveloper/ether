package pluginitems

import (
	"context"
	"fmt"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// SkipBrowse returns the keyset cursor that follows the first n rows of the
// browse q describes, reading only item_ref and the sort column of each
// skipped row: no item columns, no art. next is the cursor Browse would
// return after a page of n rows ("" when fewer than n+1 rows match, with
// skipped the number of rows found). ok is false, with no error, for the
// cases it leaves to Browse: field-led and last-viewed sorts, a query the
// plan proves empty, and an undecodable cursor.
func (s *Service) SkipBrowse(ctx context.Context, q BrowseQuery, n int) (next string, skipped int, ok bool, err error) {
	if s == nil || s.db == nil {
		return "", 0, false, fmt.Errorf("pluginitems: nil service")
	}
	if q.LibraryID <= 0 {
		return "", 0, false, fmt.Errorf("pluginitems: library_id is required")
	}
	if n <= 0 {
		return "", 0, false, nil
	}
	col, kind, desc, defaultDesc := parseBrowseSort(q)
	if kind != "str" && kind != "int" && kind != "float" {
		return "", 0, false, nil
	}
	level := strings.TrimSpace(q.Level)
	parentRef := strings.TrimSpace(string(q.ParentRef))
	if err := checkFacetValueBound(q.AnyGroups, q.Facets, q.AllFacets, q.ExcludeFacets); err != nil {
		return "", 0, false, err
	}
	var parsed browseCursor
	hasCursor := strings.TrimSpace(q.Cursor) != ""
	if hasCursor {
		parsed, err = decodeBrowseCursor(q.Cursor)
		if err != nil {
			return "", 0, false, nil // Browse returns the error
		}
	}
	tally, err := s.browseTallyProbe(ctx, q, parentRef, level)
	if err != nil {
		return "", 0, false, err
	}
	if (tally.totalExact && tally.total == 0) || tally.knownEmpty {
		return "", 0, false, nil
	}
	if q.ReleaseFrom != nil {
		tally.totalExact = false
	}
	plan, err := s.buildBrowsePlan(ctx, q, parentRef, level, col, kind, desc, defaultDesc, n, tally)
	if err != nil {
		return "", 0, false, err
	}
	if plan.empty {
		return "", 0, false, nil
	}

	pageWhere := plan.baseWhere
	pageArgs := append([]any(nil), plan.baseArgs...)
	if hasCursor {
		var curVal any
		switch kind {
		case "str":
			curVal = parsed.StrVal
		case "int":
			curVal = parsed.IntVal
		case "float":
			curVal = parsed.FloatVal
		}
		op := ">"
		if desc {
			op = "<"
		}
		pageWhere += fmt.Sprintf(` AND (i.%s %s= ? AND (i.%s %s ? OR i.item_ref > ?))`, col, op, col, op)
		pageArgs = append(pageArgs, curVal, curVal, parsed.ItemRef)
	}
	dir := "ASC"
	if desc {
		dir = "DESC"
	}
	orderBy := fmt.Sprintf("i.%s %s, i.item_ref ASC", col, dir)
	isPG := store.DialectOf(s.db) == store.Postgres
	// n+1 rows: the extra one only proves there is a page after the skipped rows.
	querySQL, queryArgs := plan.pageSQLAndArgs(isPG, "i.item_ref, i."+col, pageWhere, pageArgs, orderBy, n+1)
	rows, err := s.db.QueryContext(ctx, querySQL, queryArgs...)
	if err != nil {
		return "", 0, false, err
	}
	defer rows.Close()

	var lastRef string
	var lastVal browseSortValue
	count := 0
	for rows.Next() {
		var ref string
		var v browseSortValue
		switch kind {
		case "str":
			err = rows.Scan(&ref, &v.Str)
		case "int":
			err = rows.Scan(&ref, &v.Int)
		default:
			err = rows.Scan(&ref, &v.Float)
		}
		if err != nil {
			return "", 0, false, err
		}
		count++
		if count <= n {
			lastRef, lastVal = ref, v
		}
	}
	if err := rows.Err(); err != nil {
		return "", 0, false, err
	}
	if count <= n {
		return "", count, true, nil
	}
	return encodeBrowseCursor(newBrowseCursor(col, desc, lastRef, lastVal)), n, true, nil
}
