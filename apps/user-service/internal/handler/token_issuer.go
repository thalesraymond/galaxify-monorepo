package handler

import (
	"context"
	"crypto/ed25519"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/session"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

// SigningKeyProvider supplies the current ACTIVE Ed25519 signing key and kid.
type SigningKeyProvider interface {
	SigningKey() (ed25519.PrivateKey, string, error)
}

type staticSigningKeyProvider struct {
	privateKey ed25519.PrivateKey
	kid        string
}

func (s staticSigningKeyProvider) SigningKey() (ed25519.PrivateKey, string, error) {
	return s.privateKey, s.kid, nil
}

// StaticSigningKey returns a SigningKeyProvider fixed to a single keypair (for tests).
func StaticSigningKey(privateKey ed25519.PrivateKey, kid string) SigningKeyProvider {
	return staticSigningKeyProvider{privateKey: privateKey, kid: kid}
}

// refreshTokenStore is the narrow database surface used by TokenIssuer.
type refreshTokenStore interface {
	InsertRefreshToken(ctx context.Context, arg database.InsertRefreshTokenParams) (database.RefreshToken, error)
}

// TokenIssuer owns the session-token lifecycle: generating opaque refresh
// tokens, persisting them with a family ID, and issuing signed access tokens.
// It is used by both registration and session handlers so the token ritual is
// defined in exactly one place.
type TokenIssuer struct {
	keys  SigningKeyProvider
	store refreshTokenStore
}

// NewTokenIssuer creates a TokenIssuer backed by the given SigningKeyProvider.
func NewTokenIssuer(keys SigningKeyProvider, store refreshTokenStore) *TokenIssuer {
	return &TokenIssuer{
		keys:  keys,
		store: store,
	}
}

// IssueAccessToken signs a new access JWT using the current ACTIVE signing key.
func (ti *TokenIssuer) IssueAccessToken(userID, email string, emailVerified bool) (string, error) {
	priv, kid, err := ti.keys.SigningKey()
	if err != nil {
		return "", err
	}
	return auth.IssueAccessToken(priv, kid, userID, email, emailVerified)
}

// IssueSession creates a new refresh token family and a signed access token for
// the given user. The refresh token expires in 7 days.
func (ti *TokenIssuer) IssueSession(ctx context.Context, userID pgtype.UUID, email string, emailVerified bool) (accessToken, refreshToken string, err error) {
	refreshToken, familyID, err := generateRefreshTokenAndFamily()
	if err != nil {
		return "", "", err
	}

	_, err = ti.store.InsertRefreshToken(ctx, database.InsertRefreshTokenParams{
		UserID:    userID,
		Token:     refreshToken,
		FamilyID:  pgtype.UUID{Bytes: familyID, Valid: true},
		ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(7 * 24 * time.Hour), Valid: true},
	})
	if err != nil {
		return "", "", err
	}

	accessToken, err = ti.IssueAccessToken(sharedhttp.UUIDToString(userID), email, emailVerified)
	if err != nil {
		return "", "", err
	}

	return accessToken, refreshToken, nil
}

// IssueAccessTokenAt mints a signed access token anchored to issuedAt (falling
// back to time.Now() if issuedAt is zero) using the current ACTIVE signing key.
func (ti *TokenIssuer) IssueAccessTokenAt(userID pgtype.UUID, email string, emailVerified bool, issuedAt time.Time) (string, error) {
	if issuedAt.IsZero() {
		issuedAt = time.Now()
	}
	priv, kid, err := ti.keys.SigningKey()
	if err != nil {
		return "", err
	}
	return auth.IssueAccessTokenAt(priv, kid, sharedhttp.UUIDToString(userID), email, emailVerified, issuedAt)
}

// generateRefreshTokenAndFamily creates a new opaque refresh token and the
// family UUID that binds rotation/revocation together.
func generateRefreshTokenAndFamily() (token string, familyID uuid.UUID, err error) {
	token, err = session.GenerateRefreshToken()
	if err != nil {
		return "", uuid.UUID{}, err
	}

	familyID = uuid.New()
	return token, familyID, nil
}
