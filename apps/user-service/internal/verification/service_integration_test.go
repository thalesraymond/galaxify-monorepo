//go:build integration

package verification

import (
	"context"
	"errors"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/mail"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

var userSchemaDir = filepath.Join("..", "..", "sql", "schema")

func insertTestUser(t *testing.T, db *database.Queries, email, username string) database.User {
	t.Helper()
	u, err := db.InsertUser(context.Background(), database.InsertUserParams{
		ID:           pgtype.UUID{Bytes: uuid.New(), Valid: true},
		Email:        email,
		Username:     username,
		PasswordHash: "argon2id$stub",
	})
	if err != nil {
		t.Fatalf("InsertUser: %v", err)
	}
	return u
}

func extractToken(t *testing.T, verifyURL string) string {
	t.Helper()
	u, err := url.Parse(verifyURL)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	return u.Query().Get("token")
}

func TestIntegration_ConcurrentConfirm_ExactlyOneWins(t *testing.T) {
	pool := pgtest.New(t, userSchemaDir)
	db := database.New(pool)
	user := insertTestUser(t, db, "concurrent@example.com", "concurrent_user")
	if user.EmailVerified || user.EmailVerifiedAt.Valid {
		t.Fatalf("new user should start unverified: %+v", user)
	}

	sink := mail.NewMemorySink()
	svc := NewService(pool, func(tx pgx.Tx) Store { return database.New(tx) }, db, sink, "http://localhost:5173", nil)
	if err := svc.IssueForSignup(context.Background(), user.ID, user.Email, user.Username); err != nil {
		t.Fatalf("IssueForSignup: %v", err)
	}
	rawToken := extractToken(t, sink.Messages()[0].VerifyURL)

	pool2 := pgtest.NewPool(t, pool.Config().ConnString())
	svc2 := NewService(pool2, func(tx pgx.Tx) Store { return database.New(tx) }, database.New(pool2), sink, "http://localhost:5173", nil)

	start := make(chan struct{})
	results := make([]error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		results[0] = svc.Confirm(context.Background(), rawToken)
	}()
	go func() {
		defer wg.Done()
		<-start
		results[1] = svc2.Confirm(context.Background(), rawToken)
	}()
	close(start)
	wg.Wait()

	var okCount, reusedCount int
	for _, err := range results {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, ErrTokenReused):
			reusedCount++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if okCount != 1 || reusedCount != 1 {
		t.Fatalf("got ok=%d reused=%d, want 1 and 1 (results=%v)", okCount, reusedCount, results)
	}

	updated, err := db.GetUserByID(context.Background(), user.ID)
	if err != nil {
		t.Fatalf("GetUserByID: %v", err)
	}
	if !updated.EmailVerified || !updated.EmailVerifiedAt.Valid {
		t.Fatalf("expected user verified with timestamp, got %+v", updated)
	}
}

func TestIntegration_ResendCooldown_And_DeliveryFailureCleanup(t *testing.T) {
	pool := pgtest.New(t, userSchemaDir)
	db := database.New(pool)
	user := insertTestUser(t, db, "resend@example.com", "resend_user")

	sink := mail.NewMemorySink()
	svc := NewService(pool, func(tx pgx.Tx) Store { return database.New(tx) }, db, sink, "http://localhost:5173", nil)

	// Simulate failed delivery on resend: must return ErrDeliveryUnavailable and NOT burn cooldown quota.
	sink.SetError(errors.New("mail outage"))
	if err := svc.Resend(context.Background(), user.ID); !errors.Is(err, ErrDeliveryUnavailable) {
		t.Fatalf("failed delivery err = %v, want ErrDeliveryUnavailable", err)
	}

	// Recover delivery and immediately resend: must succeed because unsent row was deleted.
	sink.Reset()
	if err := svc.Resend(context.Background(), user.ID); err != nil {
		t.Fatalf("immediate resend after outage = %v, want nil", err)
	}

	// Next resend within 60s must be rate-limited.
	err := svc.Resend(context.Background(), user.ID)
	var rlErr *RateLimitError
	if !errors.As(err, &rlErr) || rlErr.RetryAfterSeconds < 1 {
		t.Fatalf("expected RateLimitError, got %v", err)
	}
}

func TestIntegration_EmailMismatch_DoesNotVerifyOrConsume(t *testing.T) {
	pool := pgtest.New(t, userSchemaDir)
	db := database.New(pool)
	user := insertTestUser(t, db, "old@example.com", "mismatch_user")

	sink := mail.NewMemorySink()
	svc := NewService(pool, func(tx pgx.Tx) Store { return database.New(tx) }, db, sink, "http://localhost:5173", nil)
	if err := svc.IssueForSignup(context.Background(), user.ID, user.Email, user.Username); err != nil {
		t.Fatalf("IssueForSignup: %v", err)
	}
	rawToken := extractToken(t, sink.Messages()[0].VerifyURL)

	if _, err := pool.Exec(context.Background(), `UPDATE users SET email = 'new@example.com' WHERE id = $1`, user.ID); err != nil {
		t.Fatalf("update email: %v", err)
	}

	if err := svc.Confirm(context.Background(), rawToken); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("Confirm err = %v, want ErrTokenInvalid", err)
	}

	updated, err := db.GetUserByID(context.Background(), user.ID)
	if err != nil {
		t.Fatalf("GetUserByID: %v", err)
	}
	if updated.EmailVerified {
		t.Fatal("user must remain unverified when email no longer matches")
	}

	// Confirming expired token returns ErrTokenExpired.
	if _, err := pool.Exec(context.Background(), `UPDATE email_verification_tokens SET expires_at = $1 WHERE token_hash = $2`, time.Now().Add(-time.Minute), HashToken(rawToken)); err != nil {
		t.Fatalf("expire token: %v", err)
	}
	if err := svc.Confirm(context.Background(), rawToken); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expired Confirm err = %v, want ErrTokenExpired", err)
	}
}
