// Package emailchange owns verified email-change challenge issuance,
// replacement, resend, cancellation, atomic confirmation, session revocation,
// and post-commit previous-address notification.
package emailchange

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/url"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/mail"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/verification"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

const (
	// DefaultTokenTTL is the lifetime of an email-change confirmation challenge.
	DefaultTokenTTL = 24 * time.Hour
	// ResendCooldown is the minimum interval between email-change challenge emails per user.
	ResendCooldown = 60 * time.Second
	// ResendHourlyCap is the maximum email-change challenge emails per user per rolling hour.
	ResendHourlyCap = 5
	// ResendWindow is the rolling window for ResendHourlyCap.
	ResendWindow = 1 * time.Hour
)

var (
	ErrUserNotFound        = errors.New("user not found")
	ErrInvalidCredentials  = errors.New("invalid credentials")
	ErrSameEmail           = errors.New("new email matches current email")
	ErrEmailTaken          = errors.New("email already registered")
	ErrNotPending          = errors.New("no active email change request")
	ErrTokenInvalid        = errors.New("email change token invalid")
	ErrTokenReused         = errors.New("email change token already used")
	ErrTokenExpired        = errors.New("email change token expired")
	ErrDeliveryUnavailable = errors.New("email delivery unavailable")
)

// RateLimitError indicates per-user email-change rate limits were exceeded.
type RateLimitError struct {
	RetryAfterSeconds int
}

func (e *RateLimitError) Error() string {
	return fmt.Sprintf("email change rate limit exceeded (retry after %ds)", e.RetryAfterSeconds)
}

// ConfirmResult carries the updated account email identity returned after
// confirming an email change.
type ConfirmResult struct {
	Email         string
	EmailVerified bool
}

// TxStarter begins a database transaction.
type TxStarter interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Store is the narrow database surface required by emailchange.Service.
// *database.Queries satisfies it directly.
type Store interface {
	GetUserByIDForUpdate(ctx context.Context, id pgtype.UUID) (database.User, error)
	GetUserIDByNormalizedEmail(ctx context.Context, email string) (pgtype.UUID, error)
	UpdateUserEmailVerified(ctx context.Context, arg database.UpdateUserEmailVerifiedParams) (database.User, error)
	InsertEmailChangeRequest(ctx context.Context, arg database.InsertEmailChangeRequestParams) (database.EmailChangeRequest, error)
	GetEmailChangeRequestByHash(ctx context.Context, tokenHash string) (database.EmailChangeRequest, error)
	GetEmailChangeRequestByHashForUpdate(ctx context.Context, tokenHash string) (database.EmailChangeRequest, error)
	GetActiveEmailChangeRequestForUser(ctx context.Context, arg database.GetActiveEmailChangeRequestForUserParams) (database.EmailChangeRequest, error)
	ConsumeEmailChangeRequest(ctx context.Context, id int64) error
	RevokeActiveEmailChangeRequestsForUser(ctx context.Context, userID pgtype.UUID) error
	RevokeOlderActiveEmailChangeRequestsForUser(ctx context.Context, arg database.RevokeOlderActiveEmailChangeRequestsForUserParams) error
	RevokeOtherActiveEmailChangeRequestsForUser(ctx context.Context, arg database.RevokeOtherActiveEmailChangeRequestsForUserParams) error
	DeleteEmailChangeRequestByID(ctx context.Context, id int64) error
	ListRecentEmailChangeRequestTimesForUser(ctx context.Context, arg database.ListRecentEmailChangeRequestTimesForUserParams) ([]pgtype.Timestamptz, error)
	RevokeActiveEmailVerificationTokensForUser(ctx context.Context, userID pgtype.UUID) error
	DeleteRefreshTokensByUserID(ctx context.Context, userID pgtype.UUID) error
}

var _ Store = (*database.Queries)(nil)

// Service implements verified email-change initiation, resend, cancellation,
// and atomic confirmation.
type Service struct {
	txStarter    TxStarter
	storeFactory func(pgx.Tx) Store
	directStore  Store
	sender       mail.Sender
	appBaseURL   string
	logger       *slog.Logger
	now          func() time.Time
}

// NewService constructs an emailchange Service.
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

