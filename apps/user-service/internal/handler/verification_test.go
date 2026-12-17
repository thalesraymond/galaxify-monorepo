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

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/ratelimit"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/verification"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

type mockVerificationService struct {
	resend  func(ctx context.Context, userID pgtype.UUID) error
	confirm func(ctx context.Context, token string) error
}

func (m *mockVerificationService) Resend(ctx context.Context, userID pgtype.UUID) error {
	if m.resend != nil {
		return m.resend(ctx, userID)
	}
	return nil
}

func (m *mockVerificationService) Confirm(ctx context.Context, token string) error {
	if m.confirm != nil {
		return m.confirm(ctx, token)
	}
	return nil
}

func newTestVerificationRouter(t *testing.T, svc VerificationService, rl *ratelimit.IPLimiter) (http.Handler, ed25519.PrivateKey, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	const kid = "test-kid"
	authHandshake := sharedhttp.NewAuthHandshake(auth.NewStaticJWKSCache(kid, pub))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	mux := http.NewServeMux()
	NewVerificationHandler(svc, authHandshake, rl, logger).RegisterRoutes(mux)
	return sharedhttp.RequestIDMiddleware(mux), priv, kid
}

func TestVerificationHandler_Resend(t *testing.T) {
	userID := uuid.New().String()

	tests := []struct {
		name           string
		err            error
		noAuth         bool
		wantStatus     int
		wantErrorCode  string
		wantRetryAfter string
	}{
		{name: "sent", wantStatus: http.StatusAccepted},
		{name: "already verified", err: verification.ErrAlreadyVerified, wantStatus: http.StatusNoContent},
		{name: "rate limited", err: &verification.RateLimitError{RetryAfterSeconds: 42}, wantStatus: http.StatusTooManyRequests, wantErrorCode: "USER_VERIFICATION_RATE_LIMITED", wantRetryAfter: "42"},
		{name: "delivery unavailable", err: verification.ErrDeliveryUnavailable, wantStatus: http.StatusServiceUnavailable, wantErrorCode: "USER_EMAIL_DELIVERY_UNAVAILABLE"},
		{name: "missing auth", noAuth: true, wantStatus: http.StatusUnauthorized, wantErrorCode: "AUTH_MISSING_HEADER"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotUserID pgtype.UUID
			svc := &mockVerificationService{
				resend: func(_ context.Context, uid pgtype.UUID) error {
					gotUserID = uid
					return tc.err
				},
			}
			router, priv, kid := newTestVerificationRouter(t, svc, nil)
			req := httptest.NewRequest(http.MethodPost, "/users/me/email-verification", nil)
			if !tc.noAuth {
				tok, err := auth.IssueAccessToken(priv, kid, userID, "pilot@example.com", false)
				if err != nil {
					t.Fatal(err)
				}
				req.Header.Set("Authorization", "Bearer "+tok)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !tc.noAuth && sharedhttp.UUIDToString(gotUserID) != userID {
				t.Fatalf("gotUserID = %q, want %q", sharedhttp.UUIDToString(gotUserID), userID)
			}
			if tc.wantRetryAfter != "" && rec.Header().Get("Retry-After") != tc.wantRetryAfter {
				t.Fatalf("Retry-After = %q, want %q", rec.Header().Get("Retry-After"), tc.wantRetryAfter)
			}
			if tc.wantErrorCode != "" {
				wantErrorCode(t, rec, tc.wantErrorCode)
			}
		})
	}
}

func TestVerificationHandler_Confirm(t *testing.T) {
	tests := []struct {
		name          string
		body          string
		err           error
		wantStatus    int
		wantErrorCode string
	}{
		{name: "success", body: `{"token":"abc123"}`, wantStatus: http.StatusOK},
		{name: "invalid token", body: `{"token":"abc123"}`, err: verification.ErrTokenInvalid, wantStatus: http.StatusBadRequest, wantErrorCode: "USER_VERIFICATION_TOKEN_INVALID"},
		{name: "reused token", body: `{"token":"abc123"}`, err: verification.ErrTokenReused, wantStatus: http.StatusConflict, wantErrorCode: "USER_VERIFICATION_TOKEN_REUSED"},
		{name: "expired token", body: `{"token":"abc123"}`, err: verification.ErrTokenExpired, wantStatus: http.StatusGone, wantErrorCode: "USER_VERIFICATION_TOKEN_EXPIRED"},
		{name: "empty token", body: `{"token":"   "}`, wantStatus: http.StatusUnprocessableEntity, wantErrorCode: "VALIDATION_FAILED"},
		{name: "malformed json", body: `{`, wantStatus: http.StatusUnprocessableEntity, wantErrorCode: "VALIDATION_FAILED"},
		{name: "internal error", body: `{"token":"abc123"}`, err: errors.New("db down"), wantStatus: http.StatusInternalServerError, wantErrorCode: "INTERNAL_ERROR"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var gotToken string
			svc := &mockVerificationService{
				confirm: func(_ context.Context, token string) error {
					gotToken = token
					return tc.err
				},
			}
			router, _, _ := newTestVerificationRouter(t, svc, nil)
			req := httptest.NewRequest(http.MethodPost, "/auth/email-verification/confirm", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%s)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantStatus == http.StatusOK {
				var resp confirmVerificationResponse
				if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
					t.Fatalf("decode response: %v", err)
				}
				if !resp.EmailVerified {
					t.Fatal("expected email_verified = true")
				}
				if gotToken != "abc123" {
					t.Fatalf("gotToken = %q, want abc123", gotToken)
				}
			}
			if tc.wantErrorCode != "" {
				wantErrorCode(t, rec, tc.wantErrorCode)
			}
		})
	}
}

func TestVerificationHandler_ConfirmRateLimit(t *testing.T) {
	rl := ratelimit.NewIPLimiter(10, 1, 100)
	router, _, _ := newTestVerificationRouter(t, &mockVerificationService{}, rl)

	for i, wantStatus := range []int{http.StatusOK, http.StatusTooManyRequests} {
		req := httptest.NewRequest(http.MethodPost, "/auth/email-verification/confirm", strings.NewReader(`{"token":"abc"}`))
		req.RemoteAddr = "192.0.2.50:1234"
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != wantStatus {
			t.Fatalf("request %d status = %d, want %d", i+1, rec.Code, wantStatus)
		}
		if wantStatus == http.StatusTooManyRequests {
			wantErrorCode(t, rec, "USER_RATE_LIMITED")
		}
	}
}
