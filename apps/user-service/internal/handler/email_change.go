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

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/emailchange"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/ratelimit"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

// EmailChangeService is the handler-owned domain boundary for verified email changes.
type EmailChangeService interface {
	RequestChange(ctx context.Context, userID pgtype.UUID, currentPassword, newEmail string) (string, error)
	Resend(ctx context.Context, userID pgtype.UUID) (string, error)
	Cancel(ctx context.Context, userID pgtype.UUID) error
	Confirm(ctx context.Context, token string) (emailchange.ConfirmResult, error)
}

// EmailChangeHandler handles email-change initiation, resend, cancellation, and confirmation.
type EmailChangeHandler struct {
	service       EmailChangeService
	authHandshake *sharedhttp.AuthHandshake
	rateLimiter   *ratelimit.IPLimiter
	logger        *slog.Logger
}

// NewEmailChangeHandler constructs an EmailChangeHandler.
func NewEmailChangeHandler(
	service EmailChangeService,
	authHandshake *sharedhttp.AuthHandshake,
	rateLimiter *ratelimit.IPLimiter,
	logger *slog.Logger,
) *EmailChangeHandler {
	return &EmailChangeHandler{
		service:       service,
		authHandshake: authHandshake,
		rateLimiter:   rateLimiter,
		logger:        logger,
	}
}

// RegisterRoutes wires the verified email-change routes into mux.
func (h *EmailChangeHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.Handle("POST /users/me/email-change", h.authHandshake.RequireAuth(h.RequestChange))
	mux.Handle("POST /users/me/email-change/resend", h.authHandshake.RequireAuth(h.Resend))
	mux.Handle("DELETE /users/me/email-change", h.authHandshake.RequireAuth(h.Cancel))
	if h.rateLimiter != nil {
		mux.Handle("POST /auth/email-change/confirm", h.rateLimiter.Wrap(h.Confirm))
		return
	}
	mux.HandleFunc("POST /auth/email-change/confirm", h.Confirm)
}

type requestEmailChangeRequest struct {
	NewEmail        string `json:"new_email"`
	CurrentPassword string `json:"current_password"`
}

type emailChangeSentResponse struct {
	Status       string `json:"status"`
	PendingEmail string `json:"pending_email"`
}

type confirmEmailChangeRequest struct {
	Token string `json:"token"`
}

type confirmEmailChangeResponse struct {
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
}

// RequestChange handles POST /users/me/email-change for the authenticated user.
func (h *EmailChangeHandler) RequestChange(w http.ResponseWriter, r *http.Request, userID string) {
	pgID, err := sharedhttp.ParseUUID(userID)
	if err != nil {
		sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "invalid user identity")
		return
	}

	var req requestEmailChangeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sharedhttp.WriteValidationError(w, map[string]string{"body": "invalid JSON body"})
		return
	}

	newEmail := strings.ToLower(strings.TrimSpace(req.NewEmail))
	fieldErrors := make(map[string]string)
	if newEmail == "" {
		fieldErrors["new_email"] = "new_email is required"
	} else if !emailRegex.MatchString(newEmail) {
		fieldErrors["new_email"] = "invalid email format"
	}
	if req.CurrentPassword == "" {
		fieldErrors["current_password"] = "current_password is required"
	}
	if len(fieldErrors) > 0 {
		sharedhttp.WriteValidationError(w, fieldErrors)
		return
	}

	pendingEmail, err := h.service.RequestChange(r.Context(), pgID, req.CurrentPassword, newEmail)
	if err == nil {
		sharedhttp.WriteJSON(w, http.StatusAccepted, emailChangeSentResponse{
			Status:       "sent",
			PendingEmail: pendingEmail,
		})
		return
	}

	var rlErr *emailchange.RateLimitError
	switch {
	case errors.Is(err, emailchange.ErrUserNotFound):
		sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "user not found")
	case errors.Is(err, emailchange.ErrInvalidCredentials):
		sharedhttp.WriteError(w, http.StatusUnauthorized, "USER_INVALID_CREDENTIALS", "Invalid credentials")
	case errors.Is(err, emailchange.ErrSameEmail):
		sharedhttp.WriteValidationError(w, map[string]string{"new_email": "new_email must be different from current email"})
	case errors.Is(err, emailchange.ErrEmailTaken):
		sharedhttp.WriteError(w, http.StatusConflict, "USER_EMAIL_TAKEN", "Email already registered")
	case errors.As(err, &rlErr):
		w.Header().Set("Retry-After", strconv.Itoa(rlErr.RetryAfterSeconds))
		sharedhttp.WriteError(w, http.StatusTooManyRequests, "USER_EMAIL_CHANGE_RATE_LIMITED", "Too many email change requests")
	case errors.Is(err, emailchange.ErrDeliveryUnavailable):
		sharedhttp.WriteError(w, http.StatusServiceUnavailable, "USER_EMAIL_DELIVERY_UNAVAILABLE", "Email delivery temporarily unavailable")
	default:
		sharedhttp.WriteInternal(w, r, err, h.logger)
	}
}