// RequestChange reauthenticates the user, checks normalized uniqueness and
// per-user rate limits, atomically revokes any prior active pending requests,
// persists a new 24h challenge, and dispatches the confirmation email outside
// the transaction. If delivery fails, the unsent row is deleted.
func (s *Service) RequestChange(ctx context.Context, userID pgtype.UUID, currentPassword, newEmail string) (string, error) {
	normalizedNew := normalizeEmail(newEmail)
	now := s.now().UTC()
	expiresAt := now.Add(DefaultTokenTTL)

	tx, err := s.txStarter.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin email change request tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := s.storeFactory(tx)
	user, err := store.GetUserByIDForUpdate(ctx, userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrUserNotFound
		}
		return "", fmt.Errorf("lock user for email change: %w", err)
	}

	match, err := auth.ComparePasswordAndHash(currentPassword, user.PasswordHash)
	if err != nil {
		return "", fmt.Errorf("compare current password: %w", err)
	}
	if !match {
		return "", ErrInvalidCredentials
	}

	if normalizedNew == normalizeEmail(user.Email) {
		return "", ErrSameEmail
	}

	if _, err := store.GetUserIDByNormalizedEmail(ctx, normalizedNew); err == nil {
		return "", ErrEmailTaken
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("check email uniqueness: %w", err)
	}

	recentTimes, err := store.ListRecentEmailChangeRequestTimesForUser(ctx, database.ListRecentEmailChangeRequestTimesForUserParams{
		UserID:    userID,
		CreatedAt: pgtype.Timestamptz{Time: now.Add(-ResendWindow), Valid: true},
	})
	if err != nil {
		return "", fmt.Errorf("check email change rate limit: %w", err)
	}
	if rlErr := checkRateLimit(now, recentTimes); rlErr != nil {
		return "", rlErr
	}

	rawToken, tokenHash, err := generateTokenAndHash()
	if err != nil {
		return "", fmt.Errorf("generate email change token: %w", err)
	}

	if err := store.RevokeActiveEmailChangeRequestsForUser(ctx, userID); err != nil {
		return "", fmt.Errorf("revoke active email change requests: %w", err)
	}

	row, err := store.InsertEmailChangeRequest(ctx, database.InsertEmailChangeRequestParams{
		UserID:    userID,
		NewEmail:  normalizedNew,
		TokenHash: tokenHash,
		ExpiresAt: pgtype.Timestamptz{Time: expiresAt, Valid: true},
	})
	if err != nil {
		return "", fmt.Errorf("insert email change request: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit email change request tx: %w", err)
	}

	if err := s.sendConfirmationEmail(ctx, normalizedNew, user.Username, rawToken, expiresAt); err != nil {
		s.cleanupUnsentRequest(ctx, row.ID, userID, err)
		return "", ErrDeliveryUnavailable
	}

	return normalizedNew, nil
}

// Resend issues a fresh confirmation token for the user's active non-expired
// pending email-change request. Older active tokens are revoked ONLY after
// mail delivery succeeds so a 503 delivery outage leaves the prior pending
// challenge intact.
func (s *Service) Resend(ctx context.Context, userID pgtype.UUID) (string, error) {
	now := s.now().UTC()
	expiresAt := now.Add(DefaultTokenTTL)

	tx, err := s.txStarter.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("begin email change resend tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := s.storeFactory(tx)
	user, err := store.GetUserByIDForUpdate(ctx, userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrUserNotFound
		}
		return "", fmt.Errorf("lock user for email change resend: %w", err)
	}

	activeReq, err := store.GetActiveEmailChangeRequestForUser(ctx, database.GetActiveEmailChangeRequestForUserParams{
		UserID:    userID,
		ExpiresAt: pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotPending
		}
		return "", fmt.Errorf("lookup active email change request: %w", err)
	}

	normalizedNew := normalizeEmail(activeReq.NewEmail)
	if existingID, err := store.GetUserIDByNormalizedEmail(ctx, normalizedNew); err == nil && existingID != userID {
		return "", ErrEmailTaken
	} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("check email uniqueness for resend: %w", err)
	}

	recentTimes, err := store.ListRecentEmailChangeRequestTimesForUser(ctx, database.ListRecentEmailChangeRequestTimesForUserParams{
		UserID:    userID,
		CreatedAt: pgtype.Timestamptz{Time: now.Add(-ResendWindow), Valid: true},
	})
	if err != nil {
		return "", fmt.Errorf("check email change resend rate limit: %w", err)
	}
	if rlErr := checkRateLimit(now, recentTimes); rlErr != nil {
		return "", rlErr
	}

	rawToken, tokenHash, err := generateTokenAndHash()
	if err != nil {
		return "", fmt.Errorf("generate email change resend token: %w", err)
	}

	newRow, err := store.InsertEmailChangeRequest(ctx, database.InsertEmailChangeRequestParams{
		UserID:    userID,
		NewEmail:  normalizedNew,
		TokenHash: tokenHash,
		ExpiresAt: pgtype.Timestamptz{Time: expiresAt, Valid: true},
	})
	if err != nil {
		return "", fmt.Errorf("insert resent email change request: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("commit email change resend tx: %w", err)
	}

	if err := s.sendConfirmationEmail(ctx, normalizedNew, user.Username, rawToken, expiresAt); err != nil {
		s.cleanupUnsentRequest(ctx, newRow.ID, userID, err)
		return "", ErrDeliveryUnavailable
	}

	if err := s.revokeOlderAfterResend(ctx, userID, newRow.ID); err != nil {
		return "", err
	}

	return normalizedNew, nil
}

