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
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/emailchange"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/ratelimit"
	usersession "github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/session"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/verification"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/httpcontract"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

type mockAccountManager struct {
	register       func(ctx context.Context, input account.RegisterInput) (account.Account, error)
	get            func(ctx context.Context, userID uuid.UUID) (account.Account, error)
	updateUsername func(ctx context.Context, userID uuid.UUID, username string) (account.Account, error)
	delete         func(ctx context.Context, userID uuid.UUID, password string) error
}

func (m *mockAccountManager) Register(ctx context.Context, input account.RegisterInput) (account.Account, error) {
	if m.register != nil {
		return m.register(ctx, input)
	}
	return account.Account{}, errors.New("unexpected Register call")
}

func (m *mockAccountManager) Get(ctx context.Context, userID uuid.UUID) (account.Account, error) {
	if m.get != nil {
		return m.get(ctx, userID)
	}
	return account.Account{}, errors.New("unexpected Get call")
}

func (m *mockAccountManager) UpdateUsername(ctx context.Context, userID uuid.UUID, username string) (account.Account, error) {
	if m.updateUsername != nil {
		return m.updateUsername(ctx, userID, username)
	}
	return account.Account{}, errors.New("unexpected UpdateUsername call")
}

func (m *mockAccountManager) Delete(ctx context.Context, userID uuid.UUID, password string) error {
	if m.delete != nil {
		return m.delete(ctx, userID, password)
	}
	return errors.New("unexpected Delete call")
}

// userConformanceHarness wires the real user-service route table against
// in-memory domain fakes so kin-openapi can validate the wire shapes end to end.
type userConformanceHarness struct {
	mux    *http.ServeMux
	router http.Handler
	priv   ed25519.PrivateKey
	kid    string

	accounts       *mockAccountManager
	sessionManager *mockSessionManager
	refreshToken   *mockRefreshTokenStore
	verification   *mockVerificationService
	emailChange    *mockEmailChangeService
}

func (h *userConformanceHarness) token(t *testing.T, userID string) string {
	t.Helper()
	token, err := auth.IssueAccessToken(h.priv, h.kid, userID, "user@example.com", false)
	if err != nil {
		t.Fatalf("issue access token: %v", err)
	}
	return token
}

