package admin_test

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/operatorpolicy"
)

func TestSourcesFileConsoleRoundTrip(t *testing.T) {
	dir := t.TempDir()
	open := func() *config.Store {
		t.Helper()
		store, err := config.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	saved := open()
	if err := saved.Update(func(c *config.Config) error {
		seededConfig(c)
		c.Debrid.Providers = []config.DebridProvider{{ID: "account", Name: "Saved debrid", Kind: "torbox", APIKey: "saved-key"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ETHER_TEST_NEWS_PASSWORD", "mounted-\"news-password")
	write("account.key", "mounted-debrid-key\r\n")
	path := write("sources.json", `{
		"usenet":{"providers":[{"id":"p1","name":"Mounted news","host":"file.example.com","port":563,"tls":true,"password":"${ETHER_TEST_NEWS_PASSWORD}","connections":10,"priority":15}]},
		"debrid":{"providers":[{"id":"account","name":"Mounted debrid","kind":"torbox","apiKeyFile":"account.key","priority":20}]},
		"indexers":[{"id":"i1","name":"Mounted indexer","url":"https://file.example.com?apikey=mounted-url-key","apiKey":"mounted-indexer-key","priority":30},{"id":"torrent","name":"Mounted Torznab","url":"https://torrent.example.com","protocol":"torrent","priority":40}]
	}`)
	t.Setenv(config.SourcesFileEnv, path)
	store := open()
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
	bootReq := req(http.MethodGet, "/ether/api/bootstrap", "")
	bootReq.Header.Set("Authorization", "Bearer "+ownerToken)
	boot := serve(h, bootReq)
	if !strings.Contains(boot.Body.String(), `"sourcesFile":{"usenet":["p1"],"debrid":["account"],"indexers":["i1","torrent"]}`) {
		t.Fatal("bootstrap did not identify mounted rows")
	}
	before := store.Get()
	for _, p := range before.Usenet.Providers {
		if p.ID == "p1" && p.Password != "mounted-\"news-password" {
			t.Fatal("environment password was not resolved")
		}
	}
	if before.Debrid.Providers[0].APIKey != "mounted-debrid-key" {
		t.Fatal("secret file was not resolved")
	}
	target := "/ether/api/config"
	response := serve(h, req(http.MethodGet, target, ""))
	var envelope struct{ Config map[string]json.RawMessage }
	decode(t, response, &envelope)
	if strings.Contains(response.Body.String(), "mounted-indexer-key") || strings.Contains(response.Body.String(), "mounted-debrid-key") || strings.Contains(response.Body.String(), "news-password") || strings.Contains(response.Body.String(), "mounted-url-key") {
		t.Fatal("console exposed a mounted credential")
	}
	for section, body := range map[string]string{
		"/usenet": `{"providers":[]}`, "/debrid": `{"providers":[]}`, "/indexers": `[]`,
	} {
		rec := serve(h, req(http.MethodPut, target+section, body))
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "set by the sources file") {
			t.Fatalf("%s lock response: %d %s", section, rec.Code, rec.Body)
		}
	}
	// Echo the redacted rows unchanged alongside a real edit, as the console does.
	envelope.Config["debrid"] = mustReplace(t, envelope.Config["debrid"], "cachedOnly", true)
	body, err := json.Marshal(envelope.Config)
	if err != nil {
		t.Fatal(err)
	}
	rec := serve(h, req(http.MethodPut, target, string(body)))
	if rec.Code != http.StatusOK {
		t.Fatalf("console save failed: %d %s", rec.Code, rec.Body)
	}
	restarted := open().Get()
	if !restarted.Debrid.CachedOnly || !reflect.DeepEqual(restarted.Indexers, before.Indexers) {
		t.Fatal("restart did not retain declarations and the unrelated edit")
	}
	t.Setenv(config.SourcesFileEnv, "")
	restored := open().Get()
	original := saved.Get()
	if !reflect.DeepEqual(restored.Indexers, original.Indexers) ||
		!reflect.DeepEqual(restored.Usenet.Providers, original.Usenet.Providers) ||
		!reflect.DeepEqual(restored.Debrid.Providers, original.Debrid.Providers) {
		t.Fatal("removing the file did not restore the saved source lists exactly")
	}
	t.Setenv(config.SourcesFileEnv, path)
	t.Setenv(operatorpolicy.FileEnv, write("policy.json", `{"lock":{"usenet.providers":[]}}`))
	if _, err := config.Open(dir); err == nil || !strings.Contains(err.Error(), "usenet.providers conflicts") {
		t.Fatalf("competing whole-list lock did not fail at startup: %v", err)
	}
}
