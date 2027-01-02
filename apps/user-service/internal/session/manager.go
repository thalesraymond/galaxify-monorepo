// Package session owns refresh-token rotation and family revocation.
package session

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
)

var (
	ErrInvalidRefreshToken = errors.New("invalid refresh token")
	ErrInvalidCredentials  = errors.New("invalid credentials")
	ErrRefreshUnavailable  = errors.New("refresh service unavailable")
)

// Rotation is the replacement credential and identity required to mint a new
// access token after a successful refresh-token rotation.
type Rotation struct {
	RefreshToken  string
	UserID        uuid.UUID
	Email         string
	EmailVerified bool
	IssuedAt      time.Time
}

// LoginResult is the authenticated user, replacement refresh token, and
// issuance timestamp captured inside the account-wide serialization boundary.
type LoginResult struct {
	User         database.User
	PendingEmail *string
	RefreshToken string
	IssuedAt     time.Time
}

// Manager is the session lifecycle boundary used by the HTTP handlers.
type Manager interface {
	Login(ctx context.Context, email, password string) (LoginResult, error)
	Rotate(ctx context.Context, presentedToken string) (Rotation, error)
	Logout(ctx context.Context, presentedToken string) error
	ChangePassword(ctx context.Context, userID pgtype.UUID, currentPassword, newPassword string) error
}

type TxStarter interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

type Store interface {
	GetRefreshTokenByToken(ctx context.Context, token string) (database.RefreshToken, error)
	GetRefreshTokenByTokenForUpdate(ctx context.Context, token string) (database.RefreshToken, error)
	MarkRefreshTokenUsed(ctx context.Context, id int64) error
	InsertRefreshToken(ctx context.Context, arg database.InsertRefreshTokenParams) (database.RefreshToken, error)
	DeleteRefreshTokensByFamilyID(ctx context.Context, familyID pgtype.UUID) error
	DeleteRefreshTokensByUserID(ctx context.Context, userID pgtype.UUID) error
	GetUserByIDForUpdate(ctx context.Context, id pgtype.UUID) (database.User, error)
	GetUserByEmailForUpdate(ctx context.Context, email string) (database.User, error)
	UpdateUserPasswordHash(ctx context.Context, arg database.UpdateUserPasswordHashParams) error
	GetActiveEmailChangeRequestForUser(ctx context.Context, arg database.GetActiveEmailChangeRequestForUserParams) (database.EmailChangeRequest, error)
}

type ManagerStoreFactory func(pgx.Tx) Store

type manager struct {
	txStarter TxStarter
	newStore  ManagerStoreFactory
}

func NewManager(txStarter TxStarter, newStore ManagerStoreFactory) Manager {
	return &manager{txStarter: txStarter, newStore: newStore}
}

