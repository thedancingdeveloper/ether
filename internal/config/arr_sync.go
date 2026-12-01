package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultArrSyncIntervalMinutes = 60
	MinArrSyncIntervalMinutes     = 5
	MaxArrSyncIntervalMinutes     = 1440
)

// ArrSync configures optional ongoing synchronization of monitored titles from
// Sonarr and/or Radarr v3 instances into Ether's AIO Library.
type ArrSync struct {
	Sources []ArrSyncSource `json:"sources,omitempty"`
}

// ArrSyncSource declares one Sonarr or Radarr v3 sync source.
// APIKey may be a literal key or an environment variable reference using
// "${ENV_VAR}" or "env:ENV_VAR" syntax, or EnvRef may name the environment
// variable directly so GitOps manifests can keep secrets out of config.json.
type ArrSyncSource struct {
	ID              string `json:"id,omitempty"`
	Type            string `json:"type"`
	Name            string `json:"name,omitempty"`
	URL             string `json:"url"`
	APIKey          string `json:"apiKey,omitempty"`
	EnvRef          string `json:"envRef,omitempty"`
	Enabled         bool   `json:"enabled"`
	IntervalMinutes int    `json:"intervalMinutes,omitempty"`
	QualityProfile  string `json:"qualityProfile,omitempty"`
	QueueSearch     bool   `json:"queueSearch,omitempty"`
}

// EffectiveInterval returns the clamped sync interval for this source.
func (s ArrSyncSource) EffectiveInterval() time.Duration {
	mins := s.IntervalMinutes
	if mins <= 0 {
		mins = DefaultArrSyncIntervalMinutes
	}
	if mins < MinArrSyncIntervalMinutes {
		mins = MinArrSyncIntervalMinutes
	}
	if mins > MaxArrSyncIntervalMinutes {
		mins = MaxArrSyncIntervalMinutes
	}
	return time.Duration(mins) * time.Minute
}

// ResolveAPIKey returns the effective API key for this source, resolving EnvRef
// or "${VAR}" / "env:VAR" references via getenv (defaulting to os.Getenv).
// It never logs or returns the secret in errors.
func (s ArrSyncSource) ResolveAPIKey(getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	if ref := strings.TrimSpace(s.EnvRef); ref != "" {
		return strings.TrimSpace(getenv(ref))
	}
	raw := strings.TrimSpace(s.APIKey)
	if raw == "" {
		return ""
	}
	if strings.HasPrefix(raw, "env:") {
		name := strings.TrimSpace(strings.TrimPrefix(raw, "env:"))
		if name == "" {
			return ""
		}
		return strings.TrimSpace(getenv(name))
	}
	if strings.HasPrefix(raw, "${") && strings.HasSuffix(raw, "}") && len(raw) > 3 {
		name := strings.TrimSpace(raw[2 : len(raw)-1])
		if name == "" {
			return ""
		}
		return strings.TrimSpace(getenv(name))
	}
	return raw
}

// ValidateArrSyncSource validates a single declarative Arr sync source without
// ever including secret values in error messages.
func ValidateArrSyncSource(s ArrSyncSource, getenv func(string) string) error {
	appType := strings.ToLower(strings.TrimSpace(s.Type))
	if appType != "sonarr" && appType != "radarr" {
		return fmt.Errorf("arrSync source %q: type must be sonarr or radarr", s.ID)
	}
	rawURL := strings.TrimRight(strings.TrimSpace(s.URL), "/")
	if rawURL == "" {
		return fmt.Errorf("arrSync source %q: url is required", s.ID)
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("arrSync source %q: url must be a valid http(s) base URL without credentials, query, or fragment", s.ID)
	}
	if s.IntervalMinutes < 0 || s.IntervalMinutes > MaxArrSyncIntervalMinutes {
		return fmt.Errorf("arrSync source %q: intervalMinutes must be between 0 and %d", s.ID, MaxArrSyncIntervalMinutes)
	}
	if s.Enabled && s.ResolveAPIKey(getenv) == "" {
		return fmt.Errorf("arrSync source %q: apiKey or envRef is required when enabled", s.ID)
	}
	return nil
}

