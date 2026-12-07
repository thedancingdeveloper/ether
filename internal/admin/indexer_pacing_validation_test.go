package admin_test

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
)

func TestIndexerMaxRequestsPerMinuteValidation(t *testing.T) {
	type tcase struct {
		n       int
		invalid bool
	}
	cases := []tcase{
		{-1, true}, {0, false}, {1, false}, {60, false}, {600, false}, {601, true},
	}
	for _, tc := range cases {
		c := config.Defaults(t.TempDir())
		c.Indexers = []config.Indexer{{ID: "ix1", Name: "ix1", URL: "http://127.0.0.1:1", MaxRequestsPerMinute: tc.n}}
		found := false
		for _, e := range admin.ValidateConfig(c) {
			if e.Field == "indexers[0].maxRequestsPerMinute" {
				found = true
			}
		}
		if found != tc.invalid {
			t.Fatalf("n=%d: invalid=%v", tc.n, found)
		}
	}
}
