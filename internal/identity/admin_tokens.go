package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	_ "github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	store.RegisterAfter("identity_admin_tokens", "auth")
	store.Register("identity_admin_tokens", 1, `
CREATE TABLE identity_admin_tokens (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	name       TEXT    NOT NULL,
	prefix     TEXT    NOT NULL,
	hash       TEXT    NOT NULL UNIQUE,
	scope      TEXT    NOT NULL DEFAULT 'admin',
	created_at INTEGER NOT NULL,
	last_used  INTEGER NOT NULL DEFAULT 0,
	expires_at INTEGER NOT NULL DEFAULT 0,
	revoked_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX identity_admin_tokens_active ON identity_admin_tokens(revoked_at, created_at, id);
`)
}

const (
	AdminTokenPrefix      = "eth_adm_"
	adminTokenDisplayLen  = 12
	adminTokenTouchWindow = 30 * time.Second
)

// AdminTokenInfo describes an active admin API token without its secret.
type AdminTokenInfo struct {
	ID        int64      `json:"id"`
	Name      string     `json:"name"`
	Prefix    string     `json:"prefix"`
	Scope     string     `json:"scope"`
	CreatedAt time.Time  `json:"createdAt"`
	LastUsed  *time.Time `json:"lastUsed,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

// AdminTokens manages hashed owner admin API tokens in SQLite.
// Only SHA-256 hashes are stored; raw tokens are returned once at creation.
type AdminTokens struct {
	db    *sql.DB
	owner OwnerSource
	now   func() time.Time
}

// NewAdminTokens creates an admin API token store backed by the shared database.
func NewAdminTokens(db *sql.DB, owner OwnerSource, now func() time.Time) (*AdminTokens, error) {
	if db == nil || owner == nil {
		return nil, errors.New("identity: admin tokens require database and owner source")
	}
	if now == nil {
		now = time.Now
	}
	return &AdminTokens{db: db, owner: owner, now: now}, nil
}

// IsAdminTokenCredential reports whether credential uses Ether's admin token prefix.
func IsAdminTokenCredential(credential string) bool {
	return strings.HasPrefix(credential, AdminTokenPrefix)
}

func validAdminTokenName(name string) bool {
	return len(name) > 0 && len(name) <= 128 && !strings.ContainsAny(name, "\x00\r\n")
}

func validAdminTokenScope(scope string) bool {
	return scope == "admin" || scope == "read"
}

func adminTokenHash(credential string) (string, bool) {
	if !strings.HasPrefix(credential, AdminTokenPrefix) {
		return "", false
	}
	body := strings.TrimPrefix(credential, AdminTokenPrefix)
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || len(raw) != 32 || base64.RawURLEncoding.EncodeToString(raw) != body {
		return "", false
	}
	sum := sha256.Sum256([]byte(credential))
	return hex.EncodeToString(sum[:]), true
}

// Create mints a new admin API token and returns its metadata alongside the
// one-time plaintext token.
func (t *AdminTokens) Create(ctx context.Context, name, scope string, expiresAt *time.Time) (AdminTokenInfo, string, error) {
	if t == nil {
		return AdminTokenInfo{}, "", errors.New("identity: admin tokens unavailable")
	}
	name = strings.TrimSpace(name)
	if !validAdminTokenName(name) {
		return AdminTokenInfo{}, "", errors.New("identity: invalid token name")
	}
	scope = strings.TrimSpace(scope)
	if scope == "" {
		scope = "admin"
	}
	if !validAdminTokenScope(scope) {
		return AdminTokenInfo{}, "", errors.New("identity: invalid token scope")
	}

	now := t.now().UTC()
	nowMs := now.UnixMilli()
	var expMs int64
	var expOut *time.Time
	if expiresAt != nil {
		exp := expiresAt.UTC()
		if !exp.After(now) {
			return AdminTokenInfo{}, "", errors.New("identity: expiration must be in the future")
		}
		expMs = exp.UnixMilli()
		ts := time.UnixMilli(expMs).UTC()
		expOut = &ts
	}

	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return AdminTokenInfo{}, "", err
	}
	secret := AdminTokenPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	prefix := secret
	if len(prefix) > adminTokenDisplayLen {
		prefix = prefix[:adminTokenDisplayLen]
	}
	sum := sha256.Sum256([]byte(secret))
	hash := hex.EncodeToString(sum[:])

	var id int64
	err := t.db.QueryRowContext(
		ctx,
		`INSERT INTO identity_admin_tokens(name, prefix, hash, scope, created_at, last_used, expires_at, revoked_at)
		 VALUES (?, ?, ?, ?, ?, 0, ?, 0) RETURNING id`,
		name, prefix, hash, scope, nowMs, expMs,
	).Scan(&id)
	if err != nil {
		return AdminTokenInfo{}, "", err
	}

	return AdminTokenInfo{
		ID:        id,
		Name:      name,
		Prefix:    prefix,
		Scope:     scope,
		CreatedAt: time.UnixMilli(nowMs).UTC(),
		ExpiresAt: expOut,
	}, secret, nil
}

// List returns all active (non-revoked) admin API tokens, newest first.
func (t *AdminTokens) List(ctx context.Context) ([]AdminTokenInfo, error) {
	if t == nil {
		return nil, errors.New("identity: admin tokens unavailable")
	}
	rows, err := t.db.QueryContext(
		ctx,
		`SELECT id, name, prefix, scope, created_at, last_used, expires_at
		 FROM identity_admin_tokens
		 WHERE revoked_at = 0
		 ORDER BY created_at DESC, id DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []AdminTokenInfo{}
	for rows.Next() {
		var item AdminTokenInfo
		var createdMs, lastUsedMs, expiresMs int64
		if err := rows.Scan(&item.ID, &item.Name, &item.Prefix, &item.Scope, &createdMs, &lastUsedMs, &expiresMs); err != nil {
			return nil, err
		}
		item.CreatedAt = time.UnixMilli(createdMs).UTC()
		if lastUsedMs > 0 {
			lu := time.UnixMilli(lastUsedMs).UTC()
			item.LastUsed = &lu
		}
		if expiresMs > 0 {
			exp := time.UnixMilli(expiresMs).UTC()
			item.ExpiresAt = &exp
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// Revoke marks an active admin API token as revoked.
func (t *AdminTokens) Revoke(ctx context.Context, id int64) error {
	if t == nil {
		return errors.New("identity: admin tokens unavailable")
	}
	if id <= 0 {
		return core.ErrNotFound
	}
	nowMs := t.now().UTC().UnixMilli()
	res, err := t.db.ExecContext(
		ctx,
		`UPDATE identity_admin_tokens SET revoked_at = ? WHERE id = ? AND revoked_at = 0`,
		nowMs, id,
	)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}

// Resolve validates a bearer admin API token and returns the active owner user
// and token metadata. Expired or revoked tokens fail closed with ErrUnauthorized.
func (t *AdminTokens) Resolve(ctx context.Context, credential string) (*core.User, AdminTokenInfo, error) {
	if t == nil {
		return nil, AdminTokenInfo{}, core.ErrUnauthorized
	}
	hash, ok := adminTokenHash(credential)
	if !ok {
		return nil, AdminTokenInfo{}, core.ErrUnauthorized
	}

	var storedHash string
	var info AdminTokenInfo
	var createdMs, lastUsedMs, expiresMs int64
	err := t.db.QueryRowContext(
		ctx,
		`SELECT id, name, prefix, hash, scope, created_at, last_used, expires_at
		 FROM identity_admin_tokens
		 WHERE hash = ? AND revoked_at = 0`,
		hash,
	).Scan(&info.ID, &info.Name, &info.Prefix, &storedHash, &info.Scope, &createdMs, &lastUsedMs, &expiresMs)
	if err != nil {
		return nil, AdminTokenInfo{}, core.ErrUnauthorized
	}
	if subtle.ConstantTimeCompare([]byte(storedHash), []byte(hash)) != 1 {
		return nil, AdminTokenInfo{}, core.ErrUnauthorized
	}

	now := t.now().UTC()
	nowMs := now.UnixMilli()
	if expiresMs > 0 && nowMs >= expiresMs {
		return nil, AdminTokenInfo{}, core.ErrUnauthorized
	}

	owner, err := t.owner.Owner(ctx)
	if err != nil || owner == nil || !owner.IsOwner {
		return nil, AdminTokenInfo{}, core.ErrUnauthorized
	}

	info.CreatedAt = time.UnixMilli(createdMs).UTC()
	if expiresMs > 0 {
		exp := time.UnixMilli(expiresMs).UTC()
		info.ExpiresAt = &exp
	}
	if lastUsedMs == 0 || nowMs-lastUsedMs >= adminTokenTouchWindow.Milliseconds() {
		if _, err := t.db.ExecContext(ctx, `UPDATE identity_admin_tokens SET last_used = ? WHERE id = ? AND revoked_at = 0`, nowMs, info.ID); err == nil {
			lastUsedMs = nowMs
		}
	}
	if lastUsedMs > 0 {
		lu := time.UnixMilli(lastUsedMs).UTC()
		info.LastUsed = &lu
	}
	return owner, info, nil
}
