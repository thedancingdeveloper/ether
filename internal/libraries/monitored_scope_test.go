package libraries

import (
	"reflect"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestRestrictToMonitored(t *testing.T) {
	mon := []core.RatingKey{3, 5, 9}
	got := RestrictToMonitored(core.Filter{}, mon)
	if !reflect.DeepEqual(got.IncludeKeys, mon) {
		t.Fatalf("IncludeKeys = %v, want %v", got.IncludeKeys, mon)
	}
	// No monitors must match nothing: non-nil and empty.
	got = RestrictToMonitored(core.Filter{}, nil)
	if got.IncludeKeys == nil || len(got.IncludeKeys) != 0 {
		t.Fatalf("empty monitors IncludeKeys = %#v, want non-nil empty", got.IncludeKeys)
	}
	// An existing restriction is intersected, never widened.
	got = RestrictToMonitored(core.Filter{IncludeKeys: []core.RatingKey{5, 7}}, mon)
	if !reflect.DeepEqual(got.IncludeKeys, []core.RatingKey{5}) {
		t.Fatalf("intersected IncludeKeys = %v", got.IncludeKeys)
	}
	got = RestrictToMonitored(core.Filter{IncludeKeys: []core.RatingKey{}}, mon)
	if got.IncludeKeys == nil || len(got.IncludeKeys) != 0 {
		t.Fatalf("empty existing IncludeKeys widened to %v", got.IncludeKeys)
	}
}

func TestMonitoredMembers(t *testing.T) {
	m := MonitoredMembers([]core.RatingKey{1, 3, 5}, []core.RatingKey{3})
	if m[1] || !m[3] || m[5] {
		t.Fatalf("members = %v", m)
	}
}

func TestLibraryOnlyApplies(t *testing.T) {
	if !LibraryOnlyApplies(core.Filter{}) {
		t.Fatal("catalogue filter must be narrowed")
	}
	if LibraryOnlyApplies(core.Filter{CollectionMembers: 4}) {
		t.Fatal("collection library must keep its own members")
	}
}
