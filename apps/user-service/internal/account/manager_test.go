package account

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

const (
	testTraceparent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	testTracestate  = "vendor=galaxify"
)

type fakeTx struct {
	pgx.Tx
	committed  bool
	rolledBack bool
	commitErr  error
}

func (f *fakeTx) Commit(context.Context) error {
	if f.commitErr != nil {
		return f.commitErr
	}
	f.committed = true
	return nil
}

func (f *fakeTx) Rollback(context.Context) error {
	f.rolledBack = true
	return nil
}

type fakeTxStarter struct {
	tx       *fakeTx
	beginErr error
	begins   int
	onBegin  func()
}

func (f *fakeTxStarter) Begin(context.Context) (pgx.Tx, error) {
	f.begins++
	if f.onBegin != nil {
		f.onBegin()
	}
	if f.beginErr != nil {
		return nil, f.beginErr
	}
	if f.tx == nil {
		f.tx = &fakeTx{}
	}
	return f.tx, nil
}

type fakeStore struct {
	insertUser                         func(context.Context, database.InsertUserParams) (database.User, error)
	getUserByID                        func(context.Context, pgtype.UUID) (database.User, error)
	updateUserUsername                 func(context.Context, database.UpdateUserUsernameParams) (database.User, error)
	deleteUserByID                     func(context.Context, pgtype.UUID) error
	insertOutbox                       func(context.Context, database.InsertOutboxParams) error
	getActiveEmailChangeRequestForUser func(context.Context, database.GetActiveEmailChangeRequestForUserParams) (database.EmailChangeRequest, error)
}

func (f *fakeStore) InsertUser(ctx context.Context, arg database.InsertUserParams) (database.User, error) {
	if f.insertUser != nil {
		return f.insertUser(ctx, arg)
	}
	return database.User{}, errors.New("unexpected InsertUser call")
}

func (f *fakeStore) GetUserByID(ctx context.Context, id pgtype.UUID) (database.User, error) {
	if f.getUserByID != nil {
		return f.getUserByID(ctx, id)
	}
	return database.User{}, errors.New("unexpected GetUserByID call")
}

func (f *fakeStore) UpdateUserUsername(ctx context.Context, arg database.UpdateUserUsernameParams) (database.User, error) {
	if f.updateUserUsername != nil {
		return f.updateUserUsername(ctx, arg)
	}
	return database.User{}, errors.New("unexpected UpdateUserUsername call")
}

func (f *fakeStore) DeleteUserByID(ctx context.Context, id pgtype.UUID) error {
	if f.deleteUserByID != nil {
		return f.deleteUserByID(ctx, id)
	}
	return errors.New("unexpected DeleteUserByID call")
}

func (f *fakeStore) InsertOutbox(ctx context.Context, arg database.InsertOutboxParams) error {
	if f.insertOutbox != nil {
		return f.insertOutbox(ctx, arg)
	}
	return errors.New("unexpected InsertOutbox call")
}

func (f *fakeStore) GetActiveEmailChangeRequestForUser(ctx context.Context, arg database.GetActiveEmailChangeRequestForUserParams) (database.EmailChangeRequest, error) {
	if f.getActiveEmailChangeRequestForUser != nil {
		return f.getActiveEmailChangeRequestForUser(ctx, arg)
	}
	return database.EmailChangeRequest{}, pgx.ErrNoRows
}

func tracedRequestContext(reqID string) context.Context {
	ctx := sharedhttp.WithRequestID(context.Background(), reqID)
	return telemetry.ExtractTraceContext(ctx, testTraceparent, testTracestate)
}

func withHashPassword(t *testing.T, fn func(string) (string, error)) {
	t.Helper()
	prev := hashPassword
	hashPassword = fn
	t.Cleanup(func() { hashPassword = prev })
}

