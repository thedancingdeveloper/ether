package admin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
)

func TestAdminDefaultAIProviderFlowAndStickiness(t *testing.T) {
	t.Setenv(config.AIBaseURLEnv, "http://ai-gateway.internal/v1")
	t.Setenv(config.AIAPIKeyEnv, "sk-env-ai-secret")
	t.Setenv(config.AIAPIKeyFileEnv, "")
	t.Setenv(config.AIModelEnv, "env-default-model")

	dir := t.TempDir()
	store, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update(func(c *config.Config) error {
		c.Plex.Token = ownerToken
		c.Plex.Claimed = true
		c.Plex.OwnerUsername = "alice"
		c.SetupComplete = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	ownerReq := func(method, target, body string) *http.Request {
		r := req(method, target, body)
		r.Header.Set("X-Plex-Token", ownerToken)
		return r
	}

	var tested config.LLM
	h := admin.NewHandler(admin.Deps{
		Config:       store,
		IsOwnerToken: storedOwner(store),
		TestLLM: func(_ context.Context, c config.LLM) error {
			tested = c
			return nil
		},
	})

	type llmSection struct {
		Value config.LLM `json:"value"`
	}

	// 1. GET /api/config/llm reports Built in without leaking env URL, key or model.
	var sec llmSection
	rec := serve(h, ownerReq(http.MethodGet, "/ether/api/config/llm", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET llm: %d %s", rec.Code, rec.Body)
	}
	decode(t, rec, &sec)
	if !sec.Value.Enabled || !sec.Value.BuiltIn || sec.Value.BaseURL != "" || sec.Value.APIKey != "" || sec.Value.Model != "" {
		t.Fatalf("unexpected built-in GET llm: %+v", sec.Value)
	}
	if sec.Value.OwnerConfigured || sec.Value.DefaultApplied {
		t.Fatalf("internal bookkeeping flags leaked to API: %+v", sec.Value)
	}

	// 2. POST /api/test/llm tests the effective built-in endpoint when fields are empty.
	rec = serve(h, ownerReq(http.MethodPost, "/ether/api/test/llm", `{"enabled":true,"builtIn":true,"provider":"","baseUrl":"","apiKey":"","model":""}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST test/llm built-in: %d %s", rec.Code, rec.Body)
	}
	if tested.BaseURL != "http://ai-gateway.internal/v1" || tested.APIKey != "sk-env-ai-secret" || tested.Model != "env-default-model" {
		t.Fatalf("test/llm did not use effective built-in config: %+v", tested)
	}

	// 3. Editing speech-to-text alone preserves the built-in default.
	rec = serve(h, ownerReq(http.MethodPut, "/ether/api/config/llm", `{"enabled":true,"builtIn":true,"provider":"","baseUrl":"","apiKey":"","model":"","speechBaseUrl":"http://whisper.lan:1234/v1","speechModel":"whisper-1"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT llm speech-only: %d %s", rec.Code, rec.Body)
	}
	sec = llmSection{}
	decode(t, rec, &sec)
	if !sec.Value.Enabled || !sec.Value.BuiltIn || sec.Value.SpeechModel != "whisper-1" {
		t.Fatalf("speech-only edit broke built-in: %+v", sec.Value)
	}
	if !store.Get().LLM.UsingBuiltIn() {
		t.Fatal("speech-only edit unexpectedly cleared built-in state")
	}

	// 4. Full-config round-trip editing another section preserves built-in.
	var full struct {
		Config config.Config `json:"config"`
	}
	rec = serve(h, ownerReq(http.MethodGet, "/ether/api/config", ""))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET config: %d %s", rec.Code, rec.Body)
	}
	decode(t, rec, &full)
	full.Config.Server.FriendlyName = "Renamed"
	fullBody, _ := json.Marshal(full)
	rec = serve(h, ownerReq(http.MethodPut, "/ether/api/config", string(fullBody)))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT full config: %d %s", rec.Code, rec.Body)
	}
	if !store.Get().LLM.UsingBuiltIn() {
		t.Fatal("unrelated full-config save cleared built-in AI")
	}

	// 5. Owner switches AI off -> OwnerConfigured recorded, sticks across restart.
	rec = serve(h, ownerReq(http.MethodPut, "/ether/api/config/llm", `{"enabled":false}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT llm disable: %d %s", rec.Code, rec.Body)
	}
	sec = llmSection{}
	decode(t, rec, &sec)
	if sec.Value.Enabled || sec.Value.BuiltIn {
		t.Fatalf("disable did not clear builtIn: %+v", sec.Value)
	}
	if !store.Get().LLM.OwnerConfigured || store.Get().LLM.UsingBuiltIn() {
		t.Fatalf("disable did not record OwnerConfigured: %+v", store.Get().LLM)
	}

	// Client cannot spoof builtIn or unset OwnerConfigured.
	rec = serve(h, ownerReq(http.MethodPut, "/ether/api/config/llm", `{"enabled":false,"ownerConfigured":false,"builtIn":true}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT spoof attempt: %d %s", rec.Code, rec.Body)
	}
	if !store.Get().LLM.OwnerConfigured || store.Get().LLM.UsingBuiltIn() {
		t.Fatalf("client reset OwnerConfigured: %+v", store.Get().LLM)
	}

	// Restart (re-open store from disk with same env vars).
	reopened, err := config.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Get().LLM.UsingBuiltIn() || reopened.Get().LLM.Effective().Enabled {
		t.Fatalf("reopened store re-applied default AI: %+v", reopened.Get().LLM)
	}

	// 6. Owner switches to own provider, then clears it -> stays cleared.
	h2 := admin.NewHandler(admin.Deps{Config: reopened, IsOwnerToken: storedOwner(reopened)})
	rec = serve(h2, ownerReq(http.MethodPut, "/ether/api/config/llm", `{"enabled":true,"provider":"openai","apiKey":"sk-owner","model":"gpt-4o"}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT owner provider: %d %s", rec.Code, rec.Body)
	}
	if got := reopened.Get().LLM; got.UsingBuiltIn() || got.Provider != "openai" || got.Model != "gpt-4o" {
		t.Fatalf("owner provider not saved: %+v", got)
	}
	rec = serve(h2, ownerReq(http.MethodPut, "/ether/api/config/llm", `{"enabled":false,"provider":"","baseUrl":"","apiKey":"","model":""}`))
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT clear llm: %d %s", rec.Code, rec.Body)
	}
	reopenedAgain, err := config.Open(filepath.Dir(reopened.Path()))
	if err != nil {
		t.Fatal(err)
	}
	if reopenedAgain.Get().LLM.UsingBuiltIn() || reopenedAgain.Get().LLM.Effective().Enabled {
		t.Fatalf("clearing owner LLM fell back to env default: %+v", reopenedAgain.Get().LLM)
	}
}
