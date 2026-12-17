package handler

import (
	"context"
	"crypto"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	usersession "github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/session"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

type mockMeStore struct {
	getUserByID        func(ctx context.Context, id pgtype.UUID) (database.User, error)
	updateUserUsername func(ctx context.Context, arg database.UpdateUserUsernameParams) (database.User, error)
	deleteUserByID     func(ctx context.Context, id pgtype.UUID) error
	insertOutbox       func(ctx context.Context, arg database.InsertOutboxParams) error
}

func (m *mockMeStore) GetUserByID(ctx context.Context, id pgtype.UUID) (database.User, error) {
	if m.getUserByID != nil {
		return m.getUserByID(ctx, id)
	}
	return database.User{}, errors.New("unexpected GetUserByID call")
}

func (m *mockMeStore) UpdateUserUsername(ctx context.Context, arg database.UpdateUserUsernameParams) (database.User, error) {
	if m.updateUserUsername != nil {
		return m.updateUserUsername(ctx, arg)
	}
	return database.User{}, errors.New("unexpected UpdateUserUsername call")
}

func (m *mockMeStore) DeleteUserByID(ctx context.Context, id pgtype.UUID) error {
	if m.deleteUserByID != nil {
		return m.deleteUserByID(ctx, id)
	}
	return errors.New("unexpected DeleteUserByID call")
}

func (m *mockMeStore) InsertOutbox(ctx context.Context, arg database.InsertOutboxParams) error {
	if m.insertOutbox != nil {
		return m.insertOutbox(ctx, arg)
	}
	return errors.New("unexpected InsertOutbox call")
}

func newTestMeHandler(t *testing.T, store MeStore) (*MeHandler, *fakeTxStarter) {
	t.Helper()
	return newTestMeHandlerWithPasswordChanger(t, store, &mockSessionManager{})
}

func newTestMeHandlerWithPasswordChanger(t *testing.T, store MeStore, passwordChanger PasswordChanger) (*MeHandler, *fakeTxStarter) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Use a static AuthHandshake with a no-op cache for unit tests —
	// auth middleware is tested separately in pkg/sharedhttp.
	cache := &noopJWKSCache{}
	authHandshake := sharedhttp.NewAuthHandshake(cache)
	starter := &fakeTxStarter{}
	handler := NewMeHandler(store, starter, func(pgx.Tx) MeStore { return store }, passwordChanger, authHandshake, logger)
	return handler, starter
}

// noopJWKSCache is a JWKSCache that always returns "not found".
// Used in unit tests where auth middleware is bypassed by calling handlers directly.
type noopJWKSCache struct{}

func (c *noopJWKSCache) GetKey(ctx context.Context, kid string) (crypto.PublicKey, error) {
	return nil, auth.ErrUnknownKeyID
}

func TestGetMe(t *testing.T) {
	userID := uuid.New()
	pgID := pgtype.UUID{Bytes: userID, Valid: true}
	createdAt := pgtype.Timestamptz{Time: time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC), Valid: true}
	updatedAt := pgtype.Timestamptz{Time: time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC), Valid: true}

	tests := []struct {
		name           string
		userID         string
		setupStore     func(m *mockMeStore)
		wantStatus     int
		wantErrorCode  string
		assertResponse func(t *testing.T, resp meResponse)
	}{
		{
			name:   "returns user identity",
			userID: userID.String(),
			setupStore: func(m *mockMeStore) {
				m.getUserByID = func(ctx context.Context, id pgtype.UUID) (database.User, error) {
					if id != pgID {
						t.Errorf("user_id = %v, want %v", id, pgID)
					}
					return database.User{
						ID:        pgID,
						Email:     "user@example.com",
						Username:  "spacecadet",
						CreatedAt: createdAt,
						UpdatedAt: updatedAt,
					}, nil
				}
			},
			wantStatus: http.StatusOK,
			assertResponse: func(t *testing.T, resp meResponse) {
				if resp.ID != userID.String() {
					t.Errorf("id = %q, want %q", resp.ID, userID.String())
				}
				if resp.Email != "user@example.com" {
					t.Errorf("email = %q, want user@example.com", resp.Email)
				}
				if resp.Username != "spacecadet" {
					t.Errorf("username = %q, want spacecadet", resp.Username)
				}
			},
		},
		{
			name:          "invalid uuid",
			userID:        "not-a-uuid",
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "AUTH_INVALID_TOKEN",
		},
		{
			name:   "user not found",
			userID: userID.String(),
			setupStore: func(m *mockMeStore) {
				m.getUserByID = func(ctx context.Context, id pgtype.UUID) (database.User, error) {
					return database.User{}, pgx.ErrNoRows
				}
			},
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "AUTH_INVALID_TOKEN",
		},
		{
			name:   "store error",
			userID: userID.String(),
			setupStore: func(m *mockMeStore) {
				m.getUserByID = func(ctx context.Context, id pgtype.UUID) (database.User, error) {
					return database.User{}, errors.New("database down")
				}
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &mockMeStore{}
			if tt.setupStore != nil {
				tt.setupStore(store)
			}

			handler, _ := newTestMeHandler(t, store)
			rec := httptest.NewRecorder()
			req := newTestRequest(t, http.MethodGet, "/users/me", "")

			handler.GetMe(rec, req, tt.userID)

			wantStatus(t, rec, tt.wantStatus)

			if tt.wantErrorCode != "" {
				wantErrorCode(t, rec, tt.wantErrorCode)
				return
			}

			if tt.assertResponse != nil {
				var resp meResponse
				decodeBody(t, rec, &resp)
				tt.assertResponse(t, resp)
			}
		})
	}
}

