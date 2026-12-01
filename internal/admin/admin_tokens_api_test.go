package admin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

type staticOwnerSource struct {
	owner *core.User
}

func (s staticOwnerSource) Owner(context.Context) (*core.User, error) {
	if s.owner == nil {
		return nil, core.ErrUnauthorized
	}
	return s.owner, nil
}

func newAdminTokenTestHandler(t *testing.T, clock *time.Time) (*Handler, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	cfgStore, err := config.Open(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatalf("config.Open: %v", err)
	}
	if err := cfgStore.Update(func(c *config.Config) error {
		c.SetupComplete = true
		return nil
	}); err != nil {
		t.Fatalf("cfgStore.Update: %v", err)
	}
	db, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	owner := &core.User{ID: 1, Username: "owner", IsOwner: true}
	tokens, err := identity.NewAdminTokens(db, staticOwnerSource{owner: owner}, func() time.Time {
		return *clock
	})
	if err != nil {
		t.Fatalf("NewAdminTokens: %v", err)
	}

	h := NewHandler(Deps{
		Config:      cfgStore,
		AdminTokens: tokens,
		IsOwnerToken: func(_ context.Context, tok string) bool {
			return tok == "owner-session-token"
		},
	})
	return h, db
}

func TestAdminTokensLifecycleAndBearerAuth(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	h, db := newAdminTokenTestHandler(t, &now)

	// 1. Create an admin-scoped token using owner session token.
	createBody := `{"name":"CI automation","scope":"admin","expiresInDays":30}`
	req := httptest.NewRequest(http.MethodPost, "/ether/api/admin/tokens", strings.NewReader(createBody))
	req.Header.Set("Authorization", "Bearer owner-session-token")
	req.Header.Set("X-Ether-Request", "1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST /api/admin/tokens status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var created createAdminTokenResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if !strings.HasPrefix(created.Token, identity.AdminTokenPrefix) {
		t.Fatalf("expected token prefix %q, got %q", identity.AdminTokenPrefix, created.Token)
	}
	if created.TokenInfo.Name != "CI automation" || created.TokenInfo.Scope != "admin" {
		t.Fatalf("unexpected tokenInfo: %+v", created.TokenInfo)
	}
	if created.TokenInfo.Prefix != created.Token[:12] {
		t.Fatalf("expected prefix %q, got %q", created.Token[:12], created.TokenInfo.Prefix)
	}
	if created.TokenInfo.ExpiresAt == nil {
		t.Fatalf("expected expiresAt to be set")
	}

	// Verify raw token is NOT stored in SQLite (only hash).
	var storedHash string
	if err := db.QueryRow(`SELECT hash FROM identity_admin_tokens WHERE id = ?`, created.TokenInfo.ID).Scan(&storedHash); err != nil {
		t.Fatalf("query stored hash: %v", err)
	}
	if storedHash == created.Token || strings.Contains(storedHash, identity.AdminTokenPrefix) {
		t.Fatalf("raw token leaked into database hash column")
	}

	// 2. Use the newly created token via Authorization: Bearer <token> on GET /api/admin/tokens.
	now = now.Add(time.Minute)
	listReq := httptest.NewRequest(http.MethodGet, "/ether/api/admin/tokens", nil)
	listReq.Header.Set("Authorization", "Bearer "+created.Token)
	listRec := httptest.NewRecorder()
	h.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("GET /api/admin/tokens with bearer token status = %d, body = %s", listRec.Code, listRec.Body.String())
	}
	if strings.Contains(listRec.Body.String(), created.Token) {
		t.Fatalf("GET /api/admin/tokens must never return the raw token")
	}
	var listed []identity.AdminTokenInfo
	if err := json.Unmarshal(listRec.Body.Bytes(), &listed); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if len(listed) != 1 || listed[0].ID != created.TokenInfo.ID {
		t.Fatalf("unexpected listed tokens: %+v", listed)
	}
	if listed[0].LastUsed == nil {
		t.Fatalf("expected lastUsed to be populated after bearer auth")
	}

	// 3. Create a read-only token using the admin bearer token (without X-Ether-Request).
	readReq := httptest.NewRequest(http.MethodPost, "/ether/api/admin/tokens", bytes.NewBufferString(`{"name":"Metrics reader","scope":"read"}`))
	readReq.Header.Set("Authorization", "Bearer "+created.Token)
	readReq.Header.Set("Content-Type", "application/json")
	readRec := httptest.NewRecorder()
	h.ServeHTTP(readRec, readReq)
	if readRec.Code != http.StatusCreated {
		t.Fatalf("POST /api/admin/tokens with admin bearer status = %d, body = %s", readRec.Code, readRec.Body.String())
	}
	var readCreated createAdminTokenResponse
	if err := json.Unmarshal(readRec.Body.Bytes(), &readCreated); err != nil {
		t.Fatalf("decode read token response: %v", err)
	}

	// Read-only token can GET...
	roGet := httptest.NewRequest(http.MethodGet, "/ether/api/admin/tokens", nil)
	roGet.Header.Set("Authorization", "Bearer "+readCreated.Token)
	roGetRec := httptest.NewRecorder()
	h.ServeHTTP(roGetRec, roGet)
	if roGetRec.Code != http.StatusOK {
		t.Fatalf("read-only token GET status = %d", roGetRec.Code)
	}

	// ...but cannot mutate (POST).
	roPost := httptest.NewRequest(http.MethodPost, "/ether/api/admin/tokens", bytes.NewBufferString(`{"name":"Should fail"}`))
	roPost.Header.Set("Authorization", "Bearer "+readCreated.Token)
	roPost.Header.Set("Content-Type", "application/json")
	roPostRec := httptest.NewRecorder()
	h.ServeHTTP(roPostRec, roPost)
	if roPostRec.Code != http.StatusUnauthorized {
		t.Fatalf("read-only token POST status = %d, want 401", roPostRec.Code)
	}

	// 4. Revoke the first token.
	delReq := httptest.NewRequest(http.MethodDelete, "/ether/api/admin/tokens/"+strconv.FormatInt(created.TokenInfo.ID, 10), nil)
	delReq.Header.Set("Authorization", "Bearer owner-session-token")
	delReq.Header.Set("X-Ether-Request", "1")
	delRec := httptest.NewRecorder()
	h.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/admin/tokens/{id} status = %d, body = %s", delRec.Code, delRec.Body.String())
	}

	// Revoked token is immediately rejected.
	afterRevoke := httptest.NewRequest(http.MethodGet, "/ether/api/admin/tokens", nil)
	afterRevoke.Header.Set("Authorization", "Bearer "+created.Token)
	afterRevokeRec := httptest.NewRecorder()
	h.ServeHTTP(afterRevokeRec, afterRevoke)
	if afterRevokeRec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token status = %d, want 401", afterRevokeRec.Code)
	}

	// Revoking again returns 404.
	delAgain := httptest.NewRequest(http.MethodDelete, "/ether/api/admin/tokens/"+strconv.FormatInt(created.TokenInfo.ID, 10), nil)
	delAgain.Header.Set("Authorization", "Bearer owner-session-token")
	delAgain.Header.Set("X-Ether-Request", "1")
	delAgainRec := httptest.NewRecorder()
	h.ServeHTTP(delAgainRec, delAgain)
	if delAgainRec.Code != http.StatusNotFound {
		t.Fatalf("second DELETE status = %d, want 404", delAgainRec.Code)
	}
}

func TestAdminTokenExpiration(t *testing.T) {
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	h, _ := newAdminTokenTestHandler(t, &now)

	exp := now.Add(2 * time.Hour)
	body, _ := json.Marshal(createAdminTokenRequest{
		Name:      "Short lived",
		Scope:     "admin",
		ExpiresAt: &exp,
	})
	req := httptest.NewRequest(http.MethodPost, "/ether/api/admin/tokens", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer owner-session-token")
	req.Header.Set("X-Ether-Request", "1")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var created createAdminTokenResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &created)

	// Advance past expiration.
	now = exp.Add(time.Second)
	check := httptest.NewRequest(http.MethodGet, "/ether/api/admin/tokens", nil)
	check.Header.Set("Authorization", "Bearer "+created.Token)
	checkRec := httptest.NewRecorder()
	h.ServeHTTP(checkRec, check)
	if checkRec.Code != http.StatusUnauthorized {
		t.Fatalf("expired token status = %d, want 401", checkRec.Code)
	}
}
