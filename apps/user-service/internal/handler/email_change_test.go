package handler

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/emailchange"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/ratelimit"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

type mockEmailChangeService struct {
	requestChange func(ctx context.Context, userID pgtype.UUID, currentPassword, newEmail string) (string, error)
	resend        func(ctx context.Context, userID pgtype.UUID) (string, error)
	cancel        func(ctx context.Context, userID pgtype.UUID) error
	confirm       func(ctx context.Context, token string) (emailchange.ConfirmResult, error)
}

func (m *mockEmailChangeService) RequestChange(ctx context.Context, userID pgtype.UUID, currentPassword, newEmail string) (string, error) {
	if m.requestChange != nil {
		return m.requestChange(ctx, userID, currentPassword, newEmail)
	}
	return newEmail, nil
}

func (m *mockEmailChangeService) Resend(ctx context.Context, userID pgtype.UUID) (string, error) {
	if m.resend != nil {
		return m.resend(ctx, userID)
	}
	return "new@example.com", nil
}

func (m *mockEmailChangeService) Cancel(ctx context.Context, userID pgtype.UUID) error {
	if m.cancel != nil {
		return m.cancel(ctx, userID)
	}
	return nil
}

func (m *mockEmailChangeService) Confirm(ctx context.Context, token string) (emailchange.ConfirmResult, error) {
	if m.confirm != nil {
		return m.confirm(ctx, token)
	}
	return emailchange.ConfirmResult{Email: "new@example.com", EmailVerified: true}, nil
}

func newTestEmailChangeRouter(t *testing.T, svc EmailChangeService, rl *ratelimit.IPLimiter) (http.Handler, ed25519.PrivateKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const kid = "test-kid"
	authHandshake := sharedhttp.NewAuthHandshake(auth.NewStaticJWKSCache(kid, pub))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	mux := http.NewServeMux()
	NewEmailChangeHandler(svc, authHandshake, rl, logger).RegisterRoutes(mux)
	return sharedhttp.RequestIDMiddleware(mux), priv, kid
}

