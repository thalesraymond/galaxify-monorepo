package emailchange

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/mail"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/verification"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
)

type fakeTx struct {
	pgx.Tx
	committed  bool
	rolledBack bool
}

func (t *fakeTx) Commit(context.Context) error   { t.committed = true; return nil }
func (t *fakeTx) Rollback(context.Context) error { t.rolledBack = true; return nil }

type fakeTxStarter struct {
	lastTx *fakeTx
}

func (s *fakeTxStarter) Begin(context.Context) (pgx.Tx, error) {
	tx := &fakeTx{}
	s.lastTx = tx
	return tx, nil
}

type mockStore struct {
	users                 map[pgtype.UUID]*database.User
	requests              map[string]*database.EmailChangeRequest
	nextID                int64
	recentTimes           []pgtype.Timestamptz
	deletedIDs            []int64
	revokedVerifUserIDs   []pgtype.UUID
	deletedRefreshUserIDs []pgtype.UUID
	updateEmailErr        error
	now                   func() time.Time
}

func newMockStore(now func() time.Time, users ...database.User) *mockStore {
	s := &mockStore{
		users:    make(map[pgtype.UUID]*database.User),
		requests: make(map[string]*database.EmailChangeRequest),
		nextID:   1,
		now:      now,
	}
	for _, u := range users {
		cp := u
		s.users[u.ID] = &cp
	}
	return s
}

func (m *mockStore) GetUserByIDForUpdate(_ context.Context, id pgtype.UUID) (database.User, error) {
	u, ok := m.users[id]
	if !ok {
		return database.User{}, pgx.ErrNoRows
	}
	return *u, nil
}

func (m *mockStore) GetUserIDByNormalizedEmail(_ context.Context, email string) (pgtype.UUID, error) {
	norm := normalizeEmail(email)
	for _, u := range m.users {
		if normalizeEmail(u.Email) == norm {
			return u.ID, nil
		}
	}
	return pgtype.UUID{}, pgx.ErrNoRows
}

func (m *mockStore) UpdateUserEmailVerified(_ context.Context, arg database.UpdateUserEmailVerifiedParams) (database.User, error) {
	if m.updateEmailErr != nil {
		return database.User{}, m.updateEmailErr
	}
	u, ok := m.users[arg.ID]
	if !ok {
		return database.User{}, pgx.ErrNoRows
	}
	norm := normalizeEmail(arg.Email)
	for id, other := range m.users {
		if id != arg.ID && normalizeEmail(other.Email) == norm {
			return database.User{}, &pgconn.PgError{Code: "23505", ConstraintName: "users_email_lower_idx"}
		}
	}
	now := m.now()
	u.Email = arg.Email
	u.EmailVerified = true
	u.EmailVerifiedAt = pgtype.Timestamptz{Time: now, Valid: true}
	u.UpdatedAt = pgtype.Timestamptz{Time: now, Valid: true}
	return *u, nil
}

func (m *mockStore) InsertEmailChangeRequest(_ context.Context, arg database.InsertEmailChangeRequestParams) (database.EmailChangeRequest, error) {
	id := m.nextID
	m.nextID++
	row := &database.EmailChangeRequest{
		ID:        id,
		UserID:    arg.UserID,
		NewEmail:  arg.NewEmail,
		TokenHash: arg.TokenHash,
		ExpiresAt: arg.ExpiresAt,
		CreatedAt: pgtype.Timestamptz{Time: m.now(), Valid: true},
	}
	m.requests[arg.TokenHash] = row
	return *row, nil
}

func (m *mockStore) GetEmailChangeRequestByHash(_ context.Context, tokenHash string) (database.EmailChangeRequest, error) {
	row, ok := m.requests[tokenHash]
	if !ok {
		return database.EmailChangeRequest{}, pgx.ErrNoRows
	}
	return *row, nil
}