func TestManager_Get(t *testing.T) {
	userID := uuid.New()
	pgID := pgtype.UUID{Bytes: userID, Valid: true}
	createdAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	updatedAt := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	verifiedAt := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	storeErr := errors.New("database down")

	tests := []struct {
		name    string
		setup   func(*fakeStore)
		wantErr error
		check   func(*testing.T, Account)
	}{
		{
			name: "returns verified account",
			setup: func(s *fakeStore) {
				s.getUserByID = func(_ context.Context, id pgtype.UUID) (database.User, error) {
					if id != pgID {
						t.Errorf("id = %v, want %v", id, pgID)
					}
					return database.User{
						ID:              pgID,
						Email:           "pilot@example.com",
						Username:        "spacecadet",
						EmailVerified:   true,
						EmailVerifiedAt: pgtype.Timestamptz{Time: verifiedAt, Valid: true},
						CreatedAt:       pgtype.Timestamptz{Time: createdAt, Valid: true},
						UpdatedAt:       pgtype.Timestamptz{Time: updatedAt, Valid: true},
					}, nil
				}
			},
			check: func(t *testing.T, got Account) {
				if got.ID != userID {
					t.Errorf("ID = %v, want %v", got.ID, userID)
				}
				if got.Email != "pilot@example.com" || got.Username != "spacecadet" {
					t.Errorf("identity = %q / %q", got.Email, got.Username)
				}
				if !got.EmailVerified || got.EmailVerifiedAt == nil || !got.EmailVerifiedAt.Equal(verifiedAt) {
					t.Errorf("verification = %v / %v, want true / %v", got.EmailVerified, got.EmailVerifiedAt, verifiedAt)
				}
				if !got.CreatedAt.Equal(createdAt) || !got.UpdatedAt.Equal(updatedAt) {
					t.Errorf("timestamps = %v / %v", got.CreatedAt, got.UpdatedAt)
				}
			},
		},
		{
			name: "returns unverified account with nil timestamp",
			setup: func(s *fakeStore) {
				s.getUserByID = func(_ context.Context, id pgtype.UUID) (database.User, error) {
					return database.User{
						ID:        pgID,
						Email:     "pilot@example.com",
						Username:  "spacecadet",
						CreatedAt: pgtype.Timestamptz{Time: createdAt, Valid: true},
						UpdatedAt: pgtype.Timestamptz{Time: updatedAt, Valid: true},
					}, nil
				}
			},
			check: func(t *testing.T, got Account) {
				if got.EmailVerified || got.EmailVerifiedAt != nil {
					t.Errorf("verification = %v / %v, want false / nil", got.EmailVerified, got.EmailVerifiedAt)
				}
			},
		},
		{
			name: "returns pending email when active request exists",
			setup: func(s *fakeStore) {
				s.getUserByID = func(_ context.Context, id pgtype.UUID) (database.User, error) {
					return database.User{
						ID:        pgID,
						Email:     "pilot@example.com",
						Username:  "spacecadet",
						CreatedAt: pgtype.Timestamptz{Time: createdAt, Valid: true},
						UpdatedAt: pgtype.Timestamptz{Time: updatedAt, Valid: true},
					}, nil
				}
				s.getActiveEmailChangeRequestForUser = func(_ context.Context, arg database.GetActiveEmailChangeRequestForUserParams) (database.EmailChangeRequest, error) {
					if arg.UserID != pgID {
						t.Errorf("pending email lookup user_id = %v, want %v", arg.UserID, pgID)
					}
					return database.EmailChangeRequest{NewEmail: "new@example.com"}, nil
				}
			},
			check: func(t *testing.T, got Account) {
				if got.PendingEmail == nil || *got.PendingEmail != "new@example.com" {
					t.Errorf("PendingEmail = %v, want new@example.com", got.PendingEmail)
				}
			},
		},
		{
			name: "maps ErrNoRows to ErrNotFound",
			setup: func(s *fakeStore) {
				s.getUserByID = func(context.Context, pgtype.UUID) (database.User, error) {
					return database.User{}, pgx.ErrNoRows
				}
			},
			wantErr: ErrNotFound,
		},
		{
			name: "wraps store error",
			setup: func(s *fakeStore) {
				s.getUserByID = func(context.Context, pgtype.UUID) (database.User, error) {
					return database.User{}, storeErr
				}
			},
			wantErr: storeErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{}
			tt.setup(store)
			mgr := NewManager(store, &fakeTxStarter{}, func(pgx.Tx) Store { return store })

			got, err := mgr.Get(context.Background(), userID)
			assertErr(t, err, tt.wantErr)
			if tt.check != nil {
				tt.check(t, got)
			}
		})
	}
}

