package mediabrowser

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type embyFacetAllocator struct{}

func (embyFacetAllocator) Compact(_ context.Context, surface, kind, ref string) (int32, error) {
	if surface == "emby" && kind == "facet-named" && ref == "genre:Drama" {
		return 7, nil
	}
	if surface == "emby" && kind == "facet-named" && ref == "studio:Syncopy" {
		return 9, nil
	}
	return 0, errors.New("unknown")
}
func (embyFacetAllocator) Resolve(_ context.Context, surface, kind string, id int32) (string, error) {
	if surface == "emby" && kind == "facet-named" && id == 7 {
		return "genre:Drama", nil
	}
	if surface == "emby" && kind == "facet-named" && id == 9 {
		return "studio:Syncopy", nil
	}
	return "", errors.New("unknown")
}

type namedFacetExperience struct {
	frontendtest.Experience
	lookup func(*frontend.Viewer, string, string) (frontend.FacetValue, error)
}

func (e namedFacetExperience) LookupNamedFacet(_ context.Context, viewer *frontend.Viewer, _, kind, name string) (frontend.FacetValue, error) {
	return e.lookup(viewer, kind, name)
}

func TestEmbyNumericFacetFiltersRemainViewerAuthorized(t *testing.T) {
	viewer := &frontend.Viewer{ID: 1}
	calls := 0
	experience := namedFacetExperience{lookup: func(v *frontend.Viewer, kind, name string) (core.FacetValue, error) {
		calls++
		if v != viewer || kind != "genre" || name != "Drama" {
			return core.FacetValue{}, errors.New("denied")
		}
		return core.FacetValue{Key: "Drama"}, nil
	}}
	i := &instance{protocol: "emby", host: frontend.Host{Experience: experience, IDs: ids.Codecs{Allocator: embyFacetAllocator{}}}}
	q := frontend.ItemQuery{}
	if err := i.resolveFilters(httptest.NewRequest("GET", "/Items?GenreIds=7", nil), viewer, &q); err != nil || calls != 1 || len(q.Filter.Genres) != 1 || q.Filter.Genres[0] != "Drama" {
		t.Fatalf("query %#v, calls %d, error %v", q, calls, err)
	}
	if err := i.resolveFilters(httptest.NewRequest("GET", "/Items?GenreIds=8", nil), viewer, &q); err == nil || calls != 1 {
		t.Fatalf("unknown ID accepted, calls %d, error %v", calls, err)
	}
	other := &frontend.Viewer{ID: 2}
	if err := i.resolveFilters(httptest.NewRequest("GET", "/Items?GenreIds=7", nil), other, &q); err == nil || calls != 2 {
		t.Fatalf("viewer authorization bypassed, calls %d, error %v", calls, err)
	}
}

func TestEmbyNamedFacetNumbersNameOneKind(t *testing.T) {
	i := &instance{protocol: "emby", host: frontend.Host{IDs: ids.Codecs{Allocator: embyFacetAllocator{}}}}
	ctx := context.Background()
	if n, err := i.embyFacetNumber(ctx, "studio", "Syncopy"); err != nil || n != 9 {
		t.Fatalf("studio wire id = %v, %v", n, err)
	}
	if kind, name, err := i.embyFacetRef(ctx, "9"); err != nil || kind != "studio" || name != "Syncopy" {
		t.Fatalf("studio 9 = %q %q, %v", kind, name, err)
	}
	for _, request := range []string{"/Items?StudioIds=7", "/Items?GenreIds=9"} {
		if err := i.resolveFilters(httptest.NewRequest("GET", request, nil), &frontend.Viewer{ID: 1}, &frontend.ItemQuery{}); err == nil {
			t.Fatalf("accepted the wrong facet kind for %s", request)
		}
	}
}
