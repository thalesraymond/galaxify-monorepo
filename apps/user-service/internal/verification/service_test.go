package verification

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
)

type fakeTx struct {
	committed  bool
	rolledBack bool
}

func (t *fakeTx) Begin(context.Context) (pgx.Tx, error) { return t, nil }
func (t *fakeTx) Commit(context.Context) error          { t.committed = true; return nil }
func (t *fakeTx) Rollback(context.Context) error        { t.rolledBack = true; return nil }
func (t *fakeTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, nil
}
func (t *fakeTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults { return nil }
func (t *fakeTx) LargeObjects() pgx.LargeObjects                       { return pgx.LargeObjects{} }
func (t *fakeTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	return nil, nil
}
func (t *fakeTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (t *fakeTx) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, nil }
func (t *fakeTx) QueryRow(context.Context, string, ...any) pgx.Row        { return nil }
func (t *fakeTx) Conn() *pgx.Conn                                         { return nil }

type fakeTxStarter struct {
	lastTx *fakeTx
}

func (s *fakeTxStarter) Begin(context.Context) (pgx.Tx, error) {
	tx := &fakeTx{}
	s.lastTx = tx
	return tx, nil
}

type mockStore struct {
	user             database.User
	userErr          error
	tokens           map[string]*database.EmailVerificationToken
	nextID           int64
	recentTimes      []pgtype.Timestamptz
	deletedIDs       []int64
	revokedUserIDs   []pgtype.UUID
	markAffected     int64
	markAffectedSet  bool
	consumeCalledIDs []int64
}

func newMockStore(user database.User) *mockStore {
	return &mockStore{
		user:   user,
		tokens: make(map[string]*database.EmailVerificationToken),
		nextID: 1,
	}
}

func (m *mockStore) GetUserByIDForUpdate(_ context.Context, _ pgtype.UUID) (database.User, error) {
	if m.userErr != nil {
		return database.User{}, m.userErr
	}
	return m.user, nil
}

func (m *mockStore) MarkUserEmailVerified(_ context.Context, arg database.MarkUserEmailVerifiedParams) (int64, error) {
	if m.markAffectedSet {
		return m.markAffected, nil
	}
	if m.user.ID == arg.ID && m.user.Email == arg.Email {
		m.user.EmailVerified = true
		return 1, nil
	}
	return 0, nil
}

func (m *mockStore) InsertEmailVerificationToken(_ context.Context, arg database.InsertEmailVerificationTokenParams) (database.EmailVerificationToken, error) {
	id := m.nextID
	m.nextID++
	row := &database.EmailVerificationToken{
		ID:        id,
		UserID:    arg.UserID,
		Email:     arg.Email,
		TokenHash: arg.TokenHash,
		ExpiresAt: arg.ExpiresAt,
	}
	m.tokens[arg.TokenHash] = row
	return *row, nil
}

func (m *mockStore) GetEmailVerificationTokenByHash(_ context.Context, tokenHash string) (database.EmailVerificationToken, error) {
	row, ok := m.tokens[tokenHash]
	if !ok {
		return database.EmailVerificationToken{}, pgx.ErrNoRows
	}
	return *row, nil
}

func (m *mockStore) GetEmailVerificationTokenByHashForUpdate(ctx context.Context, tokenHash string) (database.EmailVerificationToken, error) {
	return m.GetEmailVerificationTokenByHash(ctx, tokenHash)
}

func (m *mockStore) ConsumeEmailVerificationToken(_ context.Context, id int64) error {
	m.consumeCalledIDs = append(m.consumeCalledIDs, id)
	for _, row := range m.tokens {
		if row.ID == id {
			row.ConsumedAt = pgtype.Timestamptz{Time: time.Now(), Valid: true}
		}
	}
	return nil
}

func (m *mockStore) RevokeActiveEmailVerificationTokensForUser(_ context.Context, userID pgtype.UUID) error {
	m.revokedUserIDs = append(m.revokedUserIDs, userID)
	now := time.Now()
	for _, row := range m.tokens {
		if row.UserID == userID && !row.ConsumedAt.Valid && !row.RevokedAt.Valid {
			row.RevokedAt = pgtype.Timestamptz{Time: now, Valid: true}
		}
	}
	return nil
}

func (m *mockStore) DeleteEmailVerificationTokenByID(_ context.Context, id int64) error {
	m.deletedIDs = append(m.deletedIDs, id)
	for k, row := range m.tokens {
		if row.ID == id {
			delete(m.tokens, k)
		}
	}
	return nil
}

func (m *mockStore) ListRecentEmailVerificationTokenTimesForUser(_ context.Context, _ database.ListRecentEmailVerificationTokenTimesForUserParams) ([]pgtype.Timestamptz, error) {
	return m.recentTimes, nil
}

func extractTokenFromURL(t *testing.T, verifyURL string) string {
	t.Helper()
	u, err := url.Parse(verifyURL)
	if err != nil {
		t.Fatalf("parse verify url: %v", err)
	}
	tok := u.Query().Get("token")
	if tok == "" {
		t.Fatalf("missing token query param in %q", verifyURL)
	}
	return tok
}

func TestIssueForSignup_And_Confirm(t *testing.T) {
	userID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	user := database.User{ID: userID, Email: "pilot@example.com", Username: "spacecadet"}
	store := newMockStore(user)
	sink := mail.NewMemorySink()
	txStarter := &fakeTxStarter{}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	svc := NewService(txStarter, func(pgx.Tx) Store { return store }, store, sink, "http://localhost:5173", nil)
	svc.now = func() time.Time { return now }

	if err := svc.IssueForSignup(context.Background(), userID, "pilot@example.com", "spacecadet"); err != nil {
		t.Fatalf("IssueForSignup: %v", err)
	}
	if !txStarter.lastTx.committed {
		t.Fatal("expected issue tx to commit before sending")
	}

	msgs := sink.Messages()
	if len(msgs) != 1 {
		t.Fatalf("got %d emails, want 1", len(msgs))
	}
	rawToken := extractTokenFromURL(t, msgs[0].VerifyURL)

	// DB must store only the SHA-256 hash, never the raw token.
	if _, hasRaw := store.tokens[rawToken]; hasRaw {
		t.Fatal("raw token must not be stored in DB")
	}
	if _, hasHash := store.tokens[HashToken(rawToken)]; !hasHash {
		t.Fatal("expected hashed token in DB")
	}

	if err := svc.Confirm(context.Background(), rawToken); err != nil {
		t.Fatalf("Confirm: %v", err)
	}
	if !store.user.EmailVerified {
		t.Fatal("expected user.EmailVerified to be true")
	}

	// Reusing the same token must return ErrTokenReused.
	if err := svc.Confirm(context.Background(), rawToken); !errors.Is(err, ErrTokenReused) {
		t.Fatalf("reuse err = %v, want ErrTokenReused", err)
	}
}

func TestIssueForSignup_DeliveryFailureDeletesUnsentTokenAndRedactsLogs(t *testing.T) {
	userID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	user := database.User{ID: userID, Email: "pilot@example.com", Username: "spacecadet"}
	store := newMockStore(user)
	sink := mail.NewMemorySink()
	sink.SetError(errors.New("smtp connection refused"))

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, sink, "http://localhost:5173", logger)

	err := svc.IssueForSignup(context.Background(), userID, "pilot@example.com", "spacecadet")
	if !errors.Is(err, ErrDeliveryUnavailable) {
		t.Fatalf("err = %v, want ErrDeliveryUnavailable", err)
	}
	if len(store.deletedIDs) != 1 || len(store.tokens) != 0 {
		t.Fatalf("expected unsent token to be deleted, deletedIDs=%v tokens=%d", store.deletedIDs, len(store.tokens))
	}
	logOutput := logBuf.String()
	if strings.Contains(logOutput, "verify-email?token=") || strings.Contains(logOutput, "token=") {
		t.Fatalf("logs leaked verification token/URL: %s", logOutput)
	}
}