func TestManager_Register(t *testing.T) {
	createdAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	updatedAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

	t.Run("normalizes email hashes password before tx stages outbox with trace context and commits", func(t *testing.T) {
		var order []string
		var inserted database.InsertUserParams
		var outboxArg database.InsertOutboxParams
		var txStoreUsed bool

		origHash := hashPassword
		withHashPassword(t, func(password string) (string, error) {
			order = append(order, "hash")
			return origHash(password)
		})

		store := &fakeStore{}
		txStore := &fakeStore{
			insertUser: func(_ context.Context, arg database.InsertUserParams) (database.User, error) {
				order = append(order, "insert")
				txStoreUsed = true
				inserted = arg
				return database.User{
					ID:           arg.ID,
					Email:        arg.Email,
					Username:     arg.Username,
					PasswordHash: arg.PasswordHash,
					CreatedAt:    pgtype.Timestamptz{Time: createdAt, Valid: true},
					UpdatedAt:    pgtype.Timestamptz{Time: updatedAt, Valid: true},
				}, nil
			},
			insertOutbox: func(_ context.Context, arg database.InsertOutboxParams) error {
				order = append(order, "outbox")
				outboxArg = arg
				return nil
			},
		}
		starter := &fakeTxStarter{
			onBegin: func() { order = append(order, "begin") },
		}
		mgr := NewManager(store, starter, func(pgx.Tx) Store { return txStore })

		ctx := tracedRequestContext("req-register-1")
		got, err := mgr.Register(ctx, RegisterInput{
			Email:    "  Pilot@Example.COM ",
			Username: "spacecadet",
			Password: "secret123",
		})
		if err != nil {
			t.Fatalf("Register returned error: %v", err)
		}
		if len(order) != 4 || order[0] != "hash" || order[1] != "begin" || order[2] != "insert" || order[3] != "outbox" {
			t.Fatalf("call order = %v, want [hash begin insert outbox]", order)
		}
		if !txStoreUsed {
			t.Fatal("expected registration to use tx-bound store")
		}
		if !starter.tx.committed {
			t.Fatal("expected transaction to commit")
		}
		if inserted.Email != "pilot@example.com" {
			t.Errorf("inserted email = %q, want pilot@example.com", inserted.Email)
		}
		if inserted.Username != "spacecadet" {
			t.Errorf("inserted username = %q, want spacecadet", inserted.Username)
		}
		if !inserted.ID.Valid || got.ID != uuid.UUID(inserted.ID.Bytes) {
			t.Errorf("account ID = %v, inserted = %v", got.ID, inserted.ID)
		}
		match, err := auth.ComparePasswordAndHash("secret123", inserted.PasswordHash)
		if err != nil || !match {
			t.Fatalf("stored password hash did not verify: match=%v err=%v", match, err)
		}
		if got.Email != "pilot@example.com" || got.Username != "spacecadet" {
			t.Errorf("account = %+v", got)
		}
		if !got.CreatedAt.Equal(createdAt) || !got.UpdatedAt.Equal(updatedAt) {
			t.Errorf("timestamps = %v / %v", got.CreatedAt, got.UpdatedAt)
		}

		if outboxArg.EventType != userCreatedEventType {
			t.Errorf("event_type = %q, want %q", outboxArg.EventType, userCreatedEventType)
		}
		if !outboxArg.EventID.Valid {
			t.Error("expected valid event_id")
		}
		if !outboxArg.RequestID.Valid || outboxArg.RequestID.String != "req-register-1" {
			t.Errorf("request_id = %+v, want req-register-1", outboxArg.RequestID)
		}
		if !outboxArg.Traceparent.Valid || outboxArg.Traceparent.String != testTraceparent {
			t.Errorf("traceparent = %+v, want %q", outboxArg.Traceparent, testTraceparent)
		}
		if !outboxArg.Tracestate.Valid || outboxArg.Tracestate.String != testTracestate {
			t.Errorf("tracestate = %+v, want %q", outboxArg.Tracestate, testTracestate)
		}
		var payload events.UserCreated
		if err := json.Unmarshal(outboxArg.Payload, &payload); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if payload.Version != 1 || payload.UserID != got.ID.String() || payload.Email != "pilot@example.com" || payload.Username != "spacecadet" {
			t.Errorf("payload = %+v", payload)
		}
	})

	t.Run("leaves outbox metadata NULL when context has no request ID or trace", func(t *testing.T) {
		var outboxArg database.InsertOutboxParams
		txStore := &fakeStore{
			insertUser: func(_ context.Context, arg database.InsertUserParams) (database.User, error) {
				return database.User{ID: arg.ID, Email: arg.Email, Username: arg.Username}, nil
			},
			insertOutbox: func(_ context.Context, arg database.InsertOutboxParams) error {
				outboxArg = arg
				return nil
			},
		}
		mgr := NewManager(&fakeStore{}, &fakeTxStarter{}, func(pgx.Tx) Store { return txStore })

		if _, err := mgr.Register(context.Background(), RegisterInput{
			Email:    "pilot@example.com",
			Username: "spacecadet",
			Password: "secret123",
		}); err != nil {
			t.Fatalf("Register returned error: %v", err)
		}
		if outboxArg.RequestID.Valid || outboxArg.Traceparent.Valid || outboxArg.Tracestate.Valid {
			t.Errorf("expected invalid pgtype.Text metadata on empty context, got req=%+v tp=%+v ts=%+v",
				outboxArg.RequestID, outboxArg.Traceparent, outboxArg.Tracestate)
		}
	})

	t.Run("hash failure aborts before opening tx", func(t *testing.T) {
		hashErr := errors.New("argon2 failed")
		withHashPassword(t, func(string) (string, error) { return "", hashErr })
		starter := &fakeTxStarter{}
		mgr := NewManager(&fakeStore{}, starter, func(pgx.Tx) Store { return &fakeStore{} })

		_, err := mgr.Register(context.Background(), RegisterInput{
			Email:    "pilot@example.com",
			Username: "spacecadet",
			Password: "secret123",
		})
		assertErr(t, err, hashErr)
		if starter.begins != 0 {
			t.Errorf("Begin called %d times, want 0", starter.begins)
		}
	})

	unknownUniqueErr := &pgconn.PgError{Code: "23505", ConstraintName: "other_constraint"}
	nonUniquePgErr := &pgconn.PgError{Code: "23503", ConstraintName: "users_email_key"}
	insertErr := errors.New("insert failed")
	outboxErr := errors.New("outbox down")
	beginErr := errors.New("pool exhausted")
	commitErr := errors.New("commit failed")

	tests := []struct {
		name           string
		setup          func(*fakeStore, *fakeTxStarter)
		wantErr        error
		notAccountErrs bool
		noCommit       bool
		checkRoll      bool
	}{
		{
			name: "maps email unique violation to ErrEmailTaken",
			setup: func(s *fakeStore, _ *fakeTxStarter) {
				s.insertUser = func(context.Context, database.InsertUserParams) (database.User, error) {
					return database.User{}, &pgconn.PgError{Code: "23505", ConstraintName: "users_email_key"}
				}
			},
			wantErr:   ErrEmailTaken,
			noCommit:  true,
			checkRoll: true,
		},
		{
			name: "maps normalized email unique index violation to ErrEmailTaken",
			setup: func(s *fakeStore, _ *fakeTxStarter) {
				s.insertUser = func(context.Context, database.InsertUserParams) (database.User, error) {
					return database.User{}, &pgconn.PgError{Code: "23505", ConstraintName: "users_email_lower_idx"}
				}
			},
			wantErr:   ErrEmailTaken,
			noCommit:  true,
			checkRoll: true,
		},
		{
			name: "maps username unique violation to ErrUsernameTaken",
			setup: func(s *fakeStore, _ *fakeTxStarter) {
				s.insertUser = func(context.Context, database.InsertUserParams) (database.User, error) {
					return database.User{}, &pgconn.PgError{Code: "23505", ConstraintName: "users_username_lower_idx"}
				}
			},
			wantErr:   ErrUsernameTaken,
			noCommit:  true,
			checkRoll: true,
		},
		{
			name: "does not swallow unknown unique constraint",
			setup: func(s *fakeStore, _ *fakeTxStarter) {
				s.insertUser = func(context.Context, database.InsertUserParams) (database.User, error) {
					return database.User{}, unknownUniqueErr
				}
			},
			wantErr:        unknownUniqueErr,
			notAccountErrs: true,
			noCommit:       true,
			checkRoll:      true,
		},
		{
			name: "does not map non-23505 PgError even if constraint name matches",
			setup: func(s *fakeStore, _ *fakeTxStarter) {
				s.insertUser = func(context.Context, database.InsertUserParams) (database.User, error) {
					return database.User{}, nonUniquePgErr
				}
			},
			wantErr:        nonUniquePgErr,
			notAccountErrs: true,
			noCommit:       true,
			checkRoll:      true,
		},
		{
			name: "wraps generic insert error and rolls back",
			setup: func(s *fakeStore, _ *fakeTxStarter) {
				s.insertUser = func(context.Context, database.InsertUserParams) (database.User, error) {
					return database.User{}, insertErr
				}
			},
			wantErr:        insertErr,
			notAccountErrs: true,
			noCommit:       true,
			checkRoll:      true,
		},
		{
			name: "outbox insert failure rolls back",
			setup: func(s *fakeStore, _ *fakeTxStarter) {
				s.insertUser = func(_ context.Context, arg database.InsertUserParams) (database.User, error) {
					return database.User{ID: arg.ID, Email: arg.Email, Username: arg.Username}, nil
				}
				s.insertOutbox = func(context.Context, database.InsertOutboxParams) error {
					return outboxErr
				}
			},
			wantErr:   outboxErr,
			noCommit:  true,
			checkRoll: true,
		},
		{
			name: "begin failure",
			setup: func(_ *fakeStore, starter *fakeTxStarter) {
				starter.beginErr = beginErr
			},
			wantErr: beginErr,
		},
		{
			name: "commit failure rolls back",
			setup: func(s *fakeStore, starter *fakeTxStarter) {
				starter.tx = &fakeTx{commitErr: commitErr}
				s.insertUser = func(_ context.Context, arg database.InsertUserParams) (database.User, error) {
					return database.User{ID: arg.ID, Email: arg.Email, Username: arg.Username}, nil
				}
				s.insertOutbox = func(context.Context, database.InsertOutboxParams) error {
					return nil
				}
			},
			wantErr:   commitErr,
			noCommit:  true,
			checkRoll: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			txStore := &fakeStore{}
			starter := &fakeTxStarter{}
			tt.setup(txStore, starter)
			mgr := NewManager(&fakeStore{}, starter, func(pgx.Tx) Store { return txStore })

			_, err := mgr.Register(context.Background(), RegisterInput{
				Email:    "pilot@example.com",
				Username: "spacecadet",
				Password: "secret123",
			})
			assertErr(t, err, tt.wantErr)
			if tt.notAccountErrs {
				if errors.Is(err, ErrEmailTaken) || errors.Is(err, ErrUsernameTaken) {
					t.Errorf("err = %v unexpectedly matched email/username sentinel", err)
				}
			}
			if tt.noCommit && starter.tx != nil && starter.tx.committed {
				t.Error("transaction committed on error path")
			}
			if tt.checkRoll && (starter.tx == nil || !starter.tx.rolledBack) {
				t.Error("expected transaction rollback on error path")
			}
		})
	}
}