func (m *mockStore) GetEmailChangeRequestByHashForUpdate(ctx context.Context, tokenHash string) (database.EmailChangeRequest, error) {
	return m.GetEmailChangeRequestByHash(ctx, tokenHash)
}

func (m *mockStore) GetActiveEmailChangeRequestForUser(_ context.Context, arg database.GetActiveEmailChangeRequestForUserParams) (database.EmailChangeRequest, error) {
	var best *database.EmailChangeRequest
	for _, row := range m.requests {
		if row.UserID != arg.UserID || row.ConsumedAt.Valid || row.RevokedAt.Valid {
			continue
		}
		if !row.ExpiresAt.Valid || !row.ExpiresAt.Time.After(arg.ExpiresAt.Time) {
			continue
		}
		if best == nil || row.ID > best.ID {
			best = row
		}
	}
	if best == nil {
		return database.EmailChangeRequest{}, pgx.ErrNoRows
	}
	return *best, nil
}

func (m *mockStore) ConsumeEmailChangeRequest(_ context.Context, id int64) error {
	for _, row := range m.requests {
		if row.ID == id {
			row.ConsumedAt = pgtype.Timestamptz{Time: m.now(), Valid: true}
		}
	}
	return nil
}

func (m *mockStore) RevokeActiveEmailChangeRequestsForUser(_ context.Context, userID pgtype.UUID) error {
	for _, row := range m.requests {
		if row.UserID == userID && !row.ConsumedAt.Valid && !row.RevokedAt.Valid {
			row.RevokedAt = pgtype.Timestamptz{Time: m.now(), Valid: true}
		}
	}
	return nil
}

func (m *mockStore) RevokeOlderActiveEmailChangeRequestsForUser(_ context.Context, arg database.RevokeOlderActiveEmailChangeRequestsForUserParams) error {
	for _, row := range m.requests {
		if row.UserID == arg.UserID && row.ID < arg.ID && !row.ConsumedAt.Valid && !row.RevokedAt.Valid {
			row.RevokedAt = pgtype.Timestamptz{Time: m.now(), Valid: true}
		}
	}
	return nil
}

func (m *mockStore) RevokeOtherActiveEmailChangeRequestsForUser(_ context.Context, arg database.RevokeOtherActiveEmailChangeRequestsForUserParams) error {
	for _, row := range m.requests {
		if row.UserID == arg.UserID && row.ID != arg.ID && !row.ConsumedAt.Valid && !row.RevokedAt.Valid {
			row.RevokedAt = pgtype.Timestamptz{Time: m.now(), Valid: true}
		}
	}
	return nil
}

func (m *mockStore) DeleteEmailChangeRequestByID(_ context.Context, id int64) error {
	m.deletedIDs = append(m.deletedIDs, id)
	for k, row := range m.requests {
		if row.ID == id {
			delete(m.requests, k)
		}
	}
	return nil
}

func (m *mockStore) ListRecentEmailChangeRequestTimesForUser(_ context.Context, _ database.ListRecentEmailChangeRequestTimesForUserParams) ([]pgtype.Timestamptz, error) {
	return m.recentTimes, nil
}

func (m *mockStore) RevokeActiveEmailVerificationTokensForUser(_ context.Context, userID pgtype.UUID) error {
	m.revokedVerifUserIDs = append(m.revokedVerifUserIDs, userID)
	return nil
}

func (m *mockStore) DeleteRefreshTokensByUserID(_ context.Context, userID pgtype.UUID) error {
	m.deletedRefreshUserIDs = append(m.deletedRefreshUserIDs, userID)
	return nil
}

func extractTokenFromURL(t *testing.T, verifyURL string) string {
	t.Helper()
	u, err := url.Parse(verifyURL)
	if err != nil {
		t.Fatalf("parse verify url: %v", err)
	}
	if u.Path != "/confirm-email-change" {
		t.Fatalf("url path = %q, want /confirm-email-change", u.Path)
	}
	tok := u.Query().Get("token")
	if tok == "" {
		t.Fatalf("missing token query param in %q", verifyURL)
	}
	return tok
}