func newUserConformance(t *testing.T) *userConformanceHarness {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const kid = "user-conformance-kid"
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	passwordHash, err := auth.HashPassword("secret123")
	if err != nil {
		t.Fatal(err)
	}
	createdAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	userID := uuid.New()
	pgID := pgtype.UUID{Bytes: userID, Valid: true}
	user := database.User{
		ID: pgID, Email: "user@example.com", Username: "spacecadet",
		PasswordHash: passwordHash,
		CreatedAt:    pgtype.Timestamptz{Time: createdAt, Valid: true},
		UpdatedAt:    pgtype.Timestamptz{Time: createdAt, Valid: true},
	}
	acc := account.Account{
		ID: userID, Email: "user@example.com", Username: "spacecadet",
		CreatedAt: createdAt, UpdatedAt: createdAt,
	}
	accounts := &mockAccountManager{
		register: func(_ context.Context, input account.RegisterInput) (account.Account, error) {
			a := acc
			a.Email = input.Email
			a.Username = input.Username
			return a, nil
		},
		get: func(context.Context, uuid.UUID) (account.Account, error) { return acc, nil },
		updateUsername: func(_ context.Context, _ uuid.UUID, username string) (account.Account, error) {
			a := acc
			a.Username = username
			return a, nil
		},
		delete: func(_ context.Context, _ uuid.UUID, password string) error {
			if password != "secret123" {
				return account.ErrInvalidCredentials
			}
			return nil
		},
	}
	sessionManager := &mockSessionManager{
		login: func(context.Context, string, string) (usersession.LoginResult, error) {
			return usersession.LoginResult{User: user, RefreshToken: "login-refresh-token", IssuedAt: time.Now()}, nil
		},
		rotate: func(context.Context, string) (usersession.Rotation, error) {
			return usersession.Rotation{RefreshToken: "replacement-token", UserID: userID, Email: user.Email, IssuedAt: time.Now()}, nil
		},
		logout:         func(context.Context, string) error { return nil },
		changePassword: func(context.Context, pgtype.UUID, string, string) error { return nil },
	}
	refreshToken := &mockRefreshTokenStore{
		insertRefreshToken: func(context.Context, database.InsertRefreshTokenParams) (database.RefreshToken, error) {
			return database.RefreshToken{}, nil
		},
	}
	verificationSvc := &mockVerificationService{}
	emailChangeSvc := &mockEmailChangeService{}

	tokenIssuer := NewTokenIssuer(StaticSigningKey(priv, kid), refreshToken)
	authHandshake := sharedhttp.NewAuthHandshake(auth.NewStaticJWKSCache(kid, pub))

	mux := http.NewServeMux()
	NewUserHealthHandler("user-service").RegisterHealthRoutes(mux)
	telemetry.RegisterMetricsRoute(mux)
	NewRegistrationHandler(accounts, tokenIssuer, logger).RegisterRoutes(mux)
	NewSessionHandler(sessionManager, tokenIssuer, logger).RegisterRoutes(mux)
	NewJWKSHandler(StaticJWKS(priv, kid), logger).RegisterRoutes(mux)
	NewMeHandler(accounts, sessionManager, authHandshake, logger).RegisterMeRoutes(mux)
	NewVerificationHandler(verificationSvc, authHandshake, ratelimit.NewIPLimiter(10, 10, 100), logger).RegisterRoutes(mux)
	NewEmailChangeHandler(emailChangeSvc, authHandshake, ratelimit.NewIPLimiter(10, 10, 100), logger).RegisterRoutes(mux)

	return &userConformanceHarness{
		mux: mux, router: sharedhttp.RequestIDMiddleware(mux), priv: priv, kid: kid,
		accounts: accounts, sessionManager: sessionManager, refreshToken: refreshToken,
		verification: verificationSvc, emailChange: emailChangeSvc,
	}
}

