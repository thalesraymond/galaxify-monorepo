// Package verification owns email verification challenge issuance, atomic
// single-use consumption, resend invalidation, and per-user rate limits.
package verification

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/mail"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

const (
	// DefaultTokenTTL is the lifetime of an email verification challenge.
	DefaultTokenTTL = 24 * time.Hour
	// ResendCooldown is the minimum interval between verification emails per user.
	ResendCooldown = 60 * time.Second
	// ResendHourlyCap is the maximum verification emails per user per rolling hour.
	ResendHourlyCap = 5
	// ResendWindow is the rolling window for ResendHourlyCap.
	ResendWindow = 1 * time.Hour
)

var (
	ErrTokenInvalid        = errors.New("verification token invalid")
	ErrTokenReused         = errors.New("verification token already used")
	ErrTokenExpired        = errors.New("verification token expired")
	ErrAlreadyVerified     = errors.New("email already verified")
	ErrUserNotFound        = errors.New("user not found")
	ErrDeliveryUnavailable = errors.New("email delivery unavailable")
)

// RateLimitError indicates per-user verification resend limits were exceeded.
type RateLimitError struct {
	RetryAfterSeconds int
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("verification rate limit exceeded (retry after %ds)", e.RetryAfterSeconds)
}

// TxStarter begins a database transaction.
type TxStarter interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Store is the narrow database surface required by verification.Service.
type Store interface {
	GetUserByIDForUpdate(ctx context.Context, id pgtype.UUID) (database.User, error)
	MarkUserEmailVerified(ctx context.Context, arg database.MarkUserEmailVerifiedParams) (int64, error)
	InsertEmailVerificationToken(ctx context.Context, arg database.InsertEmailVerificationTokenParams) (database.EmailVerificationToken, error)
	GetEmailVerificationTokenByHash(ctx context.Context, tokenHash string) (database.EmailVerificationToken, error)
	GetEmailVerificationTokenByHashForUpdate(ctx context.Context, tokenHash string) (database.EmailVerificationToken, error)
	ConsumeEmailVerificationToken(ctx context.Context, id int64) error
	RevokeActiveEmailVerificationTokensForUser(ctx context.Context, userID pgtype.UUID) error
	DeleteEmailVerificationTokenByID(ctx context.Context, id int64) error
	ListRecentEmailVerificationTokenTimesForUser(ctx context.Context, arg database.ListRecentEmailVerificationTokenTimesForUserParams) ([]pgtype.Timestamptz, error)
}

// Service implements email verification issuance, resend, and confirmation.
type Service struct {
	txStarter    TxStarter
	storeFactory func(pgx.Tx) Store
	directStore  Store
	sender       mail.Sender
	appBaseURL   string
	logger       *slog.Logger
	now          func() time.Time
}

// NewService constructs a verification Service.
func NewService(
	txStarter TxStarter,
	storeFactory func(pgx.Tx) Store,
	directStore Store,
	sender mail.Sender,
	appBaseURL string,
	logger *slog.Logger,
) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		txStarter:    txStarter,
		storeFactory: storeFactory,
		directStore:  directStore,
		sender:       sender,
		appBaseURL:   strings.TrimRight(strings.TrimSpace(appBaseURL), "/"),
		logger:       logger,
		now:          time.Now,
	}
}

