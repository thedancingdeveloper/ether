package app

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestIndexerOrderListsBothKindsInSearchOrder(t *testing.T) {
	source := func(id, name string, enabled bool) plugins.Record {
		return plugins.Record{ID: id, Name: name, Enabled: enabled, Manifest: plugins.Manifest{ID: id, Name: name, Ether: &plugins.EtherBlock{
			Kind: plugins.KindSource, Capabilities: []plugins.Capability{plugins.CapStreamSource},
			Contributes: plugins.Contributes{Source: &plugins.SourceMeta{Class: "direct", Abilities: []string{"file"}}},
		}}}
	}
	recs := []plugins.Record{
		source("org.easynews", "Easynews", true),
		source("org.folders", "Local folders", false),
		{ID: "org.theme", Name: "Theme", Enabled: true, Manifest: plugins.Manifest{Ether: &plugins.EtherBlock{Kind: plugins.KindExtension}}},
	}
	cfg := config.Config{Indexers: []config.Indexer{{ID: "b", Priority: 2}, {ID: "a", Priority: 0}}}
	got := indexerOrder(cfg, recs)
	if want := []string{"a", "b", "plugin:org.easynews", "plugin:org.folders"}; !slices.Equal(got.Order, want) {
		t.Fatalf("upgrade order = %v, want %v", got.Order, want)
	}
	if len(got.Plugins) != 2 || got.Plugins[0].Placed || !got.Plugins[0].Enabled || got.Plugins[1].Enabled || got.Plugins[1].PluginEnabled {
		t.Fatalf("plugin rows = %+v", got.Plugins)
	}
	if got.Plugins[0].Class != "direct" || !slices.Equal(got.Plugins[0].Abilities, []string{"file"}) {
		t.Fatalf("source declaration not passed through: %+v", got.Plugins[0])
	}
	if err := cfg.SetIndexerOrder([]string{"plugin:org.folders", "a", "plugin:org.easynews", "b"}); err != nil {
		t.Fatal(err)
	}
	got = indexerOrder(cfg, recs)
	if want := []string{"plugin:org.folders", "a", "plugin:org.easynews", "b"}; !slices.Equal(got.Order, want) {
		t.Fatalf("saved order = %v, want %v", got.Order, want)
	}
	if !got.Plugins[0].Placed || got.Plugins[0].Plugin != "org.folders" {
		t.Fatalf("plugin rows = %+v", got.Plugins)
	}
}