func TestResend_AlreadyVerified_Cooldown_HourlyCap_And_Revocation(t *testing.T) {
	userID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	t.Run("already verified", func(t *testing.T) {
		store := newMockStore(database.User{ID: userID, Email: "pilot@example.com", EmailVerified: true})
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, mail.NewMemorySink(), "http://localhost:5173", nil)
		if err := svc.Resend(context.Background(), userID); !errors.Is(err, ErrAlreadyVerified) {
			t.Fatalf("err = %v, want ErrAlreadyVerified", err)
		}
	})

	t.Run("cooldown 60s", func(t *testing.T) {
		store := newMockStore(database.User{ID: userID, Email: "pilot@example.com"})
		store.recentTimes = []pgtype.Timestamptz{{Time: now.Add(-25 * time.Second), Valid: true}}
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, mail.NewMemorySink(), "http://localhost:5173", nil)
		svc.now = func() time.Time { return now }

		err := svc.Resend(context.Background(), userID)
		var rlErr *RateLimitError
		if !errors.As(err, &rlErr) {
			t.Fatalf("err = %v, want *RateLimitError", err)
		}
		if rlErr.RetryAfterSeconds != 35 {
			t.Fatalf("RetryAfterSeconds = %d, want 35", rlErr.RetryAfterSeconds)
		}
	})

	t.Run("hourly cap 5 per hour", func(t *testing.T) {
		store := newMockStore(database.User{ID: userID, Email: "pilot@example.com"})
		store.recentTimes = []pgtype.Timestamptz{
			{Time: now.Add(-5 * time.Minute), Valid: true},
			{Time: now.Add(-15 * time.Minute), Valid: true},
			{Time: now.Add(-25 * time.Minute), Valid: true},
			{Time: now.Add(-35 * time.Minute), Valid: true},
			{Time: now.Add(-50 * time.Minute), Valid: true},
		}
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, mail.NewMemorySink(), "http://localhost:5173", nil)
		svc.now = func() time.Time { return now }

		err := svc.Resend(context.Background(), userID)
		var rlErr *RateLimitError
		if !errors.As(err, &rlErr) {
			t.Fatalf("err = %v, want *RateLimitError", err)
		}
		if rlErr.RetryAfterSeconds != 600 {
			t.Fatalf("RetryAfterSeconds = %d, want 600", rlErr.RetryAfterSeconds)
		}
	})

	t.Run("supersedes prior token", func(t *testing.T) {
		store := newMockStore(database.User{ID: userID, Email: "pilot@example.com", Username: "spacecadet"})
		sink := mail.NewMemorySink()
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, sink, "http://localhost:5173", nil)
		svc.now = func() time.Time { return now }

		if err := svc.IssueForSignup(context.Background(), userID, "pilot@example.com", "spacecadet"); err != nil {
			t.Fatal(err)
		}
		firstToken := extractTokenFromURL(t, sink.Messages()[0].VerifyURL)

		if err := svc.Resend(context.Background(), userID); err != nil {
			t.Fatalf("Resend: %v", err)
		}
		secondToken := extractTokenFromURL(t, sink.Messages()[1].VerifyURL)

		if err := svc.Confirm(context.Background(), firstToken); !errors.Is(err, ErrTokenInvalid) {
			t.Fatalf("superseded token err = %v, want ErrTokenInvalid", err)
		}
		if err := svc.Confirm(context.Background(), secondToken); err != nil {
			t.Fatalf("latest token Confirm: %v", err)
		}
	})
}