// IssueForSignup creates and sends the initial verification challenge after
// signup commits. If mail delivery fails, the unsent challenge row is deleted
// so it does not consume rate-limit quota.
func (s *Service) IssueForSignup(ctx context.Context, userID pgtype.UUID, email, username string) error {
	rawToken, tokenHash, err := generateTokenAndHash()
	if err != nil {
		return fmt.Errorf("generate verification token: %w", err)
	}

	expiresAt := s.now().UTC().Add(DefaultTokenTTL)

	tx, err := s.txStarter.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin verification issue tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := s.storeFactory(tx)
	row, err := store.InsertEmailVerificationToken(ctx, database.InsertEmailVerificationTokenParams{
		UserID:    userID,
		Email:     normalizeEmail(email),
		TokenHash: tokenHash,
		ExpiresAt: pgtype.Timestamptz{Time: expiresAt, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("insert verification token: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit verification issue tx: %w", err)
	}

	if err := s.sendEmail(ctx, email, username, rawToken, expiresAt); err != nil {
		s.cleanupUnsentToken(ctx, row.ID, userID, err)
		return fmt.Errorf("%w: %v", ErrDeliveryUnavailable, err)
	}
	return nil
}

// Resend revokes prior unconsumed challenges for userID, enforces per-user
// cooldown and hourly cap, commits a new challenge, and dispatches the email
// outside the transaction.
func (s *Service) Resend(ctx context.Context, userID pgtype.UUID) error {
	rawToken, tokenHash, err := generateTokenAndHash()
	if err != nil {
		return fmt.Errorf("generate verification token: %w", err)
	}

	now := s.now().UTC()
	expiresAt := now.Add(DefaultTokenTTL)

	tx, err := s.txStarter.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin verification resend tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := s.storeFactory(tx)
	user, err := store.GetUserByIDForUpdate(ctx, userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUserNotFound
		}
		return fmt.Errorf("lock user for verification resend: %w", err)
	}

	if user.EmailVerified {
		return ErrAlreadyVerified
	}

	recentTimes, err := store.ListRecentEmailVerificationTokenTimesForUser(ctx, database.ListRecentEmailVerificationTokenTimesForUserParams{
		UserID:    userID,
		CreatedAt: pgtype.Timestamptz{Time: now.Add(-ResendWindow), Valid: true},
	})
	if err != nil {
		return fmt.Errorf("check verification rate limit: %w", err)
	}

	if rlErr := checkRateLimit(now, recentTimes); rlErr != nil {
		return rlErr
	}

	if err := store.RevokeActiveEmailVerificationTokensForUser(ctx, userID); err != nil {
		return fmt.Errorf("revoke active verification tokens: %w", err)
	}

	row, err := store.InsertEmailVerificationToken(ctx, database.InsertEmailVerificationTokenParams{
		UserID:    userID,
		Email:     normalizeEmail(user.Email),
		TokenHash: tokenHash,
		ExpiresAt: pgtype.Timestamptz{Time: expiresAt, Valid: true},
	})
	if err != nil {
		return fmt.Errorf("insert verification token: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit verification resend tx: %w", err)
	}

	if err := s.sendEmail(ctx, user.Email, user.Username, rawToken, expiresAt); err != nil {
		s.cleanupUnsentToken(ctx, row.ID, userID, err)
		return ErrDeliveryUnavailable
	}
	return nil
}

// Confirm atomically validates and consumes rawToken and marks the user's email
// as verified if the account's current email matches the challenge email.
func (s *Service) Confirm(ctx context.Context, rawToken string) error {
	tokenHash := HashToken(rawToken)
	now := s.now().UTC()

	tx, err := s.txStarter.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin verification confirm tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := s.storeFactory(tx)

	// Discover user_id without locking email_verification_tokens first so every
	// transaction acquires locks in canonical order: users -> email_verification_tokens
	// (preventing AB-BA deadlocks with emailchange.Service.Confirm).
	initialRow, err := store.GetEmailVerificationTokenByHash(ctx, tokenHash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTokenInvalid
		}
		return fmt.Errorf("lookup verification token: %w", err)
	}

	if _, err := store.GetUserByIDForUpdate(ctx, initialRow.UserID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTokenInvalid
		}
		return fmt.Errorf("lock user for verification confirm: %w", err)
	}

	row, err := store.GetEmailVerificationTokenByHashForUpdate(ctx, tokenHash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTokenInvalid
		}
		return fmt.Errorf("lock verification token: %w", err)
	}

	if row.RevokedAt.Valid {
		return ErrTokenInvalid
	}
	if row.ConsumedAt.Valid {
		return ErrTokenReused
	}
	if !row.ExpiresAt.Valid || !now.Before(row.ExpiresAt.Time) {
		return ErrTokenExpired
	}

	if err := store.ConsumeEmailVerificationToken(ctx, row.ID); err != nil {
		return fmt.Errorf("consume verification token: %w", err)
	}

	affected, err := store.MarkUserEmailVerified(ctx, database.MarkUserEmailVerifiedParams{
		ID:    row.UserID,
		Email: normalizeEmail(row.Email),
	})
	if err != nil {
		return fmt.Errorf("mark user email verified: %w", err)
	}
	if affected == 0 {
		return ErrTokenInvalid
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit verification confirm tx: %w", err)
	}
	return nil
}