func mustHash(t *testing.T, pw string) string {
	t.Helper()
	h, err := auth.HashPassword(pw)
	if err != nil {
		t.Fatalf("HashPassword: %v", err)
	}
	return h
}

func TestRequestChange_And_Confirm_FullLifecycle(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	userID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	user := database.User{
		ID:            userID,
		Email:         "old@example.com",
		Username:      "spacecadet",
		PasswordHash:  mustHash(t, "secret123"),
		EmailVerified: false, // Unverified accounts are eligible.
	}
	store := newMockStore(func() time.Time { return now }, user)
	sink := mail.NewMemorySink()
	svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, sink, "http://localhost:5173", nil)
	svc.now = func() time.Time { return now }

	pending, err := svc.RequestChange(context.Background(), userID, "secret123", "  New@Example.COM ")
	if err != nil {
		t.Fatalf("RequestChange: %v", err)
	}
	if pending != "new@example.com" {
		t.Fatalf("pending = %q, want new@example.com", pending)
	}
	// Existing email MUST remain unchanged before confirmation.
	if store.users[userID].Email != "old@example.com" || store.users[userID].EmailVerified {
		t.Fatalf("user mutated before confirm: %+v", store.users[userID])
	}

	msgs := sink.Messages()
	if len(msgs) != 1 || msgs[0].ToEmail != "new@example.com" {
		t.Fatalf("messages = %+v", msgs)
	}
	rawToken := extractTokenFromURL(t, msgs[0].VerifyURL)
	if _, hasRaw := store.requests[rawToken]; hasRaw {
		t.Fatal("raw token must never be stored in DB")
	}
	if _, hasHash := store.requests[verification.HashToken(rawToken)]; !hasHash {
		t.Fatal("expected hashed token in DB")
	}

	res, err := svc.Confirm(context.Background(), rawToken)
	if err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	if res.Email != "new@example.com" || !res.EmailVerified {
		t.Fatalf("ConfirmResult = %+v", res)
	}
	if store.users[userID].Email != "new@example.com" || !store.users[userID].EmailVerified || !store.users[userID].EmailVerifiedAt.Valid {
		t.Fatalf("user not updated: %+v", store.users[userID])
	}
	if len(store.deletedRefreshUserIDs) != 1 || store.deletedRefreshUserIDs[0] != userID {
		t.Fatalf("expected refresh tokens revoked, got %v", store.deletedRefreshUserIDs)
	}
	if len(store.revokedVerifUserIDs) != 1 || store.revokedVerifUserIDs[0] != userID {
		t.Fatalf("expected stale verification tokens revoked, got %v", store.revokedVerifUserIDs)
	}
	notices := sink.Notices()
	if len(notices) != 1 || notices[0].ToEmail != "old@example.com" || notices[0].Username != "spacecadet" {
		t.Fatalf("notices = %+v, want notice to old@example.com", notices)
	}

	// Reusing the consumed token returns ErrTokenReused.
	if _, err := svc.Confirm(context.Background(), rawToken); !errors.Is(err, ErrTokenReused) {
		t.Fatalf("reuse err = %v, want ErrTokenReused", err)
	}
}

