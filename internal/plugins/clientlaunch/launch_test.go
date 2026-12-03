package clientlaunch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type testResource struct{ *bytes.Reader }

func (testResource) Close() error { return nil }

func TestScopedPlayerAndStorage(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	allowed := true
	s := &Service{
		Root: t.TempDir(), Now: func() time.Time { return now },
		Check: func(context.Context, int64, string) (Access, error) {
			if allowed {
				return Access{}, nil
			}
			return Access{}, errors.New("revoked")
		},
		Open: func(context.Context, Access, Plan, string) (Resource, error) {
			return Resource{Reader: testResource{bytes.NewReader([]byte("abcdefgh"))}, MIME: "application/wasm"}, nil
		},
	}
	plan := Plan{
		Descriptor: json.RawMessage(`{"titleId":"sample-title","url":"{launch}/player/","untrusted":"</script><script>alert(1)</script>"}`),
		Script:     "player.js",
		Storage:    []StorageSpec{{Path: "sram", MaxBytes: 4}, {Path: "states", Slots: 2, MaxBytes: 8, Compatibility: "build-a"}},
	}
	issue := func(viewer int64, p Plan) string {
		t.Helper()
		body, err := s.Issue(viewer, "test-item", "sample-title", p, "https://ether.example/proxy", "https://ether.example", "https://vela.example")
		if err != nil {
			t.Fatal(err)
		}
		var reply launchResponse
		if err = json.Unmarshal(body, &reply); err != nil {
			t.Fatal(err)
		}
		if reply.Version != 1 || reply.TitleID != "sample-title" || !reply.ExpiresAt.Equal(now.Add(lifetime)) ||
			reply.Companion != nil || !strings.Contains(string(reply.Payload), reply.PlayerURL) {
			t.Fatalf("wrong launch envelope: %s", body)
		}
		playerURL, err := url.Parse(reply.PlayerURL)
		if err != nil || !strings.HasPrefix(playerURL.Path, "/proxy"+Prefix) {
			t.Fatalf("player URL %q", reply.PlayerURL)
		}
		return strings.TrimSuffix(strings.TrimPrefix(playerURL.Path, "/proxy"), "player/")
	}
	request := func(base, method, tail, body string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, base+tail, strings.NewReader(body))
		r.Header.Set("Origin", "null")
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	require := func(w *httptest.ResponseRecorder, status int) {
		t.Helper()
		if w.Code != status {
			t.Fatalf("got %d, want %d: %s", w.Code, status, w.Body.String())
		}
	}
	base := issue(1, plan)
	w := request(base, http.MethodGet, "player/", "", nil)
	require(w, 200)
	if w.Header().Get("Cache-Control") != "private, no-store" ||
		!strings.Contains(w.Header().Get("Content-Security-Policy"), "sandbox allow-scripts") ||
		!strings.Contains(w.Header().Get("Content-Security-Policy"), "frame-ancestors https://vela.example") ||
		!strings.Contains(w.Header().Get("Content-Security-Policy"), "wss://ether.example/proxy/vela/v0/launch/ blob:") ||
		!strings.Contains(w.Body.String(), `window.ETHER_LAUNCH = {"expiresAt"`) ||
		strings.Contains(w.Body.String(), "<script>alert") {
		t.Fatalf("unsafe player shell: %s", w.Body.String())
	}
	w = request(base, http.MethodGet, "data/core.wasm", "", map[string]string{"Range": "bytes=2-4"})
	require(w, 206)
	if w.Body.String() != "cde" || w.Header().Get("Content-Type") != "application/wasm" || w.Header().Get("Access-Control-Allow-Origin") != "null" {
		t.Fatalf("bad range response: %s %v", w.Body.String(), w.Header())
	}
	w = request(base, http.MethodOptions, "sram", "", nil)
	require(w, 204)
	if !strings.Contains(w.Header().Get("Access-Control-Allow-Headers"), "If-Match") {
		t.Fatal("preflight omits write preconditions")
	}
	media := map[string]string{"Content-Type": "application/octet-stream"}
	w = request(base, http.MethodPut, "sram", "save", map[string]string{"Content-Type": media["Content-Type"], "If-None-Match": "*"})
	require(w, 204)
	rev := w.Header().Get("ETag")
	w = request(issue(1, plan), http.MethodGet, "sram", "", nil)
	require(w, 200)
	if w.Body.String() != "save" || rev == "" || w.Header().Get("ETag") != rev ||
		w.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatal("same viewer did not get saved revision")
	}
	require(request(issue(2, plan), http.MethodGet, "sram", "", nil), 404)
	require(request(base, http.MethodPut, "sram", "new", map[string]string{"Content-Type": media["Content-Type"], "If-None-Match": "*"}), 412)
	require(request(base, http.MethodPut, "sram", "large", media), 413)
	require(request(base, http.MethodDelete, "sram", "", map[string]string{"If-Match": "\"stale\""}), 412)
	require(request(base, http.MethodDelete, "sram", "", map[string]string{"If-Match": rev}), 204)
	require(request(base, http.MethodGet, "sram", "", nil), 404)
	require(request(base, http.MethodPut, "states/1", "state", media), 409)
	require(request(base, http.MethodPut, "states/1", "state", map[string]string{"Content-Type": media["Content-Type"], "X-Ether-State-Compatibility": "build-a"}), 204)
	require(request(base, http.MethodGet, "states/0", "", nil), 404)
	w = request(base, http.MethodGet, "states", "", nil)
	require(w, 200)
	if !strings.Contains(w.Body.String(), `"compatibilityKey":"build-a"`) {
		t.Fatal(w.Body.String())
	}
	incompatible := plan
	incompatible.Storage = []StorageSpec{{Path: "states", Slots: 2, MaxBytes: 8, Compatibility: "build-b"}}
	require(request(issue(1, incompatible), http.MethodGet, "states/1", "", nil), 409)
	allowed = false
	now = now.Add(accessTTL)
	require(request(base, http.MethodGet, "player/", "", nil), 404)
	allowed = true
	now = now.Add(lifetime)
	require(request(base, http.MethodGet, "player/", "", nil), 404)
}
