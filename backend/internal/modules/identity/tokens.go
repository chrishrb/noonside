package identity

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/chrishrb/noonside/internal/platform/auth"
	"github.com/chrishrb/noonside/internal/platform/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Personal access tokens are long-lived credentials of superadmins for the
// read-only MCP endpoint. Only their hash is stored.

// AccessTokenPrefix starts every personal access token.
const AccessTokenPrefix = "nsp_"

// MaxAccessTokenTTL bounds a token's lifetime.
const MaxAccessTokenTTL = 366 * 24 * time.Hour

// ErrNotSuperadmin: tokens are only for superadmins.
var ErrNotSuperadmin = errors.New("personal access tokens are only for superadmins")

type AccessToken struct {
	ID         uuid.UUID
	UserID     uuid.UUID
	Email      string
	Name       string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	LastUsedAt *time.Time
	RevokedAt  *time.Time
}

// CreateAccessToken creates a token for a superadmin, valid for ttl; the
// token is returned only here.
func (m *Module) CreateAccessToken(ctx context.Context, userID uuid.UUID, name string, ttl time.Duration) (string, *AccessToken, error) {
	if ttl <= 0 || ttl > MaxAccessTokenTTL {
		return "", nil, errors.New("lifetime must be between 1 day and 366 days")
	}
	acc, err := m.GetAccount(ctx, userID)
	if err != nil {
		return "", nil, err
	}
	if !acc.Superadmin {
		return "", nil, ErrNotSuperadmin
	}
	token, hash, err := auth.NewOpaqueToken(AccessTokenPrefix)
	if err != nil {
		return "", nil, err
	}
	t := AccessToken{UserID: userID, Email: acc.Email, Name: strings.TrimSpace(name)}
	err = m.db.Q(ctx).QueryRow(ctx, `
		INSERT INTO personal_access_tokens (user_id, name, token_hash, expires_at)
		VALUES ($1, $2, $3, now() + $4::interval) RETURNING id, created_at, expires_at`,
		userID, t.Name, hash, ttl).Scan(&t.ID, &t.CreatedAt, &t.ExpiresAt)
	if err != nil {
		return "", nil, db.MapErr(err)
	}
	return token, &t, nil
}

// ListAccessTokens lists all tokens, newest first.
func (m *Module) ListAccessTokens(ctx context.Context) ([]AccessToken, error) {
	rows, err := m.db.Q(ctx).Query(ctx, `
		SELECT t.id, t.user_id, p.email, t.name, t.created_at, t.expires_at, t.last_used_at, t.revoked_at
		FROM personal_access_tokens t JOIN profiles p ON p.id = t.user_id
		ORDER BY t.created_at DESC`)
	return db.Collect(rows, err, func(r pgx.Row) (AccessToken, error) {
		var t AccessToken
		return t, r.Scan(&t.ID, &t.UserID, &t.Email, &t.Name, &t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt, &t.RevokedAt)
	})
}

// RevokeAccessToken revokes a token (ErrNotFound if unknown or revoked).
func (m *Module) RevokeAccessToken(ctx context.Context, id uuid.UUID) error {
	tag, err := m.db.Q(ctx).Exec(ctx, `
		UPDATE personal_access_tokens SET revoked_at = now() WHERE id = $1 AND revoked_at IS NULL`, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return db.ErrNotFound
	}
	return nil
}

// AuthenticateAccessToken returns the caller of a valid token: not revoked
// or expired, and its user still a superadmin and not banned (checked in
// auth.users on every use). Anything else is db.ErrNotFound.
func (m *Module) AuthenticateAccessToken(ctx context.Context, token string) (*auth.Principal, error) {
	if !strings.HasPrefix(token, AccessTokenPrefix) {
		return nil, db.ErrNotFound
	}
	var p auth.Principal
	var id uuid.UUID
	err := m.db.Q(ctx).QueryRow(ctx, `
		SELECT t.id, t.user_id, p.email
		FROM personal_access_tokens t
		JOIN profiles p ON p.id = t.user_id
		JOIN auth.users u ON u.id = t.user_id
		WHERE t.token_hash = $1 AND t.revoked_at IS NULL AND t.expires_at > now()
			AND coalesce((u.raw_app_meta_data ->> '`+auth.SuperadminClaim+`')::boolean, false)
			AND NOT coalesce(u.banned_until > now(), false)
			AND u.deleted_at IS NULL`, auth.HashToken(token)).Scan(&id, &p.UserID, &p.Email)
	if err != nil {
		return nil, db.MapErr(err)
	}
	p.Superadmin = true
	// At most one write a minute per token.
	_, _ = m.db.Q(ctx).Exec(ctx, `
		UPDATE personal_access_tokens SET last_used_at = now()
		WHERE id = $1 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`, id)
	return &p, nil
}
