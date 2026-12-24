package handler

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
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
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
)

type mockAccountRegistrar struct {
	register func(ctx context.Context, input account.RegisterInput) (account.Account, error)
}

func (m *mockAccountRegistrar) Register(ctx context.Context, input account.RegisterInput) (account.Account, error) {
	if m.register != nil {
		return m.register(ctx, input)
	}
	return account.Account{}, errors.New("unexpected Register call")
}

type mockSignupVerifier struct {
	issue func(ctx context.Context, userID pgtype.UUID, email, username string) error
}

func (m *mockSignupVerifier) IssueForSignup(ctx context.Context, userID pgtype.UUID, email, username string) error {
	if m.issue != nil {
		return m.issue(ctx, userID, email, username)
	}
	return nil
}

func newTestRegistrationHandler(t *testing.T, accounts AccountRegistrar, refreshStore refreshTokenStore) *RegistrationHandler {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tokenIssuer := NewTokenIssuer(StaticSigningKey(priv, "test-key"), refreshStore)
	return NewRegistrationHandler(accounts, tokenIssuer, logger)
}

func TestSignup(t *testing.T) {
	userID := uuid.New()
	pgID := pgtype.UUID{Bytes: userID, Valid: true}
	createdAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	updatedAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name              string
		body              string
		setupAccounts     func(m *mockAccountRegistrar)
		setupRefreshStore func(m *mockRefreshTokenStore)
		verifier          SignupVerifier
		wantStatus        int
		wantFieldError    map[string]string
		wantErrorCode     string
		assertResponse    func(t *testing.T, resp signupResponse)
	}{
		{
			name: "creates user",
			body: `{"email":"  USER@Example.COM ","username":"spacecadet","password":"secret123"}`,
			setupAccounts: func(m *mockAccountRegistrar) {
				m.register = func(_ context.Context, input account.RegisterInput) (account.Account, error) {
					if input.Email != "user@example.com" {
						t.Errorf("email = %q, want user@example.com", input.Email)
					}
					if input.Username != "spacecadet" {
						t.Errorf("username = %q, want spacecadet", input.Username)
					}
					if input.Password != "secret123" {
						t.Errorf("password = %q, want secret123", input.Password)
					}
					return account.Account{
						ID:        userID,
						Email:     input.Email,
						Username:  input.Username,
						CreatedAt: createdAt,
						UpdatedAt: updatedAt,
					}, nil
				}
			},
			setupRefreshStore: func(m *mockRefreshTokenStore) {
				m.insertRefreshToken = func(_ context.Context, arg database.InsertRefreshTokenParams) (database.RefreshToken, error) {
					if arg.UserID != pgID {
						t.Errorf("user_id mismatch")
					}
					if arg.Token == "" {
						t.Error("refresh token is empty")
					}
					if !arg.FamilyID.Valid {
						t.Error("family_id is invalid")
					}
					if !arg.ExpiresAt.Valid {
						t.Error("expires_at is invalid")
					}
					return database.RefreshToken{}, nil
				}
			},
			wantStatus: http.StatusCreated,
			assertResponse: func(t *testing.T, resp signupResponse) {
				if resp.User.ID != userID.String() {
					t.Errorf("user.id = %q, want %q", resp.User.ID, userID.String())
				}
				if resp.User.Email != "user@example.com" {
					t.Errorf("user.email = %q, want user@example.com", resp.User.Email)
				}
				if resp.User.Username != "spacecadet" {
					t.Errorf("user.username = %q, want spacecadet", resp.User.Username)
				}
				if resp.AccessToken == "" {
					t.Error("access_token is empty")
				}
				if resp.RefreshToken == "" {
					t.Error("refresh_token is empty")
				}
			},
		},
		{
			name: "still returns 201 when verification email fails",
			body: `{"email":"user@example.com","username":"spacecadet","password":"secret123"}`,
			setupAccounts: func(m *mockAccountRegistrar) {
				m.register = func(_ context.Context, input account.RegisterInput) (account.Account, error) {
					return account.Account{
						ID:        userID,
						Email:     input.Email,
						Username:  input.Username,
						CreatedAt: createdAt,
						UpdatedAt: updatedAt,
					}, nil
				}
			},
			setupRefreshStore: func(m *mockRefreshTokenStore) {
				m.insertRefreshToken = func(context.Context, database.InsertRefreshTokenParams) (database.RefreshToken, error) {
					return database.RefreshToken{}, nil
				}
			},
			verifier: &mockSignupVerifier{
				issue: func(_ context.Context, gotID pgtype.UUID, email, username string) error {
					if gotID != pgID || email != "user@example.com" || username != "spacecadet" {
						t.Errorf("unexpected verifier args: %v %q %q", gotID, email, username)
					}
					return errors.New("smtp down")
				},
			},
			wantStatus: http.StatusCreated,
		},
		{
			name:           "invalid JSON body",
			body:           `{`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"body": "invalid JSON body"},
		},
		{
			name:           "missing email",
			body:           `{"username":"spacecadet","password":"secret123"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"email": "email is required"},
		},
		{
			name:           "invalid email",
			body:           `{"email":"not-an-email","username":"spacecadet","password":"secret123"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"email": "invalid email format"},
		},
		{
			name:           "missing username",
			body:           `{"email":"user@example.com","password":"secret123"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"username": "username is required"},
		},
		{
			name:           "invalid username",
			body:           `{"email":"user@example.com","username":"ab","password":"secret123"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"username": "username must be 3-30 characters and contain only letters, numbers, underscores, and hyphens"},
		},
		{
			name:           "short password",
			body:           `{"email":"user@example.com","username":"spacecadet","password":"short"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"password": "password must be at least 8 characters"},
		},
		{
			name:           "password exceeds 128 characters",
			body:           fmt.Sprintf(`{"email":"user@example.com","username":"spacecadet","password":"%s"}`, strings.Repeat("a", 129)),
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"password": "password must be at most 128 characters"},
		},
		{
			name: "email already registered",
			body: `{"email":"user@example.com","username":"spacecadet","password":"secret123"}`,
			setupAccounts: func(m *mockAccountRegistrar) {
				m.register = func(context.Context, account.RegisterInput) (account.Account, error) {
					return account.Account{}, account.ErrEmailTaken
				}
			},
			wantStatus:    http.StatusConflict,
			wantErrorCode: "USER_EMAIL_TAKEN",
		},
		{
			name: "username already taken",
			body: `{"email":"user@example.com","username":"spacecadet","password":"secret123"}`,
			setupAccounts: func(m *mockAccountRegistrar) {
				m.register = func(context.Context, account.RegisterInput) (account.Account, error) {
					return account.Account{}, account.ErrUsernameTaken
				}
			},
			wantStatus:    http.StatusConflict,
			wantErrorCode: "USER_USERNAME_TAKEN",
		},
		{
			name: "register domain error",
			body: `{"email":"user@example.com","username":"spacecadet","password":"secret123"}`,
			setupAccounts: func(m *mockAccountRegistrar) {
				m.register = func(context.Context, account.RegisterInput) (account.Account, error) {
					return account.Account{}, errors.New("database down")
				}
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			accounts := &mockAccountRegistrar{}
			refreshStore := &mockRefreshTokenStore{}
			if tt.setupAccounts != nil {
				tt.setupAccounts(accounts)
			}
			if tt.setupRefreshStore != nil {
				tt.setupRefreshStore(refreshStore)
			}

			handler := newTestRegistrationHandler(t, accounts, refreshStore)
			if tt.verifier != nil {
				handler.SetVerifier(tt.verifier)
			}
			rec := httptest.NewRecorder()
			req := newTestRequest(t, http.MethodPost, "/users", tt.body)

			handler.Signup(rec, req)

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

			var resp signupResponse
			decodeBody(t, rec, &resp)
			if tt.assertResponse != nil {
				tt.assertResponse(t, resp)
			}
		})
	}
}

func TestSignupAccessTokenIsValid(t *testing.T) {
	userID := uuid.New()
	accounts := &mockAccountRegistrar{
		register: func(_ context.Context, input account.RegisterInput) (account.Account, error) {
			return account.Account{ID: userID, Email: input.Email, Username: input.Username}, nil
		},
	}
	refreshStore := &mockRefreshTokenStore{
		insertRefreshToken: func(context.Context, database.InsertRefreshTokenParams) (database.RefreshToken, error) {
			return database.RefreshToken{}, nil
		},
	}
	handler := newTestRegistrationHandler(t, accounts, refreshStore)

	rec := httptest.NewRecorder()
	req := newTestRequest(t, http.MethodPost, "/users", `{"email":"user@example.com","username":"spacecadet","password":"secret123"}`)

	handler.Signup(rec, req)

	var resp signupResponse
	decodeBody(t, rec, &resp)

	priv, _, err := handler.tokenIssuer.keys.SigningKey()
	if err != nil {
		t.Fatalf("signing key: %v", err)
	}
	claims, err := auth.VerifyAccessToken(priv.Public(), resp.AccessToken)
	if err != nil {
		t.Fatalf("verify access token: %v", err)
	}
	if claims.Subject != userID.String() {
		t.Errorf("subject = %q, want %q", claims.Subject, userID.String())
	}
	if claims.Email != "user@example.com" {
		t.Errorf("email claim = %q, want user@example.com", claims.Email)
	}
}
