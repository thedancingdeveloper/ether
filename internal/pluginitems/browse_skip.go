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
	plan, err := s.buildBrowsePlan(ctx, q, parentRef, level, col, kind, desc, defaultDesc, planLimit, tally)
	if err != nil {
		return "", 0, false, err
	}
	if plan.empty {
		return "", 0, false, nil
	}

	pageWhere := plan.baseWhere
	pageArgs := append([]any(nil), plan.baseArgs...)
	if hasCursor {
		where, args := browseKeysetWhere(col, kind, desc, parsed)
		pageWhere += where
		pageArgs = append(pageArgs, args...)
	}
	orderBy := browseOrderBy(col, desc)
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