func TestRequestChange_Errors_And_RateLimits(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	userID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	otherID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	pwHash := mustHash(t, "secret123")
	baseUsers := []database.User{
		{ID: userID, Email: "pilot@example.com", Username: "pilot", PasswordHash: pwHash},
		{ID: otherID, Email: "taken@example.com", Username: "other", PasswordHash: pwHash},
	}

	t.Run("wrong password", func(t *testing.T) {
		store := newMockStore(func() time.Time { return now }, baseUsers...)
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, mail.NewMemorySink(), "http://localhost:5173", nil)
		if _, err := svc.RequestChange(context.Background(), userID, "wrong", "new@example.com"); !errors.Is(err, ErrInvalidCredentials) {
			t.Fatalf("err = %v, want ErrInvalidCredentials", err)
		}
	})

	t.Run("same email normalized", func(t *testing.T) {
		store := newMockStore(func() time.Time { return now }, baseUsers...)
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, mail.NewMemorySink(), "http://localhost:5173", nil)
		if _, err := svc.RequestChange(context.Background(), userID, "secret123", " PILOT@example.com "); !errors.Is(err, ErrSameEmail) {
			t.Fatalf("err = %v, want ErrSameEmail", err)
		}
	})

	t.Run("email already taken normalized", func(t *testing.T) {
		store := newMockStore(func() time.Time { return now }, baseUsers...)
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, mail.NewMemorySink(), "http://localhost:5173", nil)
		if _, err := svc.RequestChange(context.Background(), userID, "secret123", "TAKEN@example.com"); !errors.Is(err, ErrEmailTaken) {
			t.Fatalf("err = %v, want ErrEmailTaken", err)
		}
	})

	t.Run("cooldown 60s", func(t *testing.T) {
		store := newMockStore(func() time.Time { return now }, baseUsers...)
		store.recentTimes = []pgtype.Timestamptz{{Time: now.Add(-20 * time.Second), Valid: true}}
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, mail.NewMemorySink(), "http://localhost:5173", nil)
		svc.now = func() time.Time { return now }
		_, err := svc.RequestChange(context.Background(), userID, "secret123", "fresh@example.com")
		var rlErr *RateLimitError
		if !errors.As(err, &rlErr) || rlErr.RetryAfterSeconds != 40 {
			t.Fatalf("err = %v, want *RateLimitError(40)", err)
		}
	})

	t.Run("rate limit runs before email uniqueness check to prevent enumeration", func(t *testing.T) {
		store := newMockStore(func() time.Time { return now }, baseUsers...)
		store.recentTimes = []pgtype.Timestamptz{{Time: now.Add(-10 * time.Second), Valid: true}}
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, mail.NewMemorySink(), "http://localhost:5173", nil)
		svc.now = func() time.Time { return now }
		_, err := svc.RequestChange(context.Background(), userID, "secret123", "taken@example.com")
		var rlErr *RateLimitError
		if !errors.As(err, &rlErr) || rlErr.RetryAfterSeconds != 50 {
			t.Fatalf("err = %v, want *RateLimitError(50) rather than ErrEmailTaken", err)
		}
	})

	t.Run("hourly cap 5 per hour", func(t *testing.T) {
		store := newMockStore(func() time.Time { return now }, baseUsers...)
		store.recentTimes = []pgtype.Timestamptz{
			{Time: now.Add(-5 * time.Minute), Valid: true},
			{Time: now.Add(-15 * time.Minute), Valid: true},
			{Time: now.Add(-25 * time.Minute), Valid: true},
			{Time: now.Add(-35 * time.Minute), Valid: true},
			{Time: now.Add(-50 * time.Minute), Valid: true},
		}
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, mail.NewMemorySink(), "http://localhost:5173", nil)
		svc.now = func() time.Time { return now }
		_, err := svc.RequestChange(context.Background(), userID, "secret123", "fresh@example.com")
		var rlErr *RateLimitError
		if !errors.As(err, &rlErr) || rlErr.RetryAfterSeconds != 600 {
			t.Fatalf("err = %v, want *RateLimitError(600)", err)
		}
	})

	t.Run("delivery failure cleans up unsent row and redacts logs", func(t *testing.T) {
		store := newMockStore(func() time.Time { return now }, baseUsers...)
		sink := mail.NewMemorySink()
		sink.SetError(errors.New("smtp connection refused"))
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, sink, "http://localhost:5173", logger)

		_, err := svc.RequestChange(context.Background(), userID, "secret123", "fresh@example.com")
		if !errors.Is(err, ErrDeliveryUnavailable) {
			t.Fatalf("err = %v, want ErrDeliveryUnavailable", err)
		}
		if len(store.deletedIDs) != 1 || len(store.requests) != 0 {
			t.Fatalf("unsent row not cleaned up: deleted=%v remaining=%d", store.deletedIDs, len(store.requests))
		}
		logs := logBuf.String()
		if strings.Contains(logs, "confirm-email-change") || strings.Contains(logs, "token=") || strings.Contains(logs, "fresh@example.com") {
			t.Fatalf("logs leaked sensitive data: %s", logs)
		}
	})
}

