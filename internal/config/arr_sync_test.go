package config

import (
	"strings"
	"testing"
	"time"
)

func TestArrSyncResolveAPIKey(t *testing.T) {
	env := map[string]string{
		"SONARR_KEY": "super-secret-sonarr",
		"RADARR_KEY": "super-secret-radarr",
	}
	getenv := func(k string) string { return env[k] }

	cases := []struct {
		name string
		src  ArrSyncSource
		want string
	}{
		{
			name: "literal",
			src:  ArrSyncSource{APIKey: "literal-key"},
			want: "literal-key",
		},
		{
			name: "envRef takes precedence",
			src:  ArrSyncSource{APIKey: "ignored", EnvRef: "SONARR_KEY"},
			want: "super-secret-sonarr",
		},
		{
			name: "dollar brace env ref",
			src:  ArrSyncSource{APIKey: "${RADARR_KEY}"},
			want: "super-secret-radarr",
		},
		{
			name: "env colon prefix",
			src:  ArrSyncSource{APIKey: "env:SONARR_KEY"},
			want: "super-secret-sonarr",
		},
		{
			name: "missing env var returns empty",
			src:  ArrSyncSource{EnvRef: "MISSING_KEY"},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.src.ResolveAPIKey(getenv); got != tc.want {
				t.Fatalf("ResolveAPIKey() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestArrSyncEffectiveInterval(t *testing.T) {
	if got := (ArrSyncSource{}).EffectiveInterval(); got != 60*time.Minute {
		t.Fatalf("default interval = %v, want 60m", got)
	}
	if got := (ArrSyncSource{IntervalMinutes: 1}).EffectiveInterval(); got != 5*time.Minute {
		t.Fatalf("clamped min interval = %v, want 5m", got)
	}
	if got := (ArrSyncSource{IntervalMinutes: 5000}).EffectiveInterval(); got != 1440*time.Minute {
		t.Fatalf("clamped max interval = %v, want 1440m", got)
	}
	if got := (ArrSyncSource{IntervalMinutes: 30}).EffectiveInterval(); got != 30*time.Minute {
		t.Fatalf("explicit interval = %v, want 30m", got)
	}
}

func TestValidateArrSync(t *testing.T) {
	getenv := func(k string) string {
		if k == "SONARR_API_KEY" {
			return "secret-token-value"
		}
		return ""
	}

	valid := ArrSync{
		Sources: []ArrSyncSource{
			{
				ID:              "sonarr-main",
				Type:            "sonarr",
				URL:             "http://sonarr.lan:8989",
				EnvRef:          "SONARR_API_KEY",
				Enabled:         true,
				IntervalMinutes: 30,
				QualityProfile:  "1080p",
			},
		},
	}
	if err := ValidateArrSync(valid, getenv); err != nil {
		t.Fatalf("expected valid config, got: %v", err)
	}

	invalid := ArrSync{
		Sources: []ArrSyncSource{
			{
				ID:      "bad-type",
				Type:    "lidarr",
				URL:     "http://lidarr.lan:8686",
				APIKey:  "secret-should-not-leak",
				Enabled: true,
			},
			{
				ID:      "missing-key",
				Type:    "radarr",
				URL:     "http://radarr.lan:7878",
				Enabled: true,
			},
		},
	}
	err := ValidateArrSync(invalid, getenv)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if strings.Contains(err.Error(), "secret-should-not-leak") {
		t.Fatalf("validation error leaked secret: %v", err)
	}
}

func TestMergeArrSyncFromEnv(t *testing.T) {
	env := map[string]string{
		"ETHER_SONARR_URL":                   "http://sonarr.internal:8989/",
		"ETHER_SONARR_API_KEY":               "sonarr-secret",
		"ETHER_SONARR_SYNC_ENABLED":          "true",
		"ETHER_SONARR_SYNC_INTERVAL_MINUTES": "15",
		"ETHER_SONARR_QUALITY_PROFILE":       "2160p",
		"ETHER_RADARR_URL":                   "http://radarr.internal:7878",
		"ETHER_RADARR_API_KEY":               "radarr-secret",
		"ETHER_RADARR_SYNC_ENABLED":          "false",
	}
	getenv := func(k string) string { return env[k] }

	merged, err := MergeArrSyncFromEnv(ArrSync{}, getenv)
	if err != nil {
		t.Fatalf("MergeArrSyncFromEnv() error = %v", err)
	}
	if len(merged.Sources) != 2 {
		t.Fatalf("len(Sources) = %d, want 2", len(merged.Sources))
	}
	if merged.Sources[0].Type != "sonarr" || merged.Sources[0].URL != "http://sonarr.internal:8989" || merged.Sources[0].IntervalMinutes != 15 || !merged.Sources[0].Enabled || merged.Sources[0].EnvRef != "ETHER_SONARR_API_KEY" {
		t.Fatalf("unexpected sonarr source: %+v", merged.Sources[0])
	}
	if merged.Sources[1].Type != "radarr" || merged.Sources[1].Enabled {
		t.Fatalf("unexpected radarr source: %+v", merged.Sources[1])
	}
	if err := ValidateArrSync(merged, getenv); err != nil {
		t.Fatalf("ValidateArrSync(merged) error = %v", err)
	}
}
