package admin

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/identity"
)

// AdminTokenStore manages scoped owner admin API tokens.
type AdminTokenStore interface {
	Create(ctx context.Context, name, scope string, expiresAt *time.Time) (identity.AdminTokenInfo, string, error)
	List(ctx context.Context) ([]identity.AdminTokenInfo, error)
	Revoke(ctx context.Context, id int64) error
	Resolve(ctx context.Context, credential string) (*core.User, identity.AdminTokenInfo, error)
}

type createAdminTokenRequest struct {
	Name          string     `json:"name"`
	Scope         string     `json:"scope,omitempty"`
	ExpiresAt     *time.Time `json:"expiresAt,omitempty"`
	ExpiresInDays int        `json:"expiresInDays,omitempty"`
}

type createAdminTokenResponse struct {
	Token     string                  `json:"token"`
	TokenInfo identity.AdminTokenInfo `json:"tokenInfo"`
}

func (h *Handler) handleListAdminTokens(w http.ResponseWriter, r *http.Request) {
	if h.deps.AdminTokens == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Admin API tokens are unavailable")
		return
	}
	tokens, err := h.deps.AdminTokens.List(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "admin_tokens_error", "Could not list admin API tokens")
		return
	}
	writeJSON(w, http.StatusOK, tokens)
}

func (h *Handler) handleCreateAdminToken(w http.ResponseWriter, r *http.Request) {
	if h.deps.AdminTokens == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Admin API tokens are unavailable")
		return
	}
	var req createAdminTokenRequest
	if err := decodeJSON(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "Invalid request body")
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "invalid_name", "Token name is required")
		return
	}
	scope := strings.TrimSpace(req.Scope)
	if scope == "" {
		scope = "admin"
	}
	if scope != "admin" && scope != "read" {
		writeError(w, http.StatusBadRequest, "invalid_scope", "Scope must be 'admin' or 'read'")
		return
	}
	var expiresAt *time.Time
	if req.ExpiresAt != nil {
		t := req.ExpiresAt.UTC()
		expiresAt = &t
	} else if req.ExpiresInDays > 0 {
		t := time.Now().UTC().Add(time.Duration(req.ExpiresInDays) * 24 * time.Hour)
		expiresAt = &t
	} else if req.ExpiresInDays < 0 {
		writeError(w, http.StatusBadRequest, "invalid_expiration", "Expiration must be in the future")
		return
	}

	info, rawToken, err := h.deps.AdminTokens.Create(r.Context(), req.Name, scope, expiresAt)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_token", err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, createAdminTokenResponse{
		Token:     rawToken,
		TokenInfo: info,
	})
}

func (h *Handler) handleRevokeAdminToken(w http.ResponseWriter, r *http.Request) {
	if h.deps.AdminTokens == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "Admin API tokens are unavailable")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_id", "Invalid token id")
		return
	}
	if err := h.deps.AdminTokens.Revoke(r.Context(), id); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			writeError(w, http.StatusNotFound, "not_found", "Admin API token not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "admin_tokens_error", "Could not revoke admin API token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