// Resend handles POST /users/me/email-change/resend for the authenticated user.
func (h *EmailChangeHandler) Resend(w http.ResponseWriter, r *http.Request, userID string) {
	pgID, err := sharedhttp.ParseUUID(userID)
	if err != nil {
		sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "invalid user identity")
		return
	}

	pendingEmail, err := h.service.Resend(r.Context(), pgID)
	if err == nil {
		sharedhttp.WriteJSON(w, http.StatusAccepted, emailChangeSentResponse{
			Status:       "sent",
			PendingEmail: pendingEmail,
		})
		return
	}

	var rlErr *emailchange.RateLimitError
	switch {
	case errors.Is(err, emailchange.ErrUserNotFound):
		sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "user not found")
	case errors.Is(err, emailchange.ErrNotPending):
		sharedhttp.WriteError(w, http.StatusConflict, "USER_EMAIL_CHANGE_NOT_PENDING", "No pending email change request")
	case errors.Is(err, emailchange.ErrEmailTaken):
		sharedhttp.WriteError(w, http.StatusConflict, "USER_EMAIL_TAKEN", "Email already registered")
	case errors.As(err, &rlErr):
		w.Header().Set("Retry-After", strconv.Itoa(rlErr.RetryAfterSeconds))
		sharedhttp.WriteError(w, http.StatusTooManyRequests, "USER_EMAIL_CHANGE_RATE_LIMITED", "Too many email change requests")
	case errors.Is(err, emailchange.ErrDeliveryUnavailable):
		sharedhttp.WriteError(w, http.StatusServiceUnavailable, "USER_EMAIL_DELIVERY_UNAVAILABLE", "Email delivery temporarily unavailable")
	default:
		sharedhttp.WriteInternal(w, r, err, h.logger)
	}
}

// Cancel handles DELETE /users/me/email-change for the authenticated user.
func (h *EmailChangeHandler) Cancel(w http.ResponseWriter, r *http.Request, userID string) {
	pgID, err := sharedhttp.ParseUUID(userID)
	if err != nil {
		sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "invalid user identity")
		return
	}

	if err := h.service.Cancel(r.Context(), pgID); err != nil {
		if errors.Is(err, emailchange.ErrUserNotFound) {
			sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "user not found")
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// Confirm handles POST /auth/email-change/confirm.
func (h *EmailChangeHandler) Confirm(w http.ResponseWriter, r *http.Request) {
	var req confirmEmailChangeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sharedhttp.WriteValidationError(w, map[string]string{"body": "invalid JSON body"})
		return
	}

	token := strings.TrimSpace(req.Token)
	if token == "" {
		sharedhttp.WriteValidationError(w, map[string]string{"token": "token is required"})
		return
	}

	res, err := h.service.Confirm(r.Context(), token)
	if err == nil {
		sharedhttp.WriteJSON(w, http.StatusOK, confirmEmailChangeResponse{
			Email:         res.Email,
			EmailVerified: res.EmailVerified,
		})
		return
	}

	switch {
	case errors.Is(err, emailchange.ErrTokenInvalid):
		sharedhttp.WriteError(w, http.StatusBadRequest, "USER_EMAIL_CHANGE_TOKEN_INVALID", "Email change token is invalid")
	case errors.Is(err, emailchange.ErrTokenReused):
		sharedhttp.WriteError(w, http.StatusConflict, "USER_EMAIL_CHANGE_TOKEN_REUSED", "Email change token has already been used")
	case errors.Is(err, emailchange.ErrEmailTaken):
		sharedhttp.WriteError(w, http.StatusConflict, "USER_EMAIL_TAKEN", "Email already registered")
	case errors.Is(err, emailchange.ErrTokenExpired):
		sharedhttp.WriteError(w, http.StatusGone, "USER_EMAIL_CHANGE_TOKEN_EXPIRED", "Email change token has expired")
	default:
		sharedhttp.WriteInternal(w, r, err, h.logger)
	}
}