func (m *manager) Login(ctx context.Context, email, password string) (LoginResult, error) {
	refreshToken, err := GenerateRefreshToken()
	if err != nil {
		return LoginResult{}, fmt.Errorf("generate refresh token: %w", err)
	}
	familyID := uuid.New()

	tx, err := m.txStarter.Begin(ctx)
	if err != nil {
		return LoginResult{}, fmt.Errorf("begin login: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := m.newStore(tx)
	normalizedEmail := strings.ToLower(strings.TrimSpace(email))
	// Lock the user row so password-based login serializes with password and email changes.
	user, err := store.GetUserByEmailForUpdate(ctx, normalizedEmail)
	if errors.Is(err, pgx.ErrNoRows) {
		return LoginResult{}, ErrInvalidCredentials
	}
	if err != nil {
		return LoginResult{}, fmt.Errorf("lock user for login: %w", err)
	}

	match, err := auth.ComparePasswordAndHash(password, user.PasswordHash)
	if err != nil {
		return LoginResult{}, fmt.Errorf("compare password: %w", err)
	}
	if !match {
		return LoginResult{}, ErrInvalidCredentials
	}

	var pendingEmail *string
	pendingReq, err := store.GetActiveEmailChangeRequestForUser(ctx, database.GetActiveEmailChangeRequestForUserParams{
		UserID:    user.ID,
		ExpiresAt: pgtype.Timestamptz{Time: time.Now().UTC(), Valid: true},
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return LoginResult{}, fmt.Errorf("lookup pending email for login: %w", err)
	}
	if err == nil {
		pe := pendingReq.NewEmail
		pendingEmail = &pe
	}

	if _, err := store.InsertRefreshToken(ctx, database.InsertRefreshTokenParams{
		UserID:    user.ID,
		Token:     refreshToken,
		FamilyID:  pgtype.UUID{Bytes: familyID, Valid: true},
		ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(7 * 24 * time.Hour), Valid: true},
	}); err != nil {
		return LoginResult{}, fmt.Errorf("store login refresh token: %w", err)
	}

	issuedAt := time.Now()
	if err := tx.Commit(ctx); err != nil {
		return LoginResult{}, fmt.Errorf("commit login: %w", err)
	}
	return LoginResult{User: user, PendingEmail: pendingEmail, RefreshToken: refreshToken, IssuedAt: issuedAt}, nil
}

func (m *manager) Rotate(ctx context.Context, presentedToken string) (rotation Rotation, err error) {
	newToken, err := GenerateRefreshToken()
	if err != nil {
		return Rotation{}, fmt.Errorf("generate replacement refresh token: %w", err)
	}

	tx, err := m.txStarter.Begin(ctx)
	if err != nil {
		return Rotation{}, refreshUnavailable("begin refresh rotation", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := m.newStore(tx)
	// Discover user_id without locking refresh_tokens first so every transaction
	// acquires locks in canonical order: users -> refresh_tokens (no deadlocks).
	tokenRow, err := store.GetRefreshTokenByToken(ctx, presentedToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return Rotation{}, ErrInvalidRefreshToken
	}
	if err != nil {
		return Rotation{}, refreshUnavailable("look up refresh token", err)
	}

	user, err := store.GetUserByIDForUpdate(ctx, tokenRow.UserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Rotation{}, ErrInvalidRefreshToken
	}
	if err != nil {
		return Rotation{}, refreshUnavailable("lock refresh-token user", err)
	}

	row, err := store.GetRefreshTokenByTokenForUpdate(ctx, presentedToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return Rotation{}, ErrInvalidRefreshToken
	}
	if err != nil {
		return Rotation{}, refreshUnavailable("lock refresh token", err)
	}

	if row.Used {
		if err := store.DeleteRefreshTokensByFamilyID(ctx, row.FamilyID); err != nil {
			return Rotation{}, refreshUnavailable("revoke reused refresh-token family", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return Rotation{}, refreshUnavailable("commit refresh-token family revocation", err)
		}
		return Rotation{}, ErrInvalidRefreshToken
	}
	if !row.ExpiresAt.Valid || !time.Now().Before(row.ExpiresAt.Time) {
		return Rotation{}, ErrInvalidRefreshToken
	}

	if err := store.MarkRefreshTokenUsed(ctx, row.ID); err != nil {
		return Rotation{}, refreshUnavailable("consume refresh token", err)
	}
	if _, err := store.InsertRefreshToken(ctx, database.InsertRefreshTokenParams{
		UserID: row.UserID, Token: newToken, FamilyID: row.FamilyID,
		ExpiresAt: pgtype.Timestamptz{Time: time.Now().Add(7 * 24 * time.Hour), Valid: true},
	}); err != nil {
		return Rotation{}, refreshUnavailable("store replacement refresh token", err)
	}
	issuedAt := time.Now()
	if err := tx.Commit(ctx); err != nil {
		return Rotation{}, refreshUnavailable("commit refresh rotation", err)
	}
	return Rotation{RefreshToken: newToken, UserID: uuidFromPg(row.UserID), Email: user.Email, EmailVerified: user.EmailVerified, IssuedAt: issuedAt}, nil
}

// Logout revokes the presented token's family without revealing whether it was
// ever present. It serializes with Rotate and ChangePassword via the canonical
// users -> refresh_tokens lock order.
func (m *manager) Logout(ctx context.Context, presentedToken string) error {
	tx, err := m.txStarter.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin logout: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := m.newStore(tx)
	tokenRow, err := store.GetRefreshTokenByToken(ctx, presentedToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("look up logout refresh token: %w", err)
	}
	if _, err := store.GetUserByIDForUpdate(ctx, tokenRow.UserID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("lock logout user: %w", err)
	}
	row, err := store.GetRefreshTokenByTokenForUpdate(ctx, presentedToken)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("lock logout refresh token: %w", err)
	}
	if err := store.DeleteRefreshTokensByFamilyID(ctx, row.FamilyID); err != nil {
		return fmt.Errorf("revoke refresh-token family: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit logout: %w", err)
	}
	return nil
}

// ChangePassword verifies currentPassword, updates the user's password hash,
// and revokes all refresh-token families for the user in one transaction.
func (m *manager) ChangePassword(ctx context.Context, userID pgtype.UUID, currentPassword, newPassword string) error {
	tx, err := m.txStarter.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin password change: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := m.newStore(tx)
	user, err := store.GetUserByIDForUpdate(ctx, userID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInvalidCredentials
	}
	if err != nil {
		return fmt.Errorf("lock user for password change: %w", err)
	}

	match, err := auth.ComparePasswordAndHash(currentPassword, user.PasswordHash)
	if err != nil {
		return fmt.Errorf("compare current password: %w", err)
	}
	if !match {
		return ErrInvalidCredentials
	}

	newHash, err := auth.HashPassword(newPassword)
	if err != nil {
		return fmt.Errorf("hash new password: %w", err)
	}

	if err := store.UpdateUserPasswordHash(ctx, database.UpdateUserPasswordHashParams{
		PasswordHash: newHash,
		ID:           userID,
	}); err != nil {
		return fmt.Errorf("update password hash: %w", err)
	}

	if err := store.DeleteRefreshTokensByUserID(ctx, userID); err != nil {
		return fmt.Errorf("revoke user refresh tokens: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit password change: %w", err)
	}
	return nil
}

// GenerateRefreshToken creates an opaque 32-byte base64url refresh token.
func GenerateRefreshToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func refreshUnavailable(operation string, err error) error {
	return fmt.Errorf("%w: %s: %w", ErrRefreshUnavailable, operation, err)
}

// uuidFromPg converts a database UUID into the domain's standard uuid.UUID at
// the store boundary, keeping pgtype out of the Rotation type.
func uuidFromPg(id pgtype.UUID) uuid.UUID {
	return uuid.UUID(id.Bytes)
}
