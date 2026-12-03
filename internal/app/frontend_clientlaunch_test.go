package app

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestResolveLaunchProblem(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		status                int
		code, message         string
		wantCode, wantMessage string
	}{
		{"valid", 422, "setup_required", " Open\n settings.\x00 ", "setup_required", "Open settings."},
		{"invalid code", 409, "Setup Required", "Open settings.", "", ""},
		{"missing message", 409, "setup_required", "", "", ""},
		{"server error", 500, "setup_required", "Open settings.", "", ""},
		{"long message", 409, "setup_required", strings.Repeat("é", 600), "setup_required", strings.Repeat("é", 512)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := json.Marshal(map[string]any{"error": map[string]string{"code": tc.code, "message": tc.message}})
			if err != nil {
				t.Fatal(err)
			}
			code, message := resolveLaunchProblem(plugins.Response{Status: tc.status, Body: body})
			if code != tc.wantCode || message != tc.wantMessage {
				t.Fatalf("got (%q, %q), want (%q, %q)", code, message, tc.wantCode, tc.wantMessage)
			}
		})
	}
}
