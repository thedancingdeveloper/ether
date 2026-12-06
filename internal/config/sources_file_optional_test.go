package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSourcesFileIndexerOptional(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  string
		want bool
	}{
		{"omitted is mandatory", ``, false},
		{"false is mandatory", `,"optional":false`, false},
		{"true is optional", `,"optional":true`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sources.json")
			body := `{"indexers":[{"id":"i1","name":"Mounted","url":"https://indexer.example.com","apiKey":"k"` + tc.row + `}]}`
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := readSourcesFile(path)
			if err != nil {
				t.Fatalf("readSourcesFile: %v", err)
			}
			if len(cfg.Indexers) != 1 || cfg.Indexers[0].Optional != tc.want {
				t.Fatalf("indexers = %+v, want Optional %v", cfg.Indexers, tc.want)
			}
		})
	}
}
