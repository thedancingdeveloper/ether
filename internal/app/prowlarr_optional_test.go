package app

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
)

// Optional is the owner's setting alone: a Prowlarr sync never turns it on or
// off, whether the sync recorded a previous import or not.
func TestProwlarrSyncKeepsOwnerOptionalFlag(t *testing.T) {
	for _, tc := range []struct {
		name string
		prev *config.IndexerImport
	}{
		{"with previous import", &config.IndexerImport{Enabled: true}},
		{"without previous import", nil},
	} {
		for _, optional := range []bool{true, false} {
			old := config.Indexer{ID: "prowlarr-1", Enabled: true, Optional: optional, ProwlarrImport: tc.prev}
			fresh := config.Indexer{ID: "prowlarr-1", Enabled: true, Optional: !optional}
			if got := mergeProwlarrIndexer(old, fresh); got.Optional != optional {
				t.Fatalf("%s: Optional = %v after sync, want the owner's %v", tc.name, got.Optional, optional)
			}
		}
	}
}