// ValidateArrSync validates all configured Arr sync sources.
func ValidateArrSync(cfg ArrSync, getenv func(string) string) error {
	var errs []error
	seenIDs := make(map[string]struct{}, len(cfg.Sources))
	for i, src := range cfg.Sources {
		if id := strings.TrimSpace(src.ID); id != "" {
			if _, dup := seenIDs[id]; dup {
				errs = append(errs, fmt.Errorf("arrSync source %d: duplicate id %q", i, id))
				continue
			}
			seenIDs[id] = struct{}{}
		}
		if err := ValidateArrSyncSource(src, getenv); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// MergeArrSyncFromEnv overlays declarative Arr sync sources from environment
// variables onto base. Supported env vars:
//   - ETHER_ARR_SYNC_SOURCES: JSON array of ArrSyncSource objects
//   - ETHER_SONARR_URL / ETHER_SONARR_API_KEY / ETHER_SONARR_SYNC_ENABLED /
//     ETHER_SONARR_SYNC_INTERVAL_MINUTES / ETHER_SONARR_QUALITY_PROFILE / ETHER_SONARR_QUEUE_SEARCH
//   - ETHER_RADARR_URL / ETHER_RADARR_API_KEY / ETHER_RADARR_SYNC_ENABLED /
//     ETHER_RADARR_SYNC_INTERVAL_MINUTES / ETHER_RADARR_QUALITY_PROFILE / ETHER_RADARR_QUEUE_SEARCH
func MergeArrSyncFromEnv(base ArrSync, getenv func(string) string) (ArrSync, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	out := ArrSync{
		Sources: append([]ArrSyncSource(nil), base.Sources...),
	}
	upsert := func(src ArrSyncSource) {
		src.Type = strings.ToLower(strings.TrimSpace(src.Type))
		src.URL = strings.TrimRight(strings.TrimSpace(src.URL), "/")
		if src.ID == "" {
			src.ID = "env-" + src.Type
		}
		for i := range out.Sources {
			if out.Sources[i].ID == src.ID || (out.Sources[i].Type == src.Type && strings.EqualFold(strings.TrimRight(out.Sources[i].URL, "/"), src.URL)) {
				out.Sources[i] = src
				return
			}
		}
		out.Sources = append(out.Sources, src)
	}

	if raw := strings.TrimSpace(getenv("ETHER_ARR_SYNC_SOURCES")); raw != "" {
		var envSources []ArrSyncSource
		if err := json.Unmarshal([]byte(raw), &envSources); err != nil {
			return ArrSync{}, fmt.Errorf("parse ETHER_ARR_SYNC_SOURCES: %w", err)
		}
		for _, src := range envSources {
			upsert(src)
		}
	}

	for _, appType := range []string{"sonarr", "radarr"} {
		prefix := "ETHER_" + strings.ToUpper(appType) + "_"
		rawURL := strings.TrimSpace(getenv(prefix + "URL"))
		if rawURL == "" {
			continue
		}
		src := ArrSyncSource{
			ID:             "env-" + appType,
			Type:           appType,
			Name:           strings.ToUpper(appType[:1]) + appType[1:],
			URL:            rawURL,
			EnvRef:         prefix + "API_KEY",
			Enabled:        parseEnvBool(getenv(prefix+"SYNC_ENABLED"), true),
			QualityProfile: strings.TrimSpace(getenv(prefix + "QUALITY_PROFILE")),
			QueueSearch:    parseEnvBool(getenv(prefix+"QUEUE_SEARCH"), true),
		}
		if minsStr := strings.TrimSpace(getenv(prefix + "SYNC_INTERVAL_MINUTES")); minsStr != "" {
			mins, err := strconv.Atoi(minsStr)
			if err != nil {
				return ArrSync{}, fmt.Errorf("parse %sSYNC_INTERVAL_MINUTES: %w", prefix, err)
			}
			src.IntervalMinutes = mins
		}
		upsert(src)
	}

	return out, nil
}

func parseEnvBool(raw string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		return def
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}
