package vela

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/clientnet"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type launchTestHost struct {
	calls   int
	origin  clientnet.RequestOrigin
	parent  string
	intent  frontend.ClientLaunchIntent
	problem bool
}

func (s *launchTestHost) Scoped(path string) bool { return strings.HasPrefix(path, "/vela/v0/launch/") }
func (s *launchTestHost) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusNoContent)
}
func (s *launchTestHost) Launch(_ context.Context, _ *frontend.Viewer, _ frontend.RatingKey, titleID string, origin clientnet.RequestOrigin, parent string, intent frontend.ClientLaunchIntent) (json.RawMessage, int, string, string) {
	s.calls++
	s.origin = origin
	s.parent = parent
	s.intent = intent
	if s.problem {
		return nil, 409, "setup_required", "Add the required file."
	}
	result, _ := json.Marshal(map[string]string{"titleId": titleID})
	return result, 200, "", ""
}

func TestClientLaunchUsesTitleAuthAndPreservesProxyPrefix(t *testing.T) {
	titleKey := core.PluginKey(1)
	backend := &launchTestHost{}
	inst, err := (Frontend{ReplayKey: make([]byte, 32)}).Mount(t.Context(), frontend.Host{
		Identity: identityFake{},
		Sessions: frontendtest.Sessions{},
		Experience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			if req.Key != titleKey {
				return frontend.ItemDetail{}, core.ErrNotFound
			}
			return frontend.ItemDetail{Title: core.Title{Key: titleKey}}, nil
		}},
		ClientLaunch: backend,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	request := func(auth, origin, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "http://internal/vela/v0/titles/"+ids.RatingKeyGUID(titleKey)+"/launch", strings.NewReader(body))
		r.RemoteAddr = "127.0.0.1:5000"
		r.Header.Set("X-Forwarded-Proto", "https")
		r.Header.Set("X-Forwarded-Host", "ether.example")
		r.Header.Set("X-Forwarded-Prefix", "/prefix")
		r.Header.Set("Authorization", auth)
		r.Header.Set("X-Vela-Device-Id", "dev1")
		r.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	if w := request("", "https://vela.example", `{}`); w.Code != 401 || backend.calls != 0 {
		t.Fatalf("anonymous launch: %d", w.Code)
	}
	if w := request("Bearer tok", "https://vela.example", `{"parentOrigin":"https://wrong.example"}`); w.Code != 400 || backend.calls != 0 {
		t.Fatalf("invalid parent: %d", w.Code)
	}
	w := request("Bearer tok", "https://vela.example", `{"parentOrigin":"https://vela.example"}`)
	if w.Code != 200 || backend.calls != 1 || backend.intent != frontend.LaunchPlay || backend.parent != "https://vela.example" || backend.origin.BaseURL("") != "https://ether.example/prefix" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("launch response: HTTP %d, origin %+v, parent %s", w.Code, backend.origin, backend.parent)
	}
	if w := request("Bearer tok", "vela-app://app", `{"parentOrigin":"vela-app://app"}`); w.Code != http.StatusOK || backend.parent != "vela-app://app" {
		t.Fatalf("desktop did not launch: HTTP %d", w.Code)
	}
	if w := request("Bearer tok", "vela-app://elsewhere", `{"parentOrigin":"vela-app://elsewhere"}`); w.Code != http.StatusBadRequest {
		t.Fatalf("unexpected custom frame parent accepted: HTTP %d", w.Code)
	}
	if w := request("Bearer tok", "https://vela.example", `{"intent":"prefetch"}`); w.Code != http.StatusOK || backend.intent != frontend.LaunchPrefetch {
		t.Fatalf("prefetch intent: HTTP %d, %q", w.Code, backend.intent)
	}
	calls := backend.calls
	if w := request("Bearer tok", "https://vela.example", `{"intent":"unknown"}`); w.Code != http.StatusBadRequest || backend.calls != calls {
		t.Fatalf("unknown intent: HTTP %d", w.Code)
	}
	backend.problem = true
	w = request("Bearer tok", "https://vela.example", `{"parentOrigin":"https://vela.example"}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"message":"Add the required file."`) || !strings.Contains(w.Body.String(), `"code":"setup_required"`) {
		t.Fatalf("launch problem: HTTP %d, %s", w.Code, w.Body.String())
	}

}