func TestEmailChangeHandler_RequestChange(t *testing.T) {
	userID := uuid.New().String()

	tests := []struct {
		name           string
		body           string
		noAuth         bool
		err            error
		wantStatus     int
		wantErrorCode  string
		wantFieldError map[string]string
		wantRetryAfter string
		wantNewEmail   string
		wantPassword   string
	}{
		{
			name:         "accepted and normalizes email",
			body:         `{"new_email":"  New@Example.COM ","current_password":"secret123"}`,
			wantStatus:   http.StatusAccepted,
			wantNewEmail: "new@example.com",
			wantPassword: "secret123",
		},
		{
			name:          "missing auth",
			body:          `{"new_email":"new@example.com","current_password":"secret123"}`,
			noAuth:        true,
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "AUTH_MISSING_HEADER",
		},
		{
			name:           "malformed json",
			body:           `{`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"body": "invalid JSON body"},
		},
		{
			name:           "missing fields",
			body:           `{}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"new_email": "new_email is required", "current_password": "current_password is required"},
		},
		{
			name:           "invalid email format",
			body:           `{"new_email":"not-an-email","current_password":"secret123"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"new_email": "invalid email format"},
		},
		{
			name:           "same email",
			body:           `{"new_email":"same@example.com","current_password":"secret123"}`,
			err:            emailchange.ErrSameEmail,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"new_email": "new_email must be different from current email"},
		},
		{
			name:          "wrong password",
			body:          `{"new_email":"new@example.com","current_password":"wrong"}`,
			err:           emailchange.ErrInvalidCredentials,
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "USER_INVALID_CREDENTIALS",
		},
		{
			name:          "user not found",
			body:          `{"new_email":"new@example.com","current_password":"secret123"}`,
			err:           emailchange.ErrUserNotFound,
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "AUTH_INVALID_TOKEN",
		},
		{
			name:          "email taken",
			body:          `{"new_email":"taken@example.com","current_password":"secret123"}`,
			err:           emailchange.ErrEmailTaken,
			wantStatus:    http.StatusConflict,
			wantErrorCode: "USER_EMAIL_TAKEN",
		},
		{
			name:           "rate limited",
			body:           `{"new_email":"new@example.com","current_password":"secret123"}`,
			err:            &emailchange.RateLimitError{RetryAfterSeconds: 45},
			wantStatus:     http.StatusTooManyRequests,
			wantErrorCode:  "USER_EMAIL_CHANGE_RATE_LIMITED",
			wantRetryAfter: "45",
		},
		{
			name:          "delivery unavailable",
			body:          `{"new_email":"new@example.com","current_password":"secret123"}`,
			err:           emailchange.ErrDeliveryUnavailable,
			wantStatus:    http.StatusServiceUnavailable,
			wantErrorCode: "USER_EMAIL_DELIVERY_UNAVAILABLE",
		},
		{
			name:          "internal error",
			body:          `{"new_email":"new@example.com","current_password":"secret123"}`,
			err:           errors.New("db down"),
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotUserID pgtype.UUID
			var gotPass, gotEmail string
			svc := &mockEmailChangeService{
				requestChange: func(_ context.Context, uid pgtype.UUID, pw, email string) (string, error) {
					gotUserID = uid
					gotPass = pw
					gotEmail = email
					return email, tc.err
				},
			}
			router, priv, kid := newTestEmailChangeRouter(t, svc, nil)
			req := httptest.NewRequest(http.MethodPost, "/users/me/email-change", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			if !tc.noAuth {
				tok, err := auth.IssueAccessToken(priv, kid, userID, "old@example.com", true)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+tok)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			wantStatus(t, rec, tc.wantStatus)
			if tc.wantRetryAfter != "" && rec.Header().Get("Retry-After") != tc.wantRetryAfter {
				t.Fatalf("Retry-After = %q, want %q", rec.Header().Get("Retry-After"), tc.wantRetryAfter)
			}
			if tc.wantFieldError != nil {
				var errResp sharedhttp.ErrorResponse
				decodeBody(t, rec, &errResp)
				if errResp.Error.Code != "VALIDATION_FAILED" {
					t.Errorf("error code = %q, want VALIDATION_FAILED", errResp.Error.Code)
				}
				if errResp.Error.Details == nil {
					t.Fatalf("expected field errors, got none")
				}
				for field, msg := range tc.wantFieldError {
					if got := errResp.Error.Details.FieldErrors[field]; got != msg {
						t.Errorf("field error for %q = %q, want %q", field, got, msg)
					}
				}
				return
			}
			if tc.wantErrorCode != "" {
				wantErrorCode(t, rec, tc.wantErrorCode)
				return
			}
			if sharedhttp.UUIDToString(gotUserID) != userID {
				t.Fatalf("userID = %q, want %q", sharedhttp.UUIDToString(gotUserID), userID)
			}
			if gotEmail != tc.wantNewEmail || gotPass != tc.wantPassword {
				t.Fatalf("forwarded = (%q, %q), want (%q, %q)", gotEmail, gotPass, tc.wantNewEmail, tc.wantPassword)
			}
			var resp emailChangeSentResponse
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if resp.Status != "sent" || resp.PendingEmail != tc.wantNewEmail {
				t.Fatalf("resp = %+v", resp)
			}
		})
	}
}