func TestResend_PreservesPriorTokenOnDeliveryFailure_And_SupersedesOnSuccess(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	userID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	user := database.User{ID: userID, Email: "old@example.com", Username: "pilot", PasswordHash: mustHash(t, "secret123")}
	store := newMockStore(func() time.Time { return now }, user)
	sink := mail.NewMemorySink()
	svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, sink, "http://localhost:5173", nil)
	svc.now = func() time.Time { return now }

	// Resend with no pending request -> ErrNotPending.
	if _, err := svc.Resend(context.Background(), userID); !errors.Is(err, ErrNotPending) {
		t.Fatalf("Resend without pending err = %v, want ErrNotPending", err)
	}

	// Create initial pending request.
	if _, err := svc.RequestChange(context.Background(), userID, "secret123", "next@example.com"); err != nil {
		t.Fatalf("RequestChange: %v", err)
	}
	firstToken := extractTokenFromURL(t, sink.Messages()[0].VerifyURL)

	// Simulate delivery outage on Resend: must delete unsent row and KEEP firstToken active.
	sink.SetError(errors.New("mail outage"))
	if _, err := svc.Resend(context.Background(), userID); !errors.Is(err, ErrDeliveryUnavailable) {
		t.Fatalf("Resend outage err = %v, want ErrDeliveryUnavailable", err)
	}
	firstRow := store.requests[verification.HashToken(firstToken)]
	if firstRow == nil || firstRow.RevokedAt.Valid {
		t.Fatalf("prior active request must remain unrevoked after resend outage: %+v", firstRow)
	}

	// Recover delivery: Resend succeeds and revokes firstToken.
	sink.Reset()
	pending, err := svc.Resend(context.Background(), userID)
	if err != nil {
		t.Fatalf("Resend recovery: %v", err)
	}
	if pending != "next@example.com" {
		t.Fatalf("pending = %q, want next@example.com", pending)
	}
	secondToken := extractTokenFromURL(t, sink.Messages()[0].VerifyURL)

	// Superseded firstToken must be rejected as ErrTokenInvalid.
	if _, err := svc.Confirm(context.Background(), firstToken); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("Confirm(firstToken) = %v, want ErrTokenInvalid", err)
	}
	// Latest secondToken confirms cleanly.
	res, err := svc.Confirm(context.Background(), secondToken)
	if err != nil || res.Email != "next@example.com" {
		t.Fatalf("Confirm(secondToken) = (%+v, %v)", res, err)
	}
}

func TestCancel_Idempotent_And_RevokesActiveRequest(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	userID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	user := database.User{ID: userID, Email: "old@example.com", Username: "pilot", PasswordHash: mustHash(t, "secret123")}
	store := newMockStore(func() time.Time { return now }, user)
	sink := mail.NewMemorySink()
	svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, sink, "http://localhost:5173", nil)
	svc.now = func() time.Time { return now }

	// Idempotent when nothing pending.
	if err := svc.Cancel(context.Background(), userID); err != nil {
		t.Fatalf("Cancel (none pending): %v", err)
	}

	if _, err := svc.RequestChange(context.Background(), userID, "secret123", "next@example.com"); err != nil {
		t.Fatalf("RequestChange: %v", err)
	}
	tok := extractTokenFromURL(t, sink.Messages()[0].VerifyURL)

	if err := svc.Cancel(context.Background(), userID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if _, err := svc.Confirm(context.Background(), tok); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("Confirm after Cancel = %v, want ErrTokenInvalid", err)
	}
}

