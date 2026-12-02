package tvdb

import (
	"os"
	"strings"
)

// APIKeyEnv supplies the TheTVDB key for this process, so container and
// service deployments can keep it out of config.json. When set it takes
// precedence over the key saved in the console and is never written to
// config.json. Unset it to go back to the saved key.
const APIKeyEnv = "ETHER_TVDB_API_KEY"

// Where the effective TheTVDB key comes from, as the console reports it.
const (
	KeySourceEnvironment = "environment"
	KeySourceOwner       = "owner"
	KeySourceNone        = "none"
)

// EnvKey returns the trimmed ETHER_TVDB_API_KEY value, or "".
func EnvKey() string { return strings.TrimSpace(os.Getenv(APIKeyEnv)) }

// ResolveKey returns the environment key, else the saved key.
func ResolveKey(saved string) string {
	if key := EnvKey(); key != "" {
		return key
	}
	return strings.TrimSpace(saved)
}

// KeySource reports which key ResolveKey uses.
func KeySource(saved string) string {
	switch {
	case EnvKey() != "":
		return KeySourceEnvironment
	case strings.TrimSpace(saved) != "":
		return KeySourceOwner
	}
	return KeySourceNone
}