func TestEmailChangeHandler_Resend(t *testing.T) {
	userID := uuid.New().String()

	tests := []struct {
		name           string
		noAuth         bool
		err            error
		wantStatus     int
		wantErrorCode  string
		wantRetryAfter string
	}{
		{name: "sent", wantStatus: http.StatusAccepted},
		{name: "missing auth", noAuth: true, wantStatus: http.StatusUnauthorized, wantErrorCode: "AUTH_MISSING_HEADER"},
		{name: "user not found", err: emailchange.ErrUserNotFound, wantStatus: http.StatusUnauthorized, wantErrorCode: "AUTH_INVALID_TOKEN"},
		{name: "not pending", err: emailchange.ErrNotPending, wantStatus: http.StatusConflict, wantErrorCode: "USER_EMAIL_CHANGE_NOT_PENDING"},
		{name: "email taken", err: emailchange.ErrEmailTaken, wantStatus: http.StatusConflict, wantErrorCode: "USER_EMAIL_TAKEN"},
		{name: "rate limited", err: &emailchange.RateLimitError{RetryAfterSeconds: 30}, wantStatus: http.StatusTooManyRequests, wantErrorCode: "USER_EMAIL_CHANGE_RATE_LIMITED", wantRetryAfter: "30"},
		{name: "delivery unavailable", err: emailchange.ErrDeliveryUnavailable, wantStatus: http.StatusServiceUnavailable, wantErrorCode: "USER_EMAIL_DELIVERY_UNAVAILABLE"},
		{name: "internal error", err: errors.New("db down"), wantStatus: http.StatusInternalServerError, wantErrorCode: "INTERNAL_ERROR"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotUserID pgtype.UUID
			svc := &mockEmailChangeService{
				resend: func(_ context.Context, uid pgtype.UUID) (string, error) {
					gotUserID = uid
					return "pending@example.com", tc.err
				},
			}
			router, priv, kid := newTestEmailChangeRouter(t, svc, nil)
			req := httptest.NewRequest(http.MethodPost, "/users/me/email-change/resend", nil)
			if !tc.noAuth {
				tok, err := auth.IssueAccessToken(priv, kid, userID, "old@example.com", true)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+tok)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			wantStatus(t, rec, tc.wantStatus)
			if tc.wantRetryAfter != "" && rec.Header().Get("Retry-After") != tc.wantRetryAfter {
				t.Fatalf("Retry-After = %q, want %q", rec.Header().Get("Retry-After"), tc.wantRetryAfter)
			}
			if tc.wantErrorCode != "" {
				wantErrorCode(t, rec, tc.wantErrorCode)
				return
			}
			if sharedhttp.UUIDToString(gotUserID) != userID {
				t.Fatalf("userID = %q, want %q", sharedhttp.UUIDToString(gotUserID), userID)
			}
			var resp emailChangeSentResponse
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if resp.Status != "sent" || resp.PendingEmail != "pending@example.com" {
				t.Fatalf("resp = %+v", resp)
			}
		})
	}
}

func TestEmailChangeHandler_Cancel(t *testing.T) {
	userID := uuid.New().String()

	tests := []struct {
		name          string
		noAuth        bool
		err           error
		wantStatus    int
		wantErrorCode string
	}{
		{name: "idempotent 204", wantStatus: http.StatusNoContent},
		{name: "missing auth", noAuth: true, wantStatus: http.StatusUnauthorized, wantErrorCode: "AUTH_MISSING_HEADER"},
		{name: "user not found", err: emailchange.ErrUserNotFound, wantStatus: http.StatusUnauthorized, wantErrorCode: "AUTH_INVALID_TOKEN"},
		{name: "internal error", err: errors.New("db down"), wantStatus: http.StatusInternalServerError, wantErrorCode: "INTERNAL_ERROR"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotUserID pgtype.UUID
			svc := &mockEmailChangeService{
				cancel: func(_ context.Context, uid pgtype.UUID) error {
					gotUserID = uid
					return tc.err
				},
			}
			router, priv, kid := newTestEmailChangeRouter(t, svc, nil)
			req := httptest.NewRequest(http.MethodDelete, "/users/me/email-change", nil)
			if !tc.noAuth {
				tok, err := auth.IssueAccessToken(priv, kid, userID, "old@example.com", true)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+tok)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			wantStatus(t, rec, tc.wantStatus)
			if tc.wantErrorCode != "" {
				wantErrorCode(t, rec, tc.wantErrorCode)
				return
			}
			if sharedhttp.UUIDToString(gotUserID) != userID {
				t.Fatalf("userID = %q, want %q", sharedhttp.UUIDToString(gotUserID), userID)
			}
			if rec.Body.Len() != 0 {
				t.Fatalf("expected empty 204 body, got %q", rec.Body.String())
			}
		})
	}
}

