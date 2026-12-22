package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/account"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/session"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

// AccountService is the narrow domain surface used by MeHandler.
type AccountService interface {
	Get(ctx context.Context, userID uuid.UUID) (account.Account, error)
	UpdateUsername(ctx context.Context, userID uuid.UUID, username string) (account.Account, error)
	Delete(ctx context.Context, userID uuid.UUID, password string) error
}

// PasswordChanger atomically updates a user's password and revokes all refresh
// sessions inside the account-wide serialization boundary.
type PasswordChanger interface {
	ChangePassword(ctx context.Context, userID pgtype.UUID, currentPassword, newPassword string) error
}

// MeHandler handles auth-protected /users/me endpoints (GET, PATCH, DELETE, POST password).
type MeHandler struct {
	accounts        AccountService
	passwordChanger PasswordChanger
	authHandshake   *sharedhttp.AuthHandshake
	logger          *slog.Logger
}

// NewMeHandler creates a MeHandler.
func NewMeHandler(
	accounts AccountService,
	passwordChanger PasswordChanger,
	authHandshake *sharedhttp.AuthHandshake,
	logger *slog.Logger,
) *MeHandler {
	return &MeHandler{
		accounts:        accounts,
		passwordChanger: passwordChanger,
		authHandshake:   authHandshake,
		logger:          logger,
	}
}

// RegisterMeRoutes wires the auth-protected /users/me routes into the given mux.
func (h *MeHandler) RegisterMeRoutes(mux *http.ServeMux) {
	mux.Handle("GET /users/me", h.authHandshake.RequireAuth(h.GetMe))
	mux.Handle("PATCH /users/me", h.authHandshake.RequireAuth(h.UpdateMe))
	mux.Handle("DELETE /users/me", h.authHandshake.RequireAuth(h.DeleteMe))
	mux.Handle("POST /users/me/password", h.authHandshake.RequireAuth(h.ChangePassword))
}

// meResponse is the on-the-wire shape for GET and PATCH /users/me.
type meResponse = userResponse

// GetMe returns the authenticated user's identity fields. Spec §3.4.
func (h *MeHandler) GetMe(w http.ResponseWriter, r *http.Request, userID string) {
	id, err := uuid.Parse(userID)
	if err != nil {
		sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "invalid user identity")
		return
	}

	acc, err := h.accounts.Get(r.Context(), id)
	if err != nil {
		if errors.Is(err, account.ErrNotFound) {
			sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "user not found")
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	sharedhttp.WriteJSON(w, http.StatusOK, accountToResponse(acc))
}

type updateMeRequest struct {
	Username string `json:"username"`
}

// UpdateMe updates the authenticated user's username. Spec §3.5.
func (h *MeHandler) UpdateMe(w http.ResponseWriter, r *http.Request, userID string) {
	id, err := uuid.Parse(userID)
	if err != nil {
		sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "invalid user identity")
		return
	}

	var req updateMeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sharedhttp.WriteValidationError(w, map[string]string{"body": "invalid JSON body"})
		return
	}

	fieldErrors := validateUsername(req.Username)
	if len(fieldErrors) > 0 {
		sharedhttp.WriteValidationError(w, fieldErrors)
		return
	}

	acc, err := h.accounts.UpdateUsername(r.Context(), id, req.Username)
	if err != nil {
		switch {
		case errors.Is(err, account.ErrNotFound):
			sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "user not found")
		case errors.Is(err, account.ErrUsernameTaken):
			sharedhttp.WriteError(w, http.StatusConflict, "USER_USERNAME_TAKEN", "Username already taken")
		default:
			sharedhttp.WriteInternal(w, r, err, h.logger)
		}
		return
	}

	sharedhttp.WriteJSON(w, http.StatusOK, accountToResponse(acc))
}

type deleteMeRequest struct {
	Password string `json:"password"`
}

// DeleteMe permanently deletes the authenticated user's account. Spec §3.6.
func (h *MeHandler) DeleteMe(w http.ResponseWriter, r *http.Request, userID string) {
	id, err := uuid.Parse(userID)
	if err != nil {
		sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "invalid user identity")
		return
	}

	var req deleteMeRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sharedhttp.WriteValidationError(w, map[string]string{"body": "invalid JSON body"})
		return
	}

	if req.Password == "" {
		sharedhttp.WriteValidationError(w, map[string]string{"password": "password is required"})
		return
	}

	if err := h.accounts.Delete(r.Context(), id, req.Password); err != nil {
		if errors.Is(err, account.ErrNotFound) || errors.Is(err, account.ErrInvalidCredentials) {
			sharedhttp.WriteError(w, http.StatusUnauthorized, "USER_INVALID_CREDENTIALS", "Invalid credentials")
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

type changePasswordRequest struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// ChangePassword updates the authenticated user's password after confirming
// current_password and atomically revokes all refresh-token families. Spec §9.
func (h *MeHandler) ChangePassword(w http.ResponseWriter, r *http.Request, userID string) {
	pgID, err := sharedhttp.ParseUUID(userID)
	if err != nil {
		sharedhttp.WriteError(w, http.StatusUnauthorized, "AUTH_INVALID_TOKEN", "invalid user identity")
		return
	}

	var req changePasswordRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		sharedhttp.WriteValidationError(w, map[string]string{"body": "invalid JSON body"})
		return
	}

	fieldErrors := make(map[string]string)
	if req.CurrentPassword == "" {
		fieldErrors["current_password"] = "current_password is required"
	}
	validatePasswordField("new_password", req.NewPassword, fieldErrors)
	if len(fieldErrors) > 0 {
		sharedhttp.WriteValidationError(w, fieldErrors)
		return
	}

	if err := h.passwordChanger.ChangePassword(r.Context(), pgID, req.CurrentPassword, req.NewPassword); err != nil {
		if errors.Is(err, session.ErrInvalidCredentials) {
			sharedhttp.WriteError(w, http.StatusUnauthorized, "USER_INVALID_CREDENTIALS", "Invalid credentials")
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

// validateUsername checks the username against the Phase 1 rules: [a-zA-Z0-9_-], 3–30 chars.
func validateUsername(username string) map[string]string {
	fieldErrors := make(map[string]string)
	if username == "" {
		fieldErrors["username"] = "username is required"
	} else if !usernameRegex.MatchString(username) {
		fieldErrors["username"] = "username must be 3-30 characters and contain only letters, numbers, underscores, and hyphens"
	}
	return fieldErrors
}