func TestUpdateMe(t *testing.T) {
	userID := uuid.New()
	pgID := pgtype.UUID{Bytes: userID, Valid: true}
	createdAt := pgtype.Timestamptz{Time: time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC), Valid: true}
	updatedAt := pgtype.Timestamptz{Time: time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC), Valid: true}

	tests := []struct {
		name           string
		userID         string
		body           string
		setupStore     func(m *mockMeStore)
		wantStatus     int
		wantFieldError map[string]string
		wantErrorCode  string
		assertResponse func(t *testing.T, resp meResponse)
	}{
		{
			name:   "updates username",
			userID: userID.String(),
			body:   `{"username":"new_name"}`,
			setupStore: func(m *mockMeStore) {
				m.updateUserUsername = func(ctx context.Context, arg database.UpdateUserUsernameParams) (database.User, error) {
					if arg.Username != "new_name" {
						t.Errorf("username = %q, want new_name", arg.Username)
					}
					if arg.ID != pgID {
						t.Errorf("user_id = %v, want %v", arg.ID, pgID)
					}
					return database.User{
						ID:        pgID,
						Email:     "user@example.com",
						Username:  "new_name",
						CreatedAt: createdAt,
						UpdatedAt: updatedAt,
					}, nil
				}
			},
			wantStatus: http.StatusOK,
			assertResponse: func(t *testing.T, resp meResponse) {
				if resp.Username != "new_name" {
					t.Errorf("username = %q, want new_name", resp.Username)
				}
			},
		},
		{
			name:          "invalid uuid",
			userID:        "not-a-uuid",
			body:          `{"username":"new_name"}`,
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "AUTH_INVALID_TOKEN",
		},
		{
			name:           "missing username",
			userID:         userID.String(),
			body:           `{"username":""}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"username": "username is required"},
		},
		{
			name:           "invalid username too short",
			userID:         userID.String(),
			body:           `{"username":"ab"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"username": "username must be 3-30 characters and contain only letters, numbers, underscores, and hyphens"},
		},
		{
			name:           "invalid username bad chars",
			userID:         userID.String(),
			body:           `{"username":"bad name!"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"username": "username must be 3-30 characters and contain only letters, numbers, underscores, and hyphens"},
		},
		{
			name:   "username already taken",
			userID: userID.String(),
			body:   `{"username":"taken_name"}`,
			setupStore: func(m *mockMeStore) {
				m.updateUserUsername = func(ctx context.Context, arg database.UpdateUserUsernameParams) (database.User, error) {
					return database.User{}, &pgconn.PgError{Code: "23505", ConstraintName: "users_username_lower_idx"}
				}
			},
			wantStatus:    http.StatusConflict,
			wantErrorCode: "USER_USERNAME_TAKEN",
		},
		{
			name:   "store error",
			userID: userID.String(),
			body:   `{"username":"new_name"}`,
			setupStore: func(m *mockMeStore) {
				m.updateUserUsername = func(ctx context.Context, arg database.UpdateUserUsernameParams) (database.User, error) {
					return database.User{}, errors.New("database down")
				}
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &mockMeStore{}
			if tt.setupStore != nil {
				tt.setupStore(store)
			}

			handler, _ := newTestMeHandler(t, store)
			rec := httptest.NewRecorder()
			req := newTestRequest(t, http.MethodPatch, "/users/me", tt.body)

			handler.UpdateMe(rec, req, tt.userID)

			wantStatus(t, rec, tt.wantStatus)

			if tt.wantFieldError != nil {
				for field, wantMessage := range tt.wantFieldError {
					wantFieldError(t, rec, field, wantMessage)
				}
				return
			}

			if tt.wantErrorCode != "" {
				wantErrorCode(t, rec, tt.wantErrorCode)
				return
			}

			if tt.assertResponse != nil {
				var resp meResponse
				decodeBody(t, rec, &resp)
				tt.assertResponse(t, resp)
			}
		})
	}
}

func TestDeleteMe(t *testing.T) {
	userID := uuid.New()
	pgID := pgtype.UUID{Bytes: userID, Valid: true}
	passwordHash, _ := auth.HashPassword("secret123")

	tests := []struct {
		name           string
		userID         string
		body           string
		setupStore     func(m *mockMeStore)
		setupOutbox    func(m *mockMeStore)
		wantStatus     int
		wantFieldError map[string]string
		wantErrorCode  string
		assertOutbox   func(t *testing.T, arg *database.InsertOutboxParams)
	}{
		{
			name:   "deletes user and stages outbox event",
			userID: userID.String(),
			body:   `{"password":"secret123"}`,
			setupStore: func(m *mockMeStore) {
				m.getUserByID = func(ctx context.Context, id pgtype.UUID) (database.User, error) {
					if id != pgID {
						t.Errorf("user_id = %v, want %v", id, pgID)
					}
					return database.User{
						ID:           pgID,
						Email:        "user@example.com",
						Username:     "spacecadet",
						PasswordHash: passwordHash,
					}, nil
				}
				m.deleteUserByID = func(ctx context.Context, id pgtype.UUID) error {
					if id != pgID {
						t.Errorf("delete user_id = %v, want %v", id, pgID)
					}
					return nil
				}
			},
			wantStatus: http.StatusNoContent,
			assertOutbox: func(t *testing.T, arg *database.InsertOutboxParams) {
				if arg == nil {
					t.Fatal("InsertOutbox was not called")
				}
				if arg.EventType != "user.deleted" {
					t.Errorf("event type = %q, want user.deleted", arg.EventType)
				}
				var payload events.UserDeleted
				if err := json.Unmarshal(arg.Payload, &payload); err != nil {
					t.Fatalf("decode outbox payload: %v", err)
				}
				if payload.UserID != userID.String() {
					t.Errorf("payload user_id = %q, want %q", payload.UserID, userID.String())
				}
			},
		},
		{
			name:          "invalid uuid",
			userID:        "not-a-uuid",
			body:          `{"password":"secret123"}`,
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "AUTH_INVALID_TOKEN",
		},
		{
			name:           "missing password",
			userID:         userID.String(),
			body:           `{"password":""}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"password": "password is required"},
		},
		{
			name:   "wrong password",
			userID: userID.String(),
			body:   `{"password":"wrongpassword"}`,
			setupStore: func(m *mockMeStore) {
				m.getUserByID = func(ctx context.Context, id pgtype.UUID) (database.User, error) {
					return database.User{
						ID:           pgID,
						Email:        "user@example.com",
						PasswordHash: passwordHash,
					}, nil
				}
			},
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "USER_INVALID_CREDENTIALS",
		},
		{
			name:   "user not found",
			userID: userID.String(),
			body:   `{"password":"secret123"}`,
			setupStore: func(m *mockMeStore) {
				m.getUserByID = func(ctx context.Context, id pgtype.UUID) (database.User, error) {
					return database.User{}, pgx.ErrNoRows
				}
			},
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "USER_INVALID_CREDENTIALS",
		},
		{
			name:   "get user store error",
			userID: userID.String(),
			body:   `{"password":"secret123"}`,
			setupStore: func(m *mockMeStore) {
				m.getUserByID = func(ctx context.Context, id pgtype.UUID) (database.User, error) {
					return database.User{}, errors.New("database down")
				}
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
		{
			name:   "delete store error",
			userID: userID.String(),
			body:   `{"password":"secret123"}`,
			setupStore: func(m *mockMeStore) {
				m.getUserByID = func(ctx context.Context, id pgtype.UUID) (database.User, error) {
					return database.User{
						ID:           pgID,
						PasswordHash: passwordHash,
					}, nil
				}
				m.deleteUserByID = func(ctx context.Context, id pgtype.UUID) error {
					return errors.New("database down")
				}
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
		{
			name:   "outbox insert failure returns 500",
			userID: userID.String(),
			body:   `{"password":"secret123"}`,
			setupStore: func(m *mockMeStore) {
				m.getUserByID = func(ctx context.Context, id pgtype.UUID) (database.User, error) {
					return database.User{
						ID:           pgID,
						PasswordHash: passwordHash,
					}, nil
				}
				m.deleteUserByID = func(ctx context.Context, id pgtype.UUID) error {
					return nil
				}
			},
			setupOutbox: func(m *mockMeStore) {
				m.insertOutbox = func(ctx context.Context, arg database.InsertOutboxParams) error {
					return errors.New("database down")
				}
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var outboxArg *database.InsertOutboxParams
			store := &mockMeStore{
				insertOutbox: func(ctx context.Context, arg database.InsertOutboxParams) error {
					outboxArg = &arg
					return nil
				},
			}
			if tt.setupStore != nil {
				tt.setupStore(store)
			}
			if tt.setupOutbox != nil {
				tt.setupOutbox(store)
			}

			handler, starter := newTestMeHandler(t, store)
			rec := httptest.NewRecorder()
			req := newTestRequest(t, http.MethodDelete, "/users/me", tt.body)

			handler.DeleteMe(rec, req, tt.userID)

			wantStatus(t, rec, tt.wantStatus)

			if tt.wantFieldError != nil {
				for field, wantMessage := range tt.wantFieldError {
					wantFieldError(t, rec, field, wantMessage)
				}
				return
			}

			if tt.wantErrorCode != "" {
				if starter.tx != nil && starter.tx.committed {
					t.Errorf("transaction was committed on an error path")
				}
				wantErrorCode(t, rec, tt.wantErrorCode)
				return
			}

			if tt.assertOutbox != nil {
				tt.assertOutbox(t, outboxArg)
			}
		})
	}
}

func TestChangePassword(t *testing.T) {
	userID := uuid.New()
	pgID := pgtype.UUID{Bytes: userID, Valid: true}

	tests := []struct {
		name           string
		userID         string
		body           string
		changePassword func(context.Context, pgtype.UUID, string, string) error
		wantStatus     int
		wantFieldError map[string]string
		wantErrorCode  string
	}{
		{
			name:   "changes password and returns 204 with empty body",
			userID: userID.String(),
			body:   `{"current_password":"secret123","new_password":"newsecret123"}`,
			changePassword: func(_ context.Context, gotID pgtype.UUID, current, next string) error {
				if gotID != pgID {
					t.Errorf("userID = %v, want %v", gotID, pgID)
				}
				if current != "secret123" {
					t.Errorf("current_password = %q, want secret123", current)
				}
				if next != "newsecret123" {
					t.Errorf("new_password = %q, want newsecret123", next)
				}
				return nil
			},
			wantStatus: http.StatusNoContent,
		},
		{
			name:           "invalid JSON body",
			userID:         userID.String(),
			body:           `{`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"body": "invalid JSON body"},
		},
		{
			name:           "missing current password",
			userID:         userID.String(),
			body:           `{"new_password":"newsecret123"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"current_password": "current_password is required"},
		},
		{
			name:           "missing new password",
			userID:         userID.String(),
			body:           `{"current_password":"secret123"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"new_password": "new_password is required"},
		},
		{
			name:           "new password too short",
			userID:         userID.String(),
			body:           `{"current_password":"secret123","new_password":"short"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"new_password": "new_password must be at least 8 characters"},
		},
		{
			name:           "new password too long",
			userID:         userID.String(),
			body:           `{"current_password":"secret123","new_password":"` + strings.Repeat("a", 129) + `"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"new_password": "new_password must be at most 128 characters"},
		},
		{
			name:   "wrong current password",
			userID: userID.String(),
			body:   `{"current_password":"wrongpassword","new_password":"newsecret123"}`,
			changePassword: func(context.Context, pgtype.UUID, string, string) error {
				return usersession.ErrInvalidCredentials
			},
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "USER_INVALID_CREDENTIALS",
		},
		{
			name:   "persistence failure",
			userID: userID.String(),
			body:   `{"current_password":"secret123","new_password":"newsecret123"}`,
			changePassword: func(context.Context, pgtype.UUID, string, string) error {
				return errors.New("database down")
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
		{
			name:          "invalid user identity in context",
			userID:        "not-a-uuid",
			body:          `{"current_password":"secret123","new_password":"newsecret123"}`,
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "AUTH_INVALID_TOKEN",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			manager := &mockSessionManager{changePassword: tt.changePassword}
			handler, _ := newTestMeHandlerWithPasswordChanger(t, &mockMeStore{}, manager)
			rec := httptest.NewRecorder()
			req := newTestRequest(t, http.MethodPost, "/users/me/password", tt.body)

			handler.ChangePassword(rec, req, tt.userID)

			wantStatus(t, rec, tt.wantStatus)

			if tt.wantFieldError != nil {
				for field, wantMessage := range tt.wantFieldError {
					wantFieldError(t, rec, field, wantMessage)
				}
				return
			}

			if tt.wantErrorCode != "" {
				wantErrorCode(t, rec, tt.wantErrorCode)
				return
			}

			if rec.Body.Len() != 0 {
				t.Errorf("expected empty 204 body, got %q", rec.Body.String())
			}
		})
	}
}
