package adapters

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestGuideNetworkPolicyForNativeStremioPlugin(t *testing.T) {
	ctx := t.Context()
	mgr, err := plugins.New(plugins.Deps{DB: store.OpenTest(t)})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := mgr.PreviewInstall(ctx, plugins.Source{
		Kind: "studio",
		Manifest: []byte(`{"id":"org.example.guide","version":"1.0.0","name":"Example guide","ether":{
			"protocol":1,"kind":"livetv_source","summary":"Guide fixture","stremio":true,"runtime":{"kind":"hosted","entry":"plugin.js"}
		}}`),
		Files: map[string][]byte{"plugin.js": []byte("function handle() { return { status: 404 }; }")},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := mgr.Install(ctx, preview, plugins.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	kind := channelSourceKind{mgr: mgr, pluginID: rec.ID}
	if kind.stremioAddon(ctx) {
		t.Fatal("native plugin used add-on channel import")
	}
	_, err = kind.addonXMLTV(ctx, nil, rec, livetv.Source{}, nil, "https://guide.example/guide.xml")
	if !errors.Is(err, plugins.ErrPermissionDenied) {
		t.Fatalf("expected host permission denial, got %v", err)
	}
}