func TestManager_UpdateUsername(t *testing.T) {
	userID := uuid.New()
	pgID := pgtype.UUID{Bytes: userID, Valid: true}
	unknownUniqueErr := &pgconn.PgError{Code: "23505", ConstraintName: "other_constraint"}
	storeErr := errors.New("database down")

	tests := []struct {
		name           string
		setup          func(*fakeStore)
		wantErr        error
		notAccountErrs bool
		check          func(*testing.T, Account)
	}{
		{
			name: "updates username",
			setup: func(s *fakeStore) {
				s.updateUserUsername = func(_ context.Context, arg database.UpdateUserUsernameParams) (database.User, error) {
					if arg.ID != pgID {
						t.Errorf("id = %v, want %v", arg.ID, pgID)
					}
					if arg.Username != "new_name" {
						t.Errorf("username = %q, want new_name", arg.Username)
					}
					return database.User{ID: pgID, Email: "pilot@example.com", Username: arg.Username}, nil
				}
			},
			check: func(t *testing.T, got Account) {
				if got.ID != userID || got.Username != "new_name" {
					t.Errorf("account = %+v", got)
				}
			},
		},
		{
			name: "updates username and preserves pending email",
			setup: func(s *fakeStore) {
				s.updateUserUsername = func(_ context.Context, arg database.UpdateUserUsernameParams) (database.User, error) {
					return database.User{ID: pgID, Email: "pilot@example.com", Username: arg.Username}, nil
				}
				s.getActiveEmailChangeRequestForUser = func(_ context.Context, arg database.GetActiveEmailChangeRequestForUserParams) (database.EmailChangeRequest, error) {
					if arg.UserID != pgID {
						t.Errorf("pending email lookup user_id = %v, want %v", arg.UserID, pgID)
					}
					return database.EmailChangeRequest{NewEmail: "new@example.com"}, nil
				}
			},
			check: func(t *testing.T, got Account) {
				if got.PendingEmail == nil || *got.PendingEmail != "new@example.com" {
					t.Errorf("PendingEmail = %v, want new@example.com", got.PendingEmail)
				}
			},
		},
		{
			name: "maps ErrNoRows to ErrNotFound",
			setup: func(s *fakeStore) {
				s.updateUserUsername = func(context.Context, database.UpdateUserUsernameParams) (database.User, error) {
					return database.User{}, pgx.ErrNoRows
				}
			},
			wantErr: ErrNotFound,
		},
		{
			name: "maps username unique violation to ErrUsernameTaken",
			setup: func(s *fakeStore) {
				s.updateUserUsername = func(context.Context, database.UpdateUserUsernameParams) (database.User, error) {
					return database.User{}, &pgconn.PgError{Code: "23505", ConstraintName: "users_username_lower_idx"}
				}
			},
			wantErr: ErrUsernameTaken,
		},
		{
			name: "does not swallow unknown unique constraint",
			setup: func(s *fakeStore) {
				s.updateUserUsername = func(context.Context, database.UpdateUserUsernameParams) (database.User, error) {
					return database.User{}, unknownUniqueErr
				}
			},
			wantErr:        unknownUniqueErr,
			notAccountErrs: true,
		},
		{
			name: "wraps store error",
			setup: func(s *fakeStore) {
				s.updateUserUsername = func(context.Context, database.UpdateUserUsernameParams) (database.User, error) {
					return database.User{}, storeErr
				}
			},
			wantErr: storeErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{}
			tt.setup(store)
			mgr := NewManager(store, &fakeTxStarter{}, func(pgx.Tx) Store { return store })

			got, err := mgr.UpdateUsername(context.Background(), userID, "new_name")
			assertErr(t, err, tt.wantErr)
			if tt.notAccountErrs {
				if errors.Is(err, ErrEmailTaken) || errors.Is(err, ErrUsernameTaken) {
					t.Errorf("err = %v unexpectedly matched email/username sentinel", err)
				}
			}
			if tt.check != nil {
				tt.check(t, got)
			}
		})
	}
}