func (s *Service) sendEmail(ctx context.Context, toEmail, username, rawToken string, expiresAt time.Time) error {
	verifyURL := s.appBaseURL + "/verify-email?token=" + url.QueryEscape(rawToken)
	return s.sender.SendVerification(ctx, mail.VerificationEmail{
		ToEmail:   toEmail,
		Username:  username,
		VerifyURL: verifyURL,
		ExpiresAt: expiresAt,
	})
}

func (s *Service) cleanupUnsentToken(ctx context.Context, tokenID int64, userID pgtype.UUID, sendErr error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if delErr := s.directStore.DeleteEmailVerificationTokenByID(cleanupCtx, tokenID); delErr != nil {
		s.logger.Error("failed to delete unsent verification token",
			"request_id", sharedhttp.RequestIDFromContext(ctx),
			"user_id", sharedhttp.UUIDToString(userID),
			"error", delErr,
		)
	}
	s.logger.Error("verification email delivery failed",
		"request_id", sharedhttp.RequestIDFromContext(ctx),
		"user_id", sharedhttp.UUIDToString(userID),
		"error", sendErr,
	)
}

// CheckRateLimit evaluates a per-user cooldown and rolling-window cap against
// timestamps sorted newest-first. When limited is true, retryAfterSeconds is
// always >= 1.
func CheckRateLimit(now time.Time, recentDesc []pgtype.Timestamptz, cooldown, window time.Duration, hourlyCap int) (retryAfterSeconds int, limited bool) {
	if len(recentDesc) > 0 && recentDesc[0].Valid {
		elapsed := now.Sub(recentDesc[0].Time)
		if elapsed < cooldown {
			secs := int(math.Ceil((cooldown - elapsed).Seconds()))
			if secs < 1 {
				secs = 1
			}
			return secs, true
		}
	}
	if len(recentDesc) >= hourlyCap {
		oldest := recentDesc[hourlyCap-1]
		if oldest.Valid {
			wait := window - now.Sub(oldest.Time)
			secs := int(math.Ceil(wait.Seconds()))
			if secs < 1 {
				secs = 1
			}
			return secs, true
		}
		return int(window.Seconds()), true
	}
	return 0, false
}

func checkRateLimit(now time.Time, recentDesc []pgtype.Timestamptz) *RateLimitError {
	if secs, limited := CheckRateLimit(now, recentDesc, ResendCooldown, ResendWindow, ResendHourlyCap); limited {
		return &RateLimitError{RetryAfterSeconds: secs}
	}
	return nil
}

// GenerateToken creates a 256-bit CSPRNG token encoded with base64.RawURLEncoding.
func GenerateToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// HashToken returns the lowercase hex SHA-256 digest of rawToken.
func HashToken(rawToken string) string {
	sum := sha256.Sum256([]byte(rawToken))
	return hex.EncodeToString(sum[:])
}

func generateTokenAndHash() (rawToken, tokenHash string, err error) {
	rawToken, err = GenerateToken()
	if err != nil {
		return "", "", err
	}
	return rawToken, HashToken(rawToken), nil
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}