func TestConfirm_Expired_NoticeFailureBestEffort_And_ConflictPreservesToken(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	userA := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	userB := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	pwHash := mustHash(t, "secret123")

	t.Run("expired token", func(t *testing.T) {
		store := newMockStore(func() time.Time { return now }, database.User{ID: userA, Email: "a@example.com", Username: "a", PasswordHash: pwHash})
		sink := mail.NewMemorySink()
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, sink, "http://localhost:5173", nil)
		svc.now = func() time.Time { return now }

		if _, err := svc.RequestChange(context.Background(), userA, "secret123", "newa@example.com"); err != nil {
			t.Fatal(err)
		}
		tok := extractTokenFromURL(t, sink.Messages()[0].VerifyURL)
		svc.now = func() time.Time { return now.Add(DefaultTokenTTL + time.Second) }

		if _, err := svc.Confirm(context.Background(), tok); !errors.Is(err, ErrTokenExpired) {
			t.Fatalf("Confirm expired = %v, want ErrTokenExpired", err)
		}
	})

	t.Run("previous address notice failure does not roll back and redacts PII", func(t *testing.T) {
		store := newMockStore(func() time.Time { return now }, database.User{ID: userA, Email: "secret-old@example.com", Username: "a", PasswordHash: pwHash})
		sink := mail.NewMemorySink()
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, sink, "http://localhost:5173", logger)
		svc.now = func() time.Time { return now }

		if _, err := svc.RequestChange(context.Background(), userA, "secret123", "secret-new@example.com"); err != nil {
			t.Fatal(err)
		}
		tok := extractTokenFromURL(t, sink.Messages()[0].VerifyURL)

		sink.SetNoticeError(errors.New("relay timeout"))
		res, err := svc.Confirm(context.Background(), tok)
		if err != nil {
			t.Fatalf("Confirm must succeed despite notice failure: %v", err)
		}
		if res.Email != "secret-new@example.com" || !res.EmailVerified {
			t.Fatalf("res = %+v", res)
		}
		logs := logBuf.String()
		if strings.Contains(logs, "secret-old@example.com") || strings.Contains(logs, "secret-new@example.com") || strings.Contains(logs, tok) {
			t.Fatalf("logs leaked PII or token: %s", logs)
		}
	})

	t.Run("conflicting claim returns ErrEmailTaken without consuming token", func(t *testing.T) {
		store := newMockStore(func() time.Time { return now },
			database.User{ID: userA, Email: "a@example.com", Username: "a", PasswordHash: pwHash},
			database.User{ID: userB, Email: "b@example.com", Username: "b", PasswordHash: pwHash},
		)
		sink := mail.NewMemorySink()
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, sink, "http://localhost:5173", nil)
		svc.now = func() time.Time { return now }

		if _, err := svc.RequestChange(context.Background(), userA, "secret123", "shared@example.com"); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RequestChange(context.Background(), userB, "secret123", "shared@example.com"); err != nil {
			t.Fatal(err)
		}
		tokA := extractTokenFromURL(t, sink.Messages()[0].VerifyURL)
		tokB := extractTokenFromURL(t, sink.Messages()[1].VerifyURL)

		if _, err := svc.Confirm(context.Background(), tokA); err != nil {
			t.Fatalf("Confirm(A): %v", err)
		}
		if _, err := svc.Confirm(context.Background(), tokB); !errors.Is(err, ErrEmailTaken) {
			t.Fatalf("Confirm(B) = %v, want ErrEmailTaken", err)
		}
		// User B's token must NOT have been consumed.
		rowB := store.requests[verification.HashToken(tokB)]
		if rowB.ConsumedAt.Valid {
			t.Fatal("user B's token must not be consumed on ErrEmailTaken")
		}
	})
}
