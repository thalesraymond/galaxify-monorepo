package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/ratelimit"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/verification"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

// VerificationService is the handler-owned domain boundary for email verification.
type VerificationService interface {
	Resend(ctx context.Context, userID pgtype.UUID) error
	Confirm(ctx context.Context, token string) error
}

// VerificationHandler handles email verification resend and confirmation.
type VerificationHandler struct {
	service       VerificationService
	authHandshake *sharedhttp.AuthHandshake
	rateLimiter   *ratelimit.IPLimiter
	logger        *slog.Logger
}

// NewVerificationHandler constructs a VerificationHandler.
func NewVerificationHandler(
	service VerificationService,
	authHandshake *sharedhttp.AuthHandshake,
	rateLimiter *ratelimit.IPLimiter,
	logger *slog.Logger,
) *VerificationHandler {
	return &VerificationHandler{
		service:       service,
		authHandshake: authHandshake,
		rateLimiter:   rateLimiter,
		logger:        logger,
	}
}

// RegisterRoutes wires the email verification routes into mux.
func (h *VerificationHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("POST /users/me/email-verification", h.authHandshake.RequireAuth(h.Resend))
	if h.rateLimiter != nil {
		mux.Handle("POST /auth/email-verification/confirm", h.rateLimiter.Wrap(h.Confirm))
		return
	}
	mux.HandleFunc("POST /auth/email-verification/confirm", h.Confirm)
}

type resendVerificationResponse struct {
	Status string `json:"status"`
}

type confirmVerificationRequest struct {
	Token string `json:"token"`
}

type confirmVerificationResponse struct {
	EmailVerified bool `json:"email_verified"`
}

// Resend handles POST /users/me/email-verification for the authenticated user.
func (h *VerificationHandler) Resend(w http.ResponseWriter, r *http.Request, userID string) {
	pgID, err := sharedhttp.ParseUUID(userID)
	if err != nil {
		sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "invalid user identity")
		return
	}

	err = h.service.Resend(r.Context(), pgID)
	if err == nil {
		sharedhttp.WriteJSON(w, http.StatusAccepted, resendVerificationResponse{Status: "sent"})
		return
	}

	if errors.Is(err, verification.ErrAlreadyVerified) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if errors.Is(err, verification.ErrUserNotFound) {
		sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "user not found")
		return
	}
	var rlErr *verification.RateLimitError
	if errors.As(err, &rlErr) {
		w.Header().Set("Retry-After", strconv.Itoa(rlErr.RetryAfterSeconds))
		sharedhttp.WriteError(w, http.StatusTooManyRequests, "USER_VERIFICATION_RATE_LIMITED", "Too many verification emails requested")
		return
	}
	if errors.Is(err, verification.ErrDeliveryUnavailable) {
		sharedhttp.WriteError(w, http.StatusServiceUnavailable, "USER_EMAIL_DELIVERY_UNAVAILABLE", "Email delivery temporarily unavailable")
		return
	}

	sharedhttp.WriteInternal(w, r, err, h.logger)
}

// Confirm handles POST /auth/email-verification/confirm.
func (h *VerificationHandler) Confirm(w http.ResponseWriter, r *http.Request) {
	var req confirmVerificationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sharedhttp.WriteValidationError(w, map[string]string{"body": "invalid JSON body"})
		return
	}

	token := strings.TrimSpace(req.Token)
	if token == "" {
		sharedhttp.WriteValidationError(w, map[string]string{"token": "token is required"})
		return
	}

	err := h.service.Confirm(r.Context(), token)
	if err == nil {
		sharedhttp.WriteJSON(w, http.StatusOK, confirmVerificationResponse{EmailVerified: true})
		return
	}

	switch {
	case errors.Is(err, verification.ErrTokenInvalid):
		sharedhttp.WriteError(w, http.StatusBadRequest, "USER_VERIFICATION_TOKEN_INVALID", "Verification token is invalid")
	case errors.Is(err, verification.ErrTokenReused):
		sharedhttp.WriteError(w, http.StatusConflict, "USER_VERIFICATION_TOKEN_REUSED", "Verification token has already been used")
	case errors.Is(err, verification.ErrTokenExpired):
		sharedhttp.WriteError(w, http.StatusGone, "USER_VERIFICATION_TOKEN_EXPIRED", "Verification token has expired")
	default:
		sharedhttp.WriteInternal(w, r, err, h.logger)
	}
}
