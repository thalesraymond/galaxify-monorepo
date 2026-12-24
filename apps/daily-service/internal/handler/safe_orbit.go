package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/thalesraymond/galaxify-monorepo/apps/daily-service/internal/daily"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

const (
	safeOrbitAlreadyActiveCode = "SAFE_ORBIT_ALREADY_ACTIVE"
	safeOrbitNotActiveCode     = "SAFE_ORBIT_NOT_ACTIVE"
	safeOrbitMinDurationCode   = "SAFE_ORBIT_MIN_DURATION"
)

// safeOrbitManager is the domain interface used by SafeOrbitHandler.
type safeOrbitManager interface {
	GetSafeOrbit(ctx context.Context, userID uuid.UUID) (daily.SafeOrbitState, error)
	ActivateSafeOrbit(ctx context.Context, input daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error)
	ExitSafeOrbit(ctx context.Context, userID uuid.UUID) (daily.SafeOrbitState, error)
}

// SafeOrbitHandler handles auth-protected Safe Orbit endpoints.
type SafeOrbitHandler struct {
	manager       safeOrbitManager
	authHandshake *sharedhttp.AuthHandshake
	logger        *slog.Logger
}

// NewSafeOrbitHandler creates a SafeOrbitHandler.
func NewSafeOrbitHandler(manager safeOrbitManager, authHandshake *sharedhttp.AuthHandshake, logger *slog.Logger) *SafeOrbitHandler {
	return &SafeOrbitHandler{
		manager:       manager,
		authHandshake: authHandshake,
		logger:        logger,
	}
}

// RegisterSafeOrbitRoutes wires the auth-protected /safe-orbit routes into mux.
func (h *SafeOrbitHandler) RegisterSafeOrbitRoutes(mux *http.ServeMux) {
	mux.Handle("GET /safe-orbit", h.authHandshake.RequireAuth(h.GetSafeOrbit))
	mux.Handle("POST /safe-orbit", h.authHandshake.RequireAuth(h.ActivateSafeOrbit))
	mux.Handle("POST /safe-orbit/exit", h.authHandshake.RequireAuth(h.ExitSafeOrbit))
}

type safeOrbitIntervalResponse struct {
	ID       string  `json:"id"`
	UserID   string  `json:"user_id"`
	StartsAt string  `json:"starts_at"`
	EndsAt   *string `json:"ends_at"`
}

type safeOrbitResponse struct {
	Active   bool                       `json:"active"`
	Interval *safeOrbitIntervalResponse `json:"interval"`
}

type activateSafeOrbitRequest struct {
	EndsAt *string `json:"ends_at"`
}

// GetSafeOrbit returns the authenticated Player's active Safe Orbit state.
func (h *SafeOrbitHandler) GetSafeOrbit(w http.ResponseWriter, r *http.Request, userID string) {
	userUUID, ok := parseUserID(w, userID)
	if !ok {
		return
	}

	state, err := h.manager.GetSafeOrbit(r.Context(), userUUID)
	if err != nil {
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	sharedhttp.WriteJSON(w, http.StatusOK, safeOrbitStateToResponse(state))
}

// ActivateSafeOrbit starts a Safe Orbit pause interval at the current UTC instant.
func (h *SafeOrbitHandler) ActivateSafeOrbit(w http.ResponseWriter, r *http.Request, userID string) {
	userUUID, ok := parseUserID(w, userID)
	if !ok {
		return
	}

	var req activateSafeOrbitRequest
	if r.Body != nil {
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		err := dec.Decode(&req)
		if err != nil && !errors.Is(err, io.EOF) {
			sharedhttp.WriteValidationError(w, map[string]string{"body": "invalid JSON body"})
			return
		}
		if err == nil {
			var trailing struct{}
			if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
				sharedhttp.WriteValidationError(w, map[string]string{"body": "invalid JSON body"})
				return
			}
		}
	}

	var endsAt *time.Time
	if req.EndsAt != nil {
		parsed, err := time.Parse(time.RFC3339Nano, *req.EndsAt)
		if err != nil {
			sharedhttp.WriteValidationError(w, map[string]string{"ends_at": "must be a valid RFC3339 timestamp"})
			return
		}
		endsAt = &parsed
	}

	state, err := h.manager.ActivateSafeOrbit(r.Context(), daily.ActivateSafeOrbitInput{
		UserID: userUUID,
		EndsAt: endsAt,
	})
	if err != nil {
		if errors.Is(err, daily.ErrPlayerNotReady) {
			writePlayerNotReady(w)
			return
		}
		if errors.Is(err, daily.ErrSafeOrbitMinDuration) {
			sharedhttp.WriteValidationError(w, map[string]string{"ends_at": "must be at least 1 hour from now"})
			return
		}
		if errors.Is(err, daily.ErrSafeOrbitAlreadyActive) {
			sharedhttp.WriteError(w, http.StatusConflict, safeOrbitAlreadyActiveCode, "Safe Orbit is already active")
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	sharedhttp.WriteJSON(w, http.StatusCreated, safeOrbitStateToResponse(state))
}

// ExitSafeOrbit ends the authenticated Player's active Safe Orbit interval.
func (h *SafeOrbitHandler) ExitSafeOrbit(w http.ResponseWriter, r *http.Request, userID string) {
	userUUID, ok := parseUserID(w, userID)
	if !ok {
		return
	}

	state, err := h.manager.ExitSafeOrbit(r.Context(), userUUID)
	if err != nil {
		if errors.Is(err, daily.ErrPlayerNotReady) {
			writePlayerNotReady(w)
			return
		}
		if errors.Is(err, daily.ErrSafeOrbitNotActive) {
			sharedhttp.WriteError(w, http.StatusNotFound, safeOrbitNotActiveCode, "Safe Orbit is not active")
			return
		}
		if errors.Is(err, daily.ErrSafeOrbitMinDuration) {
			sharedhttp.WriteError(w, http.StatusConflict, safeOrbitMinDurationCode, "Safe Orbit must remain active for at least 1 hour")
			return
		}
		sharedhttp.WriteInternal(w, r, err, h.logger)
		return
	}

	sharedhttp.WriteJSON(w, http.StatusOK, safeOrbitStateToResponse(state))
}

func safeOrbitStateToResponse(state daily.SafeOrbitState) safeOrbitResponse {
	resp := safeOrbitResponse{Active: state.Active}
	if state.Interval != nil {
		resp.Interval = &safeOrbitIntervalResponse{
			ID:       state.Interval.ID.String(),
			UserID:   state.Interval.UserID.String(),
			StartsAt: formatTimeNano(state.Interval.StartsAt),
			EndsAt:   formatOptionalTimeNano(state.Interval.EndsAt),
		}
	}
	return resp
}

func formatTimeNano(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func formatOptionalTimeNano(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339Nano)
	return &s
}
