package handler

import (
	"context"
	"crypto"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/account"
	usersession "github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/session"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

type mockAccountService struct {
	get            func(ctx context.Context, userID uuid.UUID) (account.Account, error)
	updateUsername func(ctx context.Context, userID uuid.UUID, username string) (account.Account, error)
	delete         func(ctx context.Context, userID uuid.UUID, password string) error
}

func (m *mockAccountService) Get(ctx context.Context, userID uuid.UUID) (account.Account, error) {
	if m.get != nil {
		return m.get(ctx, userID)
	}
	return account.Account{}, errors.New("unexpected Get call")
}

func (m *mockAccountService) UpdateUsername(ctx context.Context, userID uuid.UUID, username string) (account.Account, error) {
	if m.updateUsername != nil {
		return m.updateUsername(ctx, userID, username)
	}
	return account.Account{}, errors.New("unexpected UpdateUsername call")
}

func (m *mockAccountService) Delete(ctx context.Context, userID uuid.UUID, password string) error {
	if m.delete != nil {
		return m.delete(ctx, userID, password)
	}
	return errors.New("unexpected Delete call")
}

func newTestMeHandler(t *testing.T, accounts AccountService) *MeHandler {
	t.Helper()
	return newTestMeHandlerWithPasswordChanger(t, accounts, &mockSessionManager{})
}

func newTestMeHandlerWithPasswordChanger(t *testing.T, accounts AccountService, passwordChanger PasswordChanger) *MeHandler {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// Use a static AuthHandshake with a no-op cache for unit tests —
	// auth middleware is tested separately in pkg/sharedhttp.
	cache := &noopJWKSCache{}
	authHandshake := sharedhttp.NewAuthHandshake(cache)
	return NewMeHandler(accounts, passwordChanger, authHandshake, logger)
}

// noopJWKSCache is a JWKSCache that always returns "not found".
// Used in unit tests where auth middleware is bypassed by calling handlers directly.
type noopJWKSCache struct{}

func (c *noopJWKSCache) GetKey(ctx context.Context, kid string) (crypto.PublicKey, error) {
	return nil, auth.ErrUnknownKeyID
}

func TestGetMe(t *testing.T) {
	userID := uuid.New()
	createdAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	updatedAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name           string
		userID         string
		setupAccounts  func(m *mockAccountService)
		wantStatus     int
		wantErrorCode  string
		assertResponse func(t *testing.T, resp meResponse)
	}{
		{
			name:   "returns user identity",
			userID: userID.String(),
			setupAccounts: func(m *mockAccountService) {
				m.get = func(_ context.Context, id uuid.UUID) (account.Account, error) {
					if id != userID {
						t.Errorf("user_id = %v, want %v", id, userID)
					}
					return account.Account{
						ID:        userID,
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
			setupAccounts: func(m *mockAccountService) {
				m.get = func(context.Context, uuid.UUID) (account.Account, error) {
					return account.Account{}, account.ErrNotFound
				}
			},
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "AUTH_INVALID_TOKEN",
		},
		{
			name:   "account error",
			userID: userID.String(),
			setupAccounts: func(m *mockAccountService) {
				m.get = func(context.Context, uuid.UUID) (account.Account, error) {
					return account.Account{}, errors.New("database down")
				}
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			accounts := &mockAccountService{}
			if tt.setupAccounts != nil {
				tt.setupAccounts(accounts)
			}

			handler := newTestMeHandler(t, accounts)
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
	createdAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	updatedAt := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name           string
		userID         string
		body           string
		setupAccounts  func(m *mockAccountService)
		wantStatus     int
		wantFieldError map[string]string
		wantErrorCode  string
		assertResponse func(t *testing.T, resp meResponse)
	}{
		{
			name:   "updates username",
			userID: userID.String(),
			body:   `{"username":"new_name"}`,
			setupAccounts: func(m *mockAccountService) {
				m.updateUsername = func(_ context.Context, id uuid.UUID, username string) (account.Account, error) {
					if username != "new_name" {
						t.Errorf("username = %q, want new_name", username)
					}
					if id != userID {
						t.Errorf("user_id = %v, want %v", id, userID)
					}
					return account.Account{
						ID:        userID,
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
			name:   "user not found",
			userID: userID.String(),
			body:   `{"username":"new_name"}`,
			setupAccounts: func(m *mockAccountService) {
				m.updateUsername = func(context.Context, uuid.UUID, string) (account.Account, error) {
					return account.Account{}, account.ErrNotFound
				}
			},
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "AUTH_INVALID_TOKEN",
		},
		{
			name:   "username already taken",
			userID: userID.String(),
			body:   `{"username":"taken_name"}`,
			setupAccounts: func(m *mockAccountService) {
				m.updateUsername = func(context.Context, uuid.UUID, string) (account.Account, error) {
					return account.Account{}, account.ErrUsernameTaken
				}
			},
			wantStatus:    http.StatusConflict,
			wantErrorCode: "USER_USERNAME_TAKEN",
		},
		{
			name:   "account error",
			userID: userID.String(),
			body:   `{"username":"new_name"}`,
			setupAccounts: func(m *mockAccountService) {
				m.updateUsername = func(context.Context, uuid.UUID, string) (account.Account, error) {
					return account.Account{}, errors.New("database down")
				}
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			accounts := &mockAccountService{}
			if tt.setupAccounts != nil {
				tt.setupAccounts(accounts)
			}

			handler := newTestMeHandler(t, accounts)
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

	tests := []struct {
		name           string
		userID         string
		body           string
		setupAccounts  func(m *mockAccountService)
		wantStatus     int
		wantFieldError map[string]string
		wantErrorCode  string
	}{
		{
			name:   "deletes user",
			userID: userID.String(),
			body:   `{"password":"secret123"}`,
			setupAccounts: func(m *mockAccountService) {
				m.delete = func(_ context.Context, id uuid.UUID, password string) error {
					if id != userID {
						t.Errorf("delete user_id = %v, want %v", id, userID)
					}
					if password != "secret123" {
						t.Errorf("password = %q, want secret123", password)
					}
					return nil
				}
			},
			wantStatus: http.StatusNoContent,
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
			setupAccounts: func(m *mockAccountService) {
				m.delete = func(context.Context, uuid.UUID, string) error {
					return account.ErrInvalidCredentials
				}
			},
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "USER_INVALID_CREDENTIALS",
		},
		{
			name:   "user not found",
			userID: userID.String(),
			body:   `{"password":"secret123"}`,
			setupAccounts: func(m *mockAccountService) {
				m.delete = func(context.Context, uuid.UUID, string) error {
					return account.ErrNotFound
				}
			},
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "USER_INVALID_CREDENTIALS",
		},
		{
			name:   "delete error",
			userID: userID.String(),
			body:   `{"password":"secret123"}`,
			setupAccounts: func(m *mockAccountService) {
				m.delete = func(context.Context, uuid.UUID, string) error {
					return errors.New("database down")
				}
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			accounts := &mockAccountService{}
			if tt.setupAccounts != nil {
				tt.setupAccounts(accounts)
			}

			handler := newTestMeHandler(t, accounts)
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
				wantErrorCode(t, rec, tt.wantErrorCode)
				return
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
			handler := newTestMeHandlerWithPasswordChanger(t, &mockAccountService{}, manager)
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
