package pluginitems

import (
	"context"
	"fmt"
	"strings"
)

// SkipBrowse returns the keyset cursor that follows the first n rows of the
// browse q describes. The database walks the ordering keys and returns at
// most two boundary rows. next is the cursor Browse would
// return after a page of n rows ("" when fewer than n+1 rows match, with
// skipped the number of rows found). ok is false, with no error, for the
// cases it leaves to Browse: field-led and last-viewed sorts, a query the
// plan proves empty, and an undecodable cursor.
func (s *Service) SkipBrowse(ctx context.Context, q BrowseQuery, n int) (next string, skipped int, ok bool, err error) {
	return s.skipBrowse(ctx, q, n, skipPlanLimit(n))
}

// skipPlanLimit is the limit SkipBrowse plans for. Browse never plans for
// more than MaxBrowseLimit rows; planning a 5,000-row skip for 5,000 turns
// the sort-index plan off for any library under about 40,000 items, however
// dense the facet, and the driver plan that replaces it is several times
// slower on a dense one (TestSkipBrowsePlansForThePageLimit measures it).
// Capping at the same limit keeps the choice Browse would make for a full
// page, and still leaves the driver plan to facets where the skip reads most
// of the matches.
func skipPlanLimit(n int) int {
	return min(n, MaxBrowseLimit)
}

// skipBrowse is SkipBrowse with the page limit the plan is chosen for.
func (s *Service) skipBrowse(ctx context.Context, q BrowseQuery, n, planLimit int) (next string, skipped int, ok bool, err error) {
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
	q.seek = true
	plan, err := s.buildBrowsePlan(ctx, q, parentRef, level, col, kind, desc, defaultDesc, planLimit, tally)
	if err != nil {
		return "", 0, false, err
	}
	if plan.empty {
		return "", 0, false, nil
	}

	pageWhere, args := plan.fullWhereAndArgs()
	pageArgs := append([]any(nil), args...)
	if hasCursor {
		where, args := browseKeysetWhere(col, kind, desc, parsed)
		pageWhere += where
		pageArgs = append(pageArgs, args...)
	}
	querySQL := browseBoundarySQL(col, desc, pageWhere)
	rows, err := s.db.QueryContext(ctx, querySQL, append(pageArgs, n-1)...)
	if err != nil {
		return "", 0, false, err
	}
	defer rows.Close()

	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return "", 0, false, err
		}
		// The offset was past the end. The caller needs the exact number
		// of rows between its starting cursor and the end.
		if !hasCursor && tally.totalExact {
			return "", tally.total, true, nil
		}
		var total int
		err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM plugin_items i WHERE "+pageWhere, pageArgs...).Scan(&total)
		return "", total, err == nil, err
	}
	var ref string
	var value browseSortValue
	var dest any = &value.Float
	switch kind {
	case "str":
		dest = &value.Str
	case "int":
		dest = &value.Int
	}
	if err := rows.Scan(&ref, dest); err != nil {
		return "", 0, false, err
	}
	if !rows.Next() {
		err := rows.Err()
		return "", n, err == nil, err
	}
	return encodeBrowseCursor(newBrowseCursor(col, desc, ref, value)), n, true, nil
}

func browseBoundarySQL(col string, desc bool, where string) string {
	return "SELECT i.item_ref, i." + col + " FROM plugin_items i WHERE " + where +
		" ORDER BY " + browseOrderBy(col, desc) + " LIMIT 2 OFFSET ?"
}