// Cancel idempotently revokes any active pending email-change requests for userID.
func (s *Service) Cancel(ctx context.Context, userID pgtype.UUID) error {
	tx, err := s.txStarter.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin email change cancel tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := s.storeFactory(tx)
	if _, err := store.GetUserByIDForUpdate(ctx, userID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrUserNotFound
		}
		return fmt.Errorf("lock user for email change cancel: %w", err)
	}

	if err := store.RevokeActiveEmailChangeRequestsForUser(ctx, userID); err != nil {
		return fmt.Errorf("revoke active email change requests: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit email change cancel tx: %w", err)
	}
	return nil
}

// Confirm atomically validates rawToken, updates users.email and marks it
// verified, consumes the token, revokes any other active email-change requests
// and stale email-verification tokens, and revokes all refresh-token families
// for the account. After commit, a best-effort security notice is sent to the
// previous email address.
func (s *Service) Confirm(ctx context.Context, rawToken string) (ConfirmResult, error) {
	tokenHash := verification.HashToken(rawToken)
	now := s.now().UTC()

	tx, err := s.txStarter.Begin(ctx)
	if err != nil {
		return ConfirmResult{}, fmt.Errorf("begin email change confirm tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := s.storeFactory(tx)

	// Discover user_id without locking email_change_requests first so every
	// transaction acquires locks in canonical order:
	// users -> email_change_requests -> email_verification_tokens -> refresh_tokens.
	initialRow, err := store.GetEmailChangeRequestByHash(ctx, tokenHash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ConfirmResult{}, ErrTokenInvalid
		}
		return ConfirmResult{}, fmt.Errorf("lookup email change request: %w", err)
	}

	user, err := store.GetUserByIDForUpdate(ctx, initialRow.UserID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ConfirmResult{}, ErrTokenInvalid
		}
		return ConfirmResult{}, fmt.Errorf("lock user for email change confirm: %w", err)
	}

	row, err := store.GetEmailChangeRequestByHashForUpdate(ctx, tokenHash)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ConfirmResult{}, ErrTokenInvalid
		}
		return ConfirmResult{}, fmt.Errorf("lock email change request: %w", err)
	}

	if row.RevokedAt.Valid {
		return ConfirmResult{}, ErrTokenInvalid
	}
	if row.ConsumedAt.Valid {
		return ConfirmResult{}, ErrTokenReused
	}
	if !row.ExpiresAt.Valid || !now.Before(row.ExpiresAt.Time) {
		return ConfirmResult{}, ErrTokenExpired
	}

	oldEmail := user.Email
	newEmail := normalizeEmail(row.NewEmail)

	updatedUser, err := store.UpdateUserEmailVerified(ctx, database.UpdateUserEmailVerifiedParams{
		Email: newEmail,
		ID:    row.UserID,
	})
	if err != nil {
		if isEmailUniqueViolation(err) {
			// Roll back without consuming the token so the caller sees 409 USER_EMAIL_TAKEN.
			return ConfirmResult{}, ErrEmailTaken
		}
		if errors.Is(err, pgx.ErrNoRows) {
			return ConfirmResult{}, ErrTokenInvalid
		}
		return ConfirmResult{}, fmt.Errorf("update user email: %w", err)
	}

	if err := store.ConsumeEmailChangeRequest(ctx, row.ID); err != nil {
		return ConfirmResult{}, fmt.Errorf("consume email change request: %w", err)
	}

	if err := store.RevokeOtherActiveEmailChangeRequestsForUser(ctx, database.RevokeOtherActiveEmailChangeRequestsForUserParams{
		UserID: row.UserID,
		ID:     row.ID,
	}); err != nil {
		return ConfirmResult{}, fmt.Errorf("revoke other active email change requests: %w", err)
	}

	if err := store.RevokeActiveEmailVerificationTokensForUser(ctx, row.UserID); err != nil {
		return ConfirmResult{}, fmt.Errorf("revoke active email verification tokens: %w", err)
	}

	if err := store.DeleteRefreshTokensByUserID(ctx, row.UserID); err != nil {
		return ConfirmResult{}, fmt.Errorf("revoke user refresh tokens: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return ConfirmResult{}, fmt.Errorf("commit email change confirm tx: %w", err)
	}

	changedAt := now
	if updatedUser.UpdatedAt.Valid {
		changedAt = updatedUser.UpdatedAt.Time.UTC()
	}
	s.notifyPreviousAddress(ctx, row.UserID, oldEmail, updatedUser.Username, changedAt)

	return ConfirmResult{
		Email:         updatedUser.Email,
		EmailVerified: updatedUser.EmailVerified,
	}, nil
}

