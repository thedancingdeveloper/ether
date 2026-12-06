package libraries

import "github.com/braedonsaunders/ether/internal/core"

// LibraryOnlyApplies reports whether a section's browse filter (as composed
// by the experience layer) draws on the TMDB catalogue and so must be narrowed
// to monitored titles by a Library-only frontend. A collection library is
// already library-backed and keeps its own members.
func LibraryOnlyApplies(f core.Filter) bool { return f.CollectionMembers == 0 }

// RestrictToMonitored narrows f to the monitored catalogue keys. A nil or
// empty monitored list matches nothing, and an existing IncludeKeys is
// intersected rather than replaced.
func RestrictToMonitored(f core.Filter, monitored []core.RatingKey) core.Filter {
	keep := make(map[core.RatingKey]struct{}, len(monitored))
	for _, k := range monitored {
		keep[k] = struct{}{}
	}
	out := []core.RatingKey{}
	if f.IncludeKeys != nil {
		for _, k := range f.IncludeKeys {
			if _, ok := keep[k]; ok {
				out = append(out, k)
			}
		}
	} else {
		out = append(out, monitored...)
	}
	f.IncludeKeys = out
	return f
}

// MonitoredMembers reports which of keys are monitored.
func MonitoredMembers(keys, monitored []core.RatingKey) map[core.RatingKey]bool {
	keep := make(map[core.RatingKey]struct{}, len(monitored))
	for _, k := range monitored {
		keep[k] = struct{}{}
	}
	out := make(map[core.RatingKey]bool, len(keys))
	for _, k := range keys {
		_, out[k] = keep[k]
	}
	return out
}
