package app

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

func TestSupportSecretsRedactTMDBEnvKey(t *testing.T) {
	t.Setenv(tmdb.APIKeyEnv, "env-tmdb-key")
	if !slices.Contains(supportSecrets(config.Config{}), "env-tmdb-key") {
		t.Fatal("support bundles would not redact ETHER_TMDB_API_KEY")
	}
}