func TestOpenAPIConformance(t *testing.T) {
	doc := httpcontract.LoadSpec(t, "user")
	registered := []httpcontract.Operation{
		{Method: http.MethodGet, Path: "/health"},
		{Method: http.MethodPost, Path: "/users"},
		{Method: http.MethodPost, Path: "/auth/login"},
		{Method: http.MethodPost, Path: "/auth/refresh"},
		{Method: http.MethodPost, Path: "/auth/logout"},
		{Method: http.MethodPost, Path: "/auth/email-verification/confirm"},
		{Method: http.MethodPost, Path: "/auth/email-change/confirm"},
		{Method: http.MethodGet, Path: "/.well-known/jwks.json"},
		{Method: http.MethodGet, Path: "/users/me"},
		{Method: http.MethodPatch, Path: "/users/me"},
		{Method: http.MethodDelete, Path: "/users/me"},
		{Method: http.MethodPost, Path: "/users/me/email-verification"},
		{Method: http.MethodPost, Path: "/users/me/email-change"},
		{Method: http.MethodPost, Path: "/users/me/email-change/resend"},
		{Method: http.MethodDelete, Path: "/users/me/email-change"},
		{Method: http.MethodPost, Path: "/users/me/password"},
	}

	coverage := newUserConformance(t)
	httpcontract.AssertRoutePatterns(t, coverage.mux, registered)
	httpcontract.AssertRouteCoverage(t, doc, registered)

	subject := uuid.New().String()

	tests := []struct {
		name          string
		method        string
		target        string
		body          string
		noAuth        bool
		rawAuth       string
		configure     func(*userConformanceHarness)
		wantStatus    int
		wantErrorCode string
		responseOnly  bool
	}{
		{name: "health", method: http.MethodGet, target: "/health", noAuth: true, wantStatus: http.StatusOK},
		{
			name: "signup", method: http.MethodPost, target: "/users",
			body:       `{"email":"user@example.com","username":"spacecadet","password":"secret123"}`,
			wantStatus: http.StatusCreated,
		},
		{
			name: "signup email taken", method: http.MethodPost, target: "/users",
			body: `{"email":"user@example.com","username":"spacecadet","password":"secret123"}`,
			configure: func(h *userConformanceHarness) {
				h.accounts.register = func(context.Context, account.RegisterInput) (account.Account, error) {
					return account.Account{}, account.ErrEmailTaken
				}
			},
			wantStatus: http.StatusConflict,
		},
		{
			name: "signup validation error", method: http.MethodPost, target: "/users",
			body:       `{"username":"spacecadet","password":"secret123"}`,
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "signup internal error", method: http.MethodPost, target: "/users",
			body: `{"email":"user@example.com","username":"spacecadet","password":"secret123"}`,
			configure: func(h *userConformanceHarness) {
				h.accounts.register = func(context.Context, account.RegisterInput) (account.Account, error) {
					return account.Account{}, errors.New("db down")
				}
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "login", method: http.MethodPost, target: "/auth/login",
			body:       `{"email":"user@example.com","password":"secret123"}`,
			wantStatus: http.StatusOK,
		},
		{
			name: "login invalid credentials", method: http.MethodPost, target: "/auth/login",
			body: `{"email":"user@example.com","password":"secret123"}`,
			configure: func(h *userConformanceHarness) {
				h.sessionManager.login = func(context.Context, string, string) (usersession.LoginResult, error) {
					return usersession.LoginResult{}, usersession.ErrInvalidCredentials
				}
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name: "login validation error", method: http.MethodPost, target: "/auth/login",
			body:       `{"email":"user@example.com"}`,
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "login internal error", method: http.MethodPost, target: "/auth/login",
			body: `{"email":"user@example.com","password":"secret123"}`,
			configure: func(h *userConformanceHarness) {
				h.sessionManager.login = func(context.Context, string, string) (usersession.LoginResult, error) {
					return usersession.LoginResult{}, errors.New("db down")
				}
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "refresh", method: http.MethodPost, target: "/auth/refresh",
			body:       `{"refresh_token":"valid-token"}`,
			wantStatus: http.StatusOK,
		},
		{
			name: "refresh invalid token", method: http.MethodPost, target: "/auth/refresh",
			body: `{"refresh_token":"valid-token"}`,
			configure: func(h *userConformanceHarness) {
				h.sessionManager.rotate = func(context.Context, string) (usersession.Rotation, error) {
					return usersession.Rotation{}, usersession.ErrInvalidRefreshToken
				}
			},
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "AUTH_INVALID_TOKEN",
		},
		{
			name: "refresh validation error", method: http.MethodPost, target: "/auth/refresh",
			body:       `{}`,
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "refresh infrastructure outage", method: http.MethodPost, target: "/auth/refresh",
			body: `{"refresh_token":"valid-token"}`,
			configure: func(h *userConformanceHarness) {
				h.sessionManager.rotate = func(context.Context, string) (usersession.Rotation, error) {
					return usersession.Rotation{}, fmt.Errorf("database unavailable: %w", usersession.ErrRefreshUnavailable)
				}
			},
			wantStatus:    http.StatusServiceUnavailable,
			wantErrorCode: "AUTH_SERVICE_UNAVAILABLE",
		},
		{name: "logout", method: http.MethodPost, target: "/auth/logout", body: `{"refresh_token":"valid-token"}`, noAuth: true, wantStatus: http.StatusNoContent},
		{name: "jwks", method: http.MethodGet, target: "/.well-known/jwks.json", noAuth: true, wantStatus: http.StatusOK},
		{name: "get me", method: http.MethodGet, target: "/users/me", wantStatus: http.StatusOK},
		{
			name: "get me with pending email", method: http.MethodGet, target: "/users/me",
			configure: func(h *userConformanceHarness) {
				pending := "pending@example.com"
				origGet := h.accounts.get
				h.accounts.get = func(ctx context.Context, id uuid.UUID) (account.Account, error) {
					acc, err := origGet(ctx, id)
					acc.PendingEmail = &pending
					return acc, err
				}
			},
			wantStatus: http.StatusOK,
		},
		{name: "get me missing auth", method: http.MethodGet, target: "/users/me", noAuth: true, wantStatus: http.StatusUnauthorized},
		{name: "get me invalid token", method: http.MethodGet, target: "/users/me", rawAuth: "Bearer not-a-jwt", wantStatus: http.StatusUnauthorized},
		{
			name: "get me internal error", method: http.MethodGet, target: "/users/me",
			configure: func(h *userConformanceHarness) {
				h.accounts.get = func(context.Context, uuid.UUID) (account.Account, error) {
					return account.Account{}, errors.New("db down")
				}
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "update me", method: http.MethodPatch, target: "/users/me",
			body:       `{"username":"new_name"}`,
			wantStatus: http.StatusOK,
		},
		{
			name: "update me username taken", method: http.MethodPatch, target: "/users/me",
			body: `{"username":"taken_name"}`,
			configure: func(h *userConformanceHarness) {
				h.accounts.updateUsername = func(context.Context, uuid.UUID, string) (account.Account, error) {
					return account.Account{}, account.ErrUsernameTaken
				}
			},
			wantStatus: http.StatusConflict,
		},
		{
			name: "update me validation error", method: http.MethodPatch, target: "/users/me",
			body:       `{"username":"ab"}`,
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{name: "update me missing auth", method: http.MethodPatch, target: "/users/me", body: `{"username":"new_name"}`, noAuth: true, wantStatus: http.StatusUnauthorized},
		{
			name: "delete me", method: http.MethodDelete, target: "/users/me",
			body:       `{"password":"secret123"}`,
			wantStatus: http.StatusNoContent,
		},
		{
			name: "delete me wrong password", method: http.MethodDelete, target: "/users/me",
			body:       `{"password":"wrongpassword"}`,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name: "delete me validation error", method: http.MethodDelete, target: "/users/me",
			body:       `{}`,
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "delete me internal error", method: http.MethodDelete, target: "/users/me",
			body: `{"password":"secret123"}`,
			configure: func(h *userConformanceHarness) {
				h.accounts.delete = func(context.Context, uuid.UUID, string) error { return errors.New("db down") }
			},
			wantStatus: http.StatusInternalServerError,
		},
		{name: "delete me missing auth", method: http.MethodDelete, target: "/users/me", body: `{"password":"secret123"}`, noAuth: true, wantStatus: http.StatusUnauthorized},
		{name: "resend email verification", method: http.MethodPost, target: "/users/me/email-verification", wantStatus: http.StatusAccepted},
		{
			name: "resend email verification already verified", method: http.MethodPost, target: "/users/me/email-verification",
			configure: func(h *userConformanceHarness) {
				h.verification.resend = func(context.Context, pgtype.UUID) error { return verification.ErrAlreadyVerified }
			},
			wantStatus: http.StatusNoContent,
		},
		{
			name: "resend email verification rate limited", method: http.MethodPost, target: "/users/me/email-verification",
			configure: func(h *userConformanceHarness) {
				h.verification.resend = func(context.Context, pgtype.UUID) error {
					return &verification.RateLimitError{RetryAfterSeconds: 30}
				}
			},
			wantStatus:    http.StatusTooManyRequests,
			wantErrorCode: "USER_VERIFICATION_RATE_LIMITED",
		},
		{
			name: "resend email verification delivery unavailable", method: http.MethodPost, target: "/users/me/email-verification",
			configure: func(h *userConformanceHarness) {
				h.verification.resend = func(context.Context, pgtype.UUID) error { return verification.ErrDeliveryUnavailable }
			},
			wantStatus:    http.StatusServiceUnavailable,
			wantErrorCode: "USER_EMAIL_DELIVERY_UNAVAILABLE",
		},
		{name: "resend email verification missing auth", method: http.MethodPost, target: "/users/me/email-verification", noAuth: true, wantStatus: http.StatusUnauthorized},
		{
			name: "confirm email verification", method: http.MethodPost, target: "/auth/email-verification/confirm",
			body: `{"token":"valid-token"}`, noAuth: true, wantStatus: http.StatusOK,
		},
		{
			name: "confirm email verification invalid", method: http.MethodPost, target: "/auth/email-verification/confirm",
			body: `{"token":"bad-token"}`, noAuth: true,
			configure: func(h *userConformanceHarness) {
				h.verification.confirm = func(context.Context, string) error { return verification.ErrTokenInvalid }
			},
			wantStatus:    http.StatusBadRequest,
			wantErrorCode: "USER_VERIFICATION_TOKEN_INVALID",
		},
		{
			name: "confirm email verification reused", method: http.MethodPost, target: "/auth/email-verification/confirm",
			body: `{"token":"reused-token"}`, noAuth: true,
			configure: func(h *userConformanceHarness) {
				h.verification.confirm = func(context.Context, string) error { return verification.ErrTokenReused }
			},
			wantStatus:    http.StatusConflict,
			wantErrorCode: "USER_VERIFICATION_TOKEN_REUSED",
		},
		{
			name: "confirm email verification expired", method: http.MethodPost, target: "/auth/email-verification/confirm",
			body: `{"token":"expired-token"}`, noAuth: true,
			configure: func(h *userConformanceHarness) {
				h.verification.confirm = func(context.Context, string) error { return verification.ErrTokenExpired }
			},
			wantStatus:    http.StatusGone,
			wantErrorCode: "USER_VERIFICATION_TOKEN_EXPIRED",
		},
		{
			name: "confirm email verification validation error", method: http.MethodPost, target: "/auth/email-verification/confirm",
			body: `{}`, noAuth: true, wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "change password", method: http.MethodPost, target: "/users/me/password",
			body:       `{"current_password":"secret123","new_password":"newsecret123"}`,
			wantStatus: http.StatusNoContent,
		},
		{
			name: "change password wrong current password", method: http.MethodPost, target: "/users/me/password",
			body: `{"current_password":"wrongpassword","new_password":"newsecret123"}`,
			configure: func(h *userConformanceHarness) {
				h.sessionManager.changePassword = func(context.Context, pgtype.UUID, string, string) error {
					return usersession.ErrInvalidCredentials
				}
			},
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "USER_INVALID_CREDENTIALS",
		},
		{
			name: "change password validation error", method: http.MethodPost, target: "/users/me/password",
			body:       `{"current_password":"secret123","new_password":"short"}`,
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "change password internal error", method: http.MethodPost, target: "/users/me/password",
			body: `{"current_password":"secret123","new_password":"newsecret123"}`,
			configure: func(h *userConformanceHarness) {
				h.sessionManager.changePassword = func(context.Context, pgtype.UUID, string, string) error {
					return errors.New("db down")
				}
			},
			wantStatus: http.StatusInternalServerError,
		},
		{name: "change password missing auth", method: http.MethodPost, target: "/users/me/password", body: `{"current_password":"secret123","new_password":"newsecret123"}`, noAuth: true, wantStatus: http.StatusUnauthorized},
		{
			name: "request email change", method: http.MethodPost, target: "/users/me/email-change",
			body:       `{"new_email":"new@example.com","current_password":"secret123"}`,
			wantStatus: http.StatusAccepted,
		},
		{
			name: "request email change wrong password", method: http.MethodPost, target: "/users/me/email-change",
			body: `{"new_email":"new@example.com","current_password":"wrong"}`,
			configure: func(h *userConformanceHarness) {
				h.emailChange.requestChange = func(context.Context, pgtype.UUID, string, string) (string, error) {
					return "", emailchange.ErrInvalidCredentials
				}
			},
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "USER_INVALID_CREDENTIALS",
		},
		{
			name: "request email change email taken", method: http.MethodPost, target: "/users/me/email-change",
			body: `{"new_email":"taken@example.com","current_password":"secret123"}`,
			configure: func(h *userConformanceHarness) {
				h.emailChange.requestChange = func(context.Context, pgtype.UUID, string, string) (string, error) {
					return "", emailchange.ErrEmailTaken
				}
			},
			wantStatus:    http.StatusConflict,
			wantErrorCode: "USER_EMAIL_TAKEN",
		},
		{
			name: "request email change rate limited", method: http.MethodPost, target: "/users/me/email-change",
			body: `{"new_email":"new@example.com","current_password":"secret123"}`,
			configure: func(h *userConformanceHarness) {
				h.emailChange.requestChange = func(context.Context, pgtype.UUID, string, string) (string, error) {
					return "", &emailchange.RateLimitError{RetryAfterSeconds: 45}
				}
			},
			wantStatus:    http.StatusTooManyRequests,
			wantErrorCode: "USER_EMAIL_CHANGE_RATE_LIMITED",
		},
		{
			name: "request email change delivery unavailable", method: http.MethodPost, target: "/users/me/email-change",
			body: `{"new_email":"new@example.com","current_password":"secret123"}`,
			configure: func(h *userConformanceHarness) {
				h.emailChange.requestChange = func(context.Context, pgtype.UUID, string, string) (string, error) {
					return "", emailchange.ErrDeliveryUnavailable
				}
			},
			wantStatus:    http.StatusServiceUnavailable,
			wantErrorCode: "USER_EMAIL_DELIVERY_UNAVAILABLE",
		},
		{
			name: "request email change validation error", method: http.MethodPost, target: "/users/me/email-change",
			body: `{"new_email":"bad"}`, wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{name: "request email change missing auth", method: http.MethodPost, target: "/users/me/email-change", body: `{"new_email":"new@example.com","current_password":"secret123"}`, noAuth: true, wantStatus: http.StatusUnauthorized},
		{name: "resend email change", method: http.MethodPost, target: "/users/me/email-change/resend", wantStatus: http.StatusAccepted},
		{
			name: "resend email change not pending", method: http.MethodPost, target: "/users/me/email-change/resend",
			configure: func(h *userConformanceHarness) {
				h.emailChange.resend = func(context.Context, pgtype.UUID) (string, error) {
					return "", emailchange.ErrNotPending
				}
			},
			wantStatus:    http.StatusConflict,
			wantErrorCode: "USER_EMAIL_CHANGE_NOT_PENDING",
		},
		{
			name: "resend email change rate limited", method: http.MethodPost, target: "/users/me/email-change/resend",
			configure: func(h *userConformanceHarness) {
				h.emailChange.resend = func(context.Context, pgtype.UUID) (string, error) {
					return "", &emailchange.RateLimitError{RetryAfterSeconds: 30}
				}
			},
			wantStatus:    http.StatusTooManyRequests,
			wantErrorCode: "USER_EMAIL_CHANGE_RATE_LIMITED",
		},
		{
			name: "resend email change delivery unavailable", method: http.MethodPost, target: "/users/me/email-change/resend",
			configure: func(h *userConformanceHarness) {
				h.emailChange.resend = func(context.Context, pgtype.UUID) (string, error) {
					return "", emailchange.ErrDeliveryUnavailable
				}
			},
			wantStatus:    http.StatusServiceUnavailable,
			wantErrorCode: "USER_EMAIL_DELIVERY_UNAVAILABLE",
		},
		{name: "resend email change missing auth", method: http.MethodPost, target: "/users/me/email-change/resend", noAuth: true, wantStatus: http.StatusUnauthorized},
		{name: "cancel email change", method: http.MethodDelete, target: "/users/me/email-change", wantStatus: http.StatusNoContent},
		{name: "cancel email change missing auth", method: http.MethodDelete, target: "/users/me/email-change", noAuth: true, wantStatus: http.StatusUnauthorized},
		{
			name: "confirm email change", method: http.MethodPost, target: "/auth/email-change/confirm",
			body: `{"token":"valid-token"}`, noAuth: true, wantStatus: http.StatusOK,
		},
		{
			name: "confirm email change invalid", method: http.MethodPost, target: "/auth/email-change/confirm",
			body: `{"token":"bad-token"}`, noAuth: true,
			configure: func(h *userConformanceHarness) {
				h.emailChange.confirm = func(context.Context, string) (emailchange.ConfirmResult, error) {
					return emailchange.ConfirmResult{}, emailchange.ErrTokenInvalid
				}
			},
			wantStatus:    http.StatusBadRequest,
			wantErrorCode: "USER_EMAIL_CHANGE_TOKEN_INVALID",
		},
		{
			name: "confirm email change reused", method: http.MethodPost, target: "/auth/email-change/confirm",
			body: `{"token":"reused-token"}`, noAuth: true,
			configure: func(h *userConformanceHarness) {
				h.emailChange.confirm = func(context.Context, string) (emailchange.ConfirmResult, error) {
					return emailchange.ConfirmResult{}, emailchange.ErrTokenReused
				}
			},
			wantStatus:    http.StatusConflict,
			wantErrorCode: "USER_EMAIL_CHANGE_TOKEN_REUSED",
		},
		{
			name: "confirm email change email taken", method: http.MethodPost, target: "/auth/email-change/confirm",
			body: `{"token":"taken-token"}`, noAuth: true,
			configure: func(h *userConformanceHarness) {
				h.emailChange.confirm = func(context.Context, string) (emailchange.ConfirmResult, error) {
					return emailchange.ConfirmResult{}, emailchange.ErrEmailTaken
				}
			},
			wantStatus:    http.StatusConflict,
			wantErrorCode: "USER_EMAIL_TAKEN",
		},
		{
			name: "confirm email change expired", method: http.MethodPost, target: "/auth/email-change/confirm",
			body: `{"token":"expired-token"}`, noAuth: true,
			configure: func(h *userConformanceHarness) {
				h.emailChange.confirm = func(context.Context, string) (emailchange.ConfirmResult, error) {
					return emailchange.ConfirmResult{}, emailchange.ErrTokenExpired
				}
			},
			wantStatus:    http.StatusGone,
			wantErrorCode: "USER_EMAIL_CHANGE_TOKEN_EXPIRED",
		},
		{
			name: "confirm email change validation error", method: http.MethodPost, target: "/auth/email-change/confirm",
			body: `{}`, noAuth: true, wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			harness := newUserConformance(t)
			if tc.configure != nil {
				tc.configure(harness)
			}

			buildRequest := func() *http.Request {
				var body io.Reader
				if tc.body != "" {
					body = strings.NewReader(tc.body)
				}
				req := httptest.NewRequest(tc.method, tc.target, body)
				req.Header.Set("Content-Type", "application/json")
				switch {
				case tc.rawAuth != "":
					req.Header.Set("Authorization", tc.rawAuth)
				case !tc.noAuth:
					req.Header.Set("Authorization", "Bearer "+harness.token(t, subject))
				}
				return req
			}

			httpcontract.RunExchange(t, doc, harness.router, buildRequest, httpcontract.ExchangeOptions{
				ValidateRequest: !tc.responseOnly,
				WantStatus:      tc.wantStatus,
			})

			if tc.wantErrorCode != "" {
				rec := httptest.NewRecorder()
				harness.router.ServeHTTP(rec, buildRequest())
				wantErrorCode(t, rec, tc.wantErrorCode)
			}
		})
	}
}
