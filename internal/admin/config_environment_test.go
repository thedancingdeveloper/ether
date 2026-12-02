package admin_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

func TestEnvironmentLocksPreserveSavedSettings(t *testing.T) {
	t.Setenv(tmdb.APIKeyEnv, "env-tmdb")
	t.Setenv(tvdb.APIKeyEnv, "env-tvdb")
	t.Setenv(config.TrustedProxiesEnv, "10.42.0.1")
	store := newStore(t, func(c *config.Config) {
		seededConfig(c)
		c.Catalog.TVDBKey = "saved-tvdb"
		c.Server.TrustedProxyCIDRs = []string{"192.168.0.1"}
	})
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store)})
	for _, tc := range []struct {
		section, field, variable string
		value                    any
	}{
		{"catalog", "tmdbKey", tmdb.APIKeyEnv, ""},
		{"catalog", "tvdbKey", tvdb.APIKeyEnv, "other"},
		{"server", "trustedProxyCIDRs", config.TrustedProxiesEnv, []string{"192.168.0.2"}},
	} {
		t.Run(tc.variable, func(t *testing.T) {
			patch, _ := json.Marshal(map[string]any{tc.field: tc.value})
			target := "/ether/api/config"
			assertLocked := func(method, path, body string) {
				t.Helper()
				rec := serve(h, req(method, path, body))
				var result struct {
					Error struct{ Fields []admin.FieldError }
				}
				decode(t, rec, &result)
				fields := result.Error.Fields
				if rec.Code != http.StatusBadRequest || len(fields) != 1 ||
					fields[0].Field != tc.section+"."+tc.field ||
					fields[0].Message != "set by environment ("+tc.variable+")" {
					t.Fatalf("expected field lock, got %d %s", rec.Code, rec.Body)
				}
			}
			assertLocked(http.MethodPatch, target+"/"+tc.section, string(patch))
			var env struct{ Config map[string]json.RawMessage }
			decode(t, serve(h, req(http.MethodGet, target, "")), &env)
			env.Config[tc.section] = mustReplace(t, env.Config[tc.section], tc.field, tc.value)
			body, _ := json.Marshal(env.Config)
			assertLocked(http.MethodPut, target, string(body))
		})
	}
	rec := serve(h, req(http.MethodPatch, "/ether/api/config/catalog", `{"minVotes":42,"tmdbDisabled":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("unrelated edits should work: %d %s", rec.Code, rec.Body)
	}
	got := store.Get()
	if got.Catalog.TMDBKey != "tmdb-key" || got.Catalog.TVDBKey != "saved-tvdb" ||
		len(got.Server.TrustedProxyCIDRs) != 1 || got.Server.TrustedProxyCIDRs[0] != "192.168.0.1" ||
		got.Catalog.MinVotes != 42 || !got.Catalog.TMDBDisabled {
		t.Fatal("saved fallbacks or editable settings changed unexpectedly")
	}
}