func (s *Service) revokeOlderAfterResend(ctx context.Context, userID pgtype.UUID, newRequestID int64) error {
	revokeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	tx, err := s.txStarter.Begin(revokeCtx)
	if err != nil {
		s.logger.Error("failed to begin revoke of superseded email change requests",
			"request_id", sharedhttp.RequestIDFromContext(ctx),
			"user_id", sharedhttp.UUIDToString(userID),
			"error", err,
		)
		return fmt.Errorf("begin revoke superseded email change requests: %w", err)
	}
	defer func() { _ = tx.Rollback(revokeCtx) }()

	store := s.storeFactory(tx)
	if _, err := store.GetUserByIDForUpdate(revokeCtx, userID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		return fmt.Errorf("lock user to revoke superseded email change requests: %w", err)
	}

	if err := store.RevokeOlderActiveEmailChangeRequestsForUser(revokeCtx, database.RevokeOlderActiveEmailChangeRequestsForUserParams{
		UserID: userID,
		ID:     newRequestID,
	}); err != nil {
		return fmt.Errorf("revoke superseded email change requests: %w", err)
	}

	if err := tx.Commit(revokeCtx); err != nil {
		return fmt.Errorf("commit revoke superseded email change requests: %w", err)
	}
	return nil
}

func (s *Service) sendConfirmationEmail(ctx context.Context, toEmail, username, rawToken string, expiresAt time.Time) error {
	confirmURL := s.appBaseURL + "/confirm-email-change?token=" + url.QueryEscape(rawToken)
	return s.sender.SendVerification(ctx, mail.VerificationEmail{
		ToEmail:   toEmail,
		Username:  username,
		VerifyURL: confirmURL,
		ExpiresAt: expiresAt,
	})
}

func (s *Service) notifyPreviousAddress(ctx context.Context, userID pgtype.UUID, oldEmail, username string, changedAt time.Time) {
	notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if err := s.sender.SendEmailChangedNotice(notifyCtx, mail.EmailChangedNotice{
		ToEmail:   oldEmail,
		Username:  username,
		ChangedAt: changedAt,
	}); err != nil {
		// Best-effort post-commit notice: never log email addresses, tokens, or URLs.
		s.logger.Warn("previous email address notification failed",
			"request_id", sharedhttp.RequestIDFromContext(ctx),
			"user_id", sharedhttp.UUIDToString(userID),
			"error", err,
		)
	}
}

func (s *Service) cleanupUnsentRequest(ctx context.Context, requestID int64, userID pgtype.UUID, sendErr error) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	if delErr := s.directStore.DeleteEmailChangeRequestByID(cleanupCtx, requestID); delErr != nil {
		s.logger.Error("failed to delete unsent email change request",
			"request_id", sharedhttp.RequestIDFromContext(ctx),
			"user_id", sharedhttp.UUIDToString(userID),
			"error", delErr,
		)
	}
	s.logger.Error("email change confirmation delivery failed",
		"request_id", sharedhttp.RequestIDFromContext(ctx),
		"user_id", sharedhttp.UUIDToString(userID),
		"error", sendErr,
	)
}

func checkRateLimit(now time.Time, recentDesc []pgtype.Timestamptz) *RateLimitError {
	if len(recentDesc) > 0 && recentDesc[0].Valid {
		elapsed := now.Sub(recentDesc[0].Time)
		if elapsed < ResendCooldown {
			secs := int(math.Ceil((ResendCooldown - elapsed).Seconds()))
			if secs < 1 {
				secs = 1
			}
			return &RateLimitError{RetryAfterSeconds: secs}
		}
	}
	if len(recentDesc) >= ResendHourlyCap {
		oldest := recentDesc[ResendHourlyCap-1]
		if oldest.Valid {
			wait := ResendWindow - now.Sub(oldest.Time)
			secs := int(math.Ceil(wait.Seconds()))
			if secs < 1 {
				secs = 1
			}
			return &RateLimitError{RetryAfterSeconds: secs}
		}
		return &RateLimitError{RetryAfterSeconds: int(ResendWindow.Seconds())}
	}
	return nil
}

func generateTokenAndHash() (rawToken, tokenHash string, err error) {
	rawToken, err = verification.GenerateToken()
	if err != nil {
		return "", "", err
	}
	return rawToken, verification.HashToken(rawToken), nil
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func isEmailUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		switch pgErr.ConstraintName {
		case "users_email_key", "users_email_lower_idx":
			return true
		}
	}
	return false
}