func TestManager_Delete(t *testing.T) {
	userID := uuid.New()
	pgID := pgtype.UUID{Bytes: userID, Valid: true}
	passwordHash, err := auth.HashPassword("secret123")
	if err != nil {
		t.Fatalf("hash test password: %v", err)
	}

	t.Run("verifies password outside tx deletes account stages outbox with trace context and commits", func(t *testing.T) {
		var order []string
		var outboxArg database.InsertOutboxParams

		store := &fakeStore{
			getUserByID: func(_ context.Context, id pgtype.UUID) (database.User, error) {
				order = append(order, "get")
				if id != pgID {
					t.Errorf("id = %v, want %v", id, pgID)
				}
				return database.User{ID: pgID, PasswordHash: passwordHash}, nil
			},
		}
		txStore := &fakeStore{
			deleteUserByID: func(_ context.Context, id pgtype.UUID) error {
				order = append(order, "delete")
				if id != pgID {
					t.Errorf("delete id = %v, want %v", id, pgID)
				}
				return nil
			},
			insertOutbox: func(_ context.Context, arg database.InsertOutboxParams) error {
				order = append(order, "outbox")
				outboxArg = arg
				return nil
			},
		}
		starter := &fakeTxStarter{
			onBegin: func() { order = append(order, "begin") },
		}
		mgr := NewManager(store, starter, func(pgx.Tx) Store { return txStore })

		ctx := tracedRequestContext("req-delete-1")
		if err := mgr.Delete(ctx, userID, "secret123"); err != nil {
			t.Fatalf("Delete returned error: %v", err)
		}
		if len(order) != 4 || order[0] != "get" || order[1] != "begin" || order[2] != "delete" || order[3] != "outbox" {
			t.Fatalf("call order = %v, want [get begin delete outbox]", order)
		}
		if !starter.tx.committed {
			t.Fatal("expected transaction to commit")
		}
		if outboxArg.EventType != userDeletedEventType {
			t.Errorf("event_type = %q, want %q", outboxArg.EventType, userDeletedEventType)
		}
		if !outboxArg.EventID.Valid {
			t.Error("expected valid event_id")
		}
		if !outboxArg.RequestID.Valid || outboxArg.RequestID.String != "req-delete-1" {
			t.Errorf("request_id = %+v, want req-delete-1", outboxArg.RequestID)
		}
		if !outboxArg.Traceparent.Valid || outboxArg.Traceparent.String != testTraceparent {
			t.Errorf("traceparent = %+v, want %q", outboxArg.Traceparent, testTraceparent)
		}
		if !outboxArg.Tracestate.Valid || outboxArg.Tracestate.String != testTracestate {
			t.Errorf("tracestate = %+v, want %q", outboxArg.Tracestate, testTracestate)
		}
		var payload events.UserDeleted
		if err := json.Unmarshal(outboxArg.Payload, &payload); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if payload.Version != 1 || payload.UserID != userID.String() {
			t.Errorf("payload = %+v", payload)
		}
	})

	getErr := errors.New("database down")
	beginErr := errors.New("pool exhausted")
	deleteErr := errors.New("delete failed")
	outboxErr := errors.New("outbox down")
	commitErr := errors.New("commit failed")

	tests := []struct {
		name      string
		password  string
		setup     func(*fakeStore, *fakeStore, *fakeTxStarter)
		wantErr   error
		noBegin   bool
		noCommit  bool
		checkRoll bool
	}{
		{
			name:     "maps ErrNoRows to ErrNotFound before opening tx",
			password: "secret123",
			setup: func(s, _ *fakeStore, _ *fakeTxStarter) {
				s.getUserByID = func(context.Context, pgtype.UUID) (database.User, error) {
					return database.User{}, pgx.ErrNoRows
				}
			},
			wantErr: ErrNotFound,
			noBegin: true,
		},
		{
			name:     "wrong password returns ErrInvalidCredentials before opening tx",
			password: "wrongpassword",
			setup: func(s, _ *fakeStore, _ *fakeTxStarter) {
				s.getUserByID = func(context.Context, pgtype.UUID) (database.User, error) {
					return database.User{ID: pgID, PasswordHash: passwordHash}, nil
				}
			},
			wantErr: ErrInvalidCredentials,
			noBegin: true,
		},
		{
			name:     "get error aborts before opening tx",
			password: "secret123",
			setup: func(s, _ *fakeStore, _ *fakeTxStarter) {
				s.getUserByID = func(context.Context, pgtype.UUID) (database.User, error) {
					return database.User{}, getErr
				}
			},
			wantErr: getErr,
			noBegin: true,
		},
		{
			name:     "malformed password hash aborts before opening tx",
			password: "secret123",
			setup: func(s, _ *fakeStore, _ *fakeTxStarter) {
				s.getUserByID = func(context.Context, pgtype.UUID) (database.User, error) {
					return database.User{ID: pgID, PasswordHash: "not-a-valid-argon2-hash"}, nil
				}
			},
			wantErr: errAny,
			noBegin: true,
		},
		{
			name:     "begin error",
			password: "secret123",
			setup: func(s, _ *fakeStore, starter *fakeTxStarter) {
				s.getUserByID = func(context.Context, pgtype.UUID) (database.User, error) {
					return database.User{ID: pgID, PasswordHash: passwordHash}, nil
				}
				starter.beginErr = beginErr
			},
			wantErr: beginErr,
		},
		{
			name:     "delete failure rolls back",
			password: "secret123",
			setup: func(s, txStore *fakeStore, _ *fakeTxStarter) {
				s.getUserByID = func(context.Context, pgtype.UUID) (database.User, error) {
					return database.User{ID: pgID, PasswordHash: passwordHash}, nil
				}
				txStore.deleteUserByID = func(context.Context, pgtype.UUID) error {
					return deleteErr
				}
			},
			wantErr:   deleteErr,
			noCommit:  true,
			checkRoll: true,
		},
		{
			name:     "outbox insert failure rolls back",
			password: "secret123",
			setup: func(s, txStore *fakeStore, _ *fakeTxStarter) {
				s.getUserByID = func(context.Context, pgtype.UUID) (database.User, error) {
					return database.User{ID: pgID, PasswordHash: passwordHash}, nil
				}
				txStore.deleteUserByID = func(context.Context, pgtype.UUID) error { return nil }
				txStore.insertOutbox = func(context.Context, database.InsertOutboxParams) error {
					return outboxErr
				}
			},
			wantErr:   outboxErr,
			noCommit:  true,
			checkRoll: true,
		},
		{
			name:     "commit failure rolls back",
			password: "secret123",
			setup: func(s, txStore *fakeStore, starter *fakeTxStarter) {
				starter.tx = &fakeTx{commitErr: commitErr}
				s.getUserByID = func(context.Context, pgtype.UUID) (database.User, error) {
					return database.User{ID: pgID, PasswordHash: passwordHash}, nil
				}
				txStore.deleteUserByID = func(context.Context, pgtype.UUID) error { return nil }
				txStore.insertOutbox = func(context.Context, database.InsertOutboxParams) error { return nil }
			},
			wantErr:   commitErr,
			noCommit:  true,
			checkRoll: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{}
			txStore := &fakeStore{}
			starter := &fakeTxStarter{}
			tt.setup(store, txStore, starter)
			mgr := NewManager(store, starter, func(pgx.Tx) Store { return txStore })

			err := mgr.Delete(context.Background(), userID, tt.password)
			assertErr(t, err, tt.wantErr)
			if tt.noBegin && starter.begins != 0 {
				t.Errorf("Begin called %d times, want 0", starter.begins)
			}
			if tt.noCommit && starter.tx != nil && starter.tx.committed {
				t.Error("transaction committed on error path")
			}
			if tt.checkRoll && (starter.tx == nil || !starter.tx.rolledBack) {
				t.Error("expected transaction rollback on error path")
			}
		})
	}
}

var errAny = errors.New("any non-nil error")

func assertErr(t *testing.T, got, want error) {
	t.Helper()
	if want == nil {
		if got != nil {
			t.Fatalf("err = %v, want nil", got)
		}
		return
	}
	if want == errAny {
		if got == nil {
			t.Fatal("err = nil, want non-nil")
		}
		return
	}
	if !errors.Is(got, want) {
		t.Fatalf("err = %v, want %v", got, want)
	}
}