func TestEmailChangeHandler_Confirm(t *testing.T) {
	tests := []struct {
		name          string
		body          string
		err           error
		wantStatus    int
		wantErrorCode string
	}{
		{name: "success", body: `{"token":"abc123"}`, wantStatus: http.StatusOK},
		{name: "invalid token", body: `{"token":"abc123"}`, err: emailchange.ErrTokenInvalid, wantStatus: http.StatusBadRequest, wantErrorCode: "USER_EMAIL_CHANGE_TOKEN_INVALID"},
		{name: "reused token", body: `{"token":"abc123"}`, err: emailchange.ErrTokenReused, wantStatus: http.StatusConflict, wantErrorCode: "USER_EMAIL_CHANGE_TOKEN_REUSED"},
		{name: "email taken", body: `{"token":"abc123"}`, err: emailchange.ErrEmailTaken, wantStatus: http.StatusConflict, wantErrorCode: "USER_EMAIL_TAKEN"},
		{name: "expired token", body: `{"token":"abc123"}`, err: emailchange.ErrTokenExpired, wantStatus: http.StatusGone, wantErrorCode: "USER_EMAIL_CHANGE_TOKEN_EXPIRED"},
		{name: "empty token", body: `{"token":"   "}`, wantStatus: http.StatusUnprocessableEntity, wantErrorCode: "VALIDATION_FAILED"},
		{name: "malformed json", body: `{`, wantStatus: http.StatusUnprocessableEntity, wantErrorCode: "VALIDATION_FAILED"},
		{name: "internal error", body: `{"token":"abc123"}`, err: errors.New("db down"), wantStatus: http.StatusInternalServerError, wantErrorCode: "INTERNAL_ERROR"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotToken string
			svc := &mockEmailChangeService{
				confirm: func(_ context.Context, token string) (emailchange.ConfirmResult, error) {
					gotToken = token
					return emailchange.ConfirmResult{Email: "new@example.com", EmailVerified: true}, tc.err
				},
			}
			router, _, _ := newTestEmailChangeRouter(t, svc, nil)
			req := httptest.NewRequest(http.MethodPost, "/auth/email-change/confirm", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			wantStatus(t, rec, tc.wantStatus)
			if tc.wantErrorCode != "" {
				wantErrorCode(t, rec, tc.wantErrorCode)
				return
			}
			if gotToken != "abc123" {
				t.Fatalf("gotToken = %q, want abc123", gotToken)
			}
			var resp confirmEmailChangeResponse
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Fatalf("decode response: %v", err)
			}
			if resp.Email != "new@example.com" || !resp.EmailVerified {
				t.Fatalf("resp = %+v", resp)
			}
		})
	}
}

func TestEmailChangeHandler_ConfirmRateLimit(t *testing.T) {
	rl := ratelimit.NewIPLimiter(10, 1, 100)
	router, _, _ := newTestEmailChangeRouter(t, &mockEmailChangeService{}, rl)

	for i, wantStatusCode := range []int{http.StatusOK, http.StatusTooManyRequests} {
		req := httptest.NewRequest(http.MethodPost, "/auth/email-change/confirm", strings.NewReader(`{"token":"abc"}`))
		req.RemoteAddr = "192.0.2.99:1234"
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != wantStatusCode {
			t.Fatalf("request %d status = %d, want %d", i+1, rec.Code, wantStatusCode)
		}
		if wantStatusCode == http.StatusTooManyRequests {
			wantErrorCode(t, rec, "USER_RATE_LIMITED")
			if rec.Header().Get("Retry-After") == "" {
				t.Fatal("expected Retry-After header on 429")
			}
		}
	}
}