func TestConfirm_Expired_And_EmailMismatch(t *testing.T) {
	userID := pgtype.UUID{Bytes: uuid.New(), Valid: true}
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	t.Run("expired token", func(t *testing.T) {
		store := newMockStore(database.User{ID: userID, Email: "pilot@example.com", Username: "spacecadet"})
		sink := mail.NewMemorySink()
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, sink, "http://localhost:5173", nil)
		svc.now = func() time.Time { return now }

		if err := svc.IssueForSignup(context.Background(), userID, "pilot@example.com", "spacecadet"); err != nil {
			t.Fatal(err)
		}
		rawToken := extractTokenFromURL(t, sink.Messages()[0].VerifyURL)

		svc.now = func() time.Time { return now.Add(24*time.Hour + time.Second) }
		if err := svc.Confirm(context.Background(), rawToken); !errors.Is(err, ErrTokenExpired) {
			t.Fatalf("expired err = %v, want ErrTokenExpired", err)
		}
	})

	t.Run("email mismatch", func(t *testing.T) {
		store := newMockStore(database.User{ID: userID, Email: "pilot@example.com", Username: "spacecadet"})
		sink := mail.NewMemorySink()
		svc := NewService(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, sink, "http://localhost:5173", nil)
		svc.now = func() time.Time { return now }

		if err := svc.IssueForSignup(context.Background(), userID, "pilot@example.com", "spacecadet"); err != nil {
			t.Fatal(err)
		}
		rawToken := extractTokenFromURL(t, sink.Messages()[0].VerifyURL)

		// Simulate email changed before confirm.
		store.user.Email = "new@example.com"
		if err := svc.Confirm(context.Background(), rawToken); !errors.Is(err, ErrTokenInvalid) {
			t.Fatalf("email mismatch err = %v, want ErrTokenInvalid", err)
		}
		if store.user.EmailVerified {
			t.Fatal("user must not be marked verified on email mismatch")
		}
	})
}
