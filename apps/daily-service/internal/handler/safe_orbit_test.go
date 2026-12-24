package handler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/thalesraymond/galaxify-monorepo/apps/daily-service/internal/daily"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	sharedhttptest "github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp/test"
)

type mockSafeOrbitManager struct {
	get      func(ctx context.Context, userID uuid.UUID) (daily.SafeOrbitState, error)
	activate func(ctx context.Context, input daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error)
	exit     func(ctx context.Context, userID uuid.UUID) (daily.SafeOrbitState, error)
}

func (m *mockSafeOrbitManager) GetSafeOrbit(ctx context.Context, userID uuid.UUID) (daily.SafeOrbitState, error) {
	if m.get != nil {
		return m.get(ctx, userID)
	}
	return daily.SafeOrbitState{}, errors.New("unexpected GetSafeOrbit call")
}

func (m *mockSafeOrbitManager) ActivateSafeOrbit(ctx context.Context, input daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
	if m.activate != nil {
		return m.activate(ctx, input)
	}
	return daily.SafeOrbitState{}, errors.New("unexpected ActivateSafeOrbit call")
}

func (m *mockSafeOrbitManager) ExitSafeOrbit(ctx context.Context, userID uuid.UUID) (daily.SafeOrbitState, error) {
	if m.exit != nil {
		return m.exit(ctx, userID)
	}
	return daily.SafeOrbitState{}, errors.New("unexpected ExitSafeOrbit call")
}

func newTestSafeOrbitRouter(t *testing.T, manager safeOrbitManager) (http.Handler, *testTokenSigner) {
	t.Helper()
	signer := newTestTokenSigner()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cache := auth.NewStaticJWKSCache(signer.kid, signer.priv.Public())
	authHandshake := sharedhttp.NewAuthHandshake(cache)
	h := NewSafeOrbitHandler(manager, authHandshake, logger)
	mux := http.NewServeMux()
	h.RegisterSafeOrbitRoutes(mux)
	return sharedhttp.RequestIDMiddleware(mux), signer
}

func TestSafeOrbitEndpoints(t *testing.T) {
	userID := uuid.New()
	intervalID := uuid.New()
	startsAt := time.Date(2026, 12, 21, 10, 0, 0, 900_000_000, time.UTC)
	endsAt := time.Date(2026, 12, 21, 12, 0, 0, 500_000_000, time.UTC)
	activeOpen := daily.SafeOrbitState{
		Active: true,
		Interval: &daily.SafeOrbitInterval{
			ID:       intervalID,
			UserID:   userID,
			StartsAt: startsAt,
		},
	}
	activeScheduled := daily.SafeOrbitState{
		Active: true,
		Interval: &daily.SafeOrbitInterval{
			ID:       intervalID,
			UserID:   userID,
			StartsAt: startsAt,
			EndsAt:   &endsAt,
		},
	}
	exited := daily.SafeOrbitState{
		Active: false,
		Interval: &daily.SafeOrbitInterval{
			ID:       intervalID,
			UserID:   userID,
			StartsAt: startsAt,
			EndsAt:   &endsAt,
		},
	}

	tests := []struct {
		name           string
		method         string
		path           string
		body           string
		noAuth         bool
		setup          func(*mockSafeOrbitManager)
		wantStatus     int
		wantErrorCode  string
		wantFieldError map[string]string
		assertBody     func(t *testing.T, resp safeOrbitResponse)
	}{
		{
			name:          "get missing auth returns 401",
			method:        http.MethodGet,
			path:          "/safe-orbit",
			noAuth:        true,
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "AUTH_MISSING_HEADER",
		},
		{
			name:          "activate missing auth returns 401",
			method:        http.MethodPost,
			path:          "/safe-orbit",
			noAuth:        true,
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "AUTH_MISSING_HEADER",
		},
		{
			name:          "exit missing auth returns 401",
			method:        http.MethodPost,
			path:          "/safe-orbit/exit",
			noAuth:        true,
			wantStatus:    http.StatusUnauthorized,
			wantErrorCode: "AUTH_MISSING_HEADER",
		},
		{
			name:   "get inactive safe orbit",
			method: http.MethodGet,
			path:   "/safe-orbit",
			setup: func(m *mockSafeOrbitManager) {
				m.get = func(_ context.Context, gotUserID uuid.UUID) (daily.SafeOrbitState, error) {
					if gotUserID != userID {
						t.Errorf("userID = %v, want %v", gotUserID, userID)
					}
					return daily.SafeOrbitState{Active: false, Interval: nil}, nil
				}
			},
			wantStatus: http.StatusOK,
			assertBody: func(t *testing.T, resp safeOrbitResponse) {
				if resp.Active || resp.Interval != nil {
					t.Fatalf("resp = %+v, want active=false interval=null", resp)
				}
			},
		},
		{
			name:   "get active safe orbit preserves sub-second precision",
			method: http.MethodGet,
			path:   "/safe-orbit",
			setup: func(m *mockSafeOrbitManager) {
				m.get = func(_ context.Context, gotUserID uuid.UUID) (daily.SafeOrbitState, error) {
					if gotUserID != userID {
						t.Errorf("userID = %v, want %v", gotUserID, userID)
					}
					return activeScheduled, nil
				}
			},
			wantStatus: http.StatusOK,
			assertBody: func(t *testing.T, resp safeOrbitResponse) {
				if !resp.Active || resp.Interval == nil {
					t.Fatalf("resp = %+v, want active interval", resp)
				}
				if resp.Interval.StartsAt != startsAt.Format(time.RFC3339Nano) {
					t.Errorf("starts_at = %q, want %q", resp.Interval.StartsAt, startsAt.Format(time.RFC3339Nano))
				}
				if resp.Interval.ID != intervalID.String() || resp.Interval.EndsAt == nil || *resp.Interval.EndsAt != endsAt.Format(time.RFC3339Nano) {
					t.Fatalf("interval = %+v, want ends_at %q", resp.Interval, endsAt.Format(time.RFC3339Nano))
				}
			},
		},
		{
			name:   "get internal error returns 500",
			method: http.MethodGet,
			path:   "/safe-orbit",
			setup: func(m *mockSafeOrbitManager) {
				m.get = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{}, errors.New("db down")
				}
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
		{
			name:   "activate open-ended with empty body",
			method: http.MethodPost,
			path:   "/safe-orbit",
			setup: func(m *mockSafeOrbitManager) {
				m.activate = func(_ context.Context, input daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
					if input.UserID != userID {
						t.Errorf("input.UserID = %v, want %v", input.UserID, userID)
					}
					if input.EndsAt != nil {
						t.Errorf("EndsAt = %v, want nil", input.EndsAt)
					}
					return activeOpen, nil
				}
			},
			wantStatus: http.StatusCreated,
			assertBody: func(t *testing.T, resp safeOrbitResponse) {
				if !resp.Active || resp.Interval == nil || resp.Interval.EndsAt != nil {
					t.Fatalf("resp = %+v, want active open-ended interval", resp)
				}
				if resp.Interval.StartsAt != startsAt.Format(time.RFC3339Nano) {
					t.Errorf("starts_at = %q, want %q", resp.Interval.StartsAt, startsAt.Format(time.RFC3339Nano))
				}
			},
		},
		{
			name:   "activate open-ended with explicit null ends_at",
			method: http.MethodPost,
			path:   "/safe-orbit",
			body:   `{"ends_at":null}`,
			setup: func(m *mockSafeOrbitManager) {
				m.activate = func(_ context.Context, input daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
					if input.UserID != userID || input.EndsAt != nil {
						t.Errorf("input = %+v, want userID=%v ends_at=nil", input, userID)
					}
					return activeOpen, nil
				}
			},
			wantStatus: http.StatusCreated,
		},
		{
			name:   "activate scheduled accepts and round-trips fractional RFC3339",
			method: http.MethodPost,
			path:   "/safe-orbit",
			body:   `{"ends_at":"2026-12-21T12:00:00.500Z"}`,
			setup: func(m *mockSafeOrbitManager) {
				m.activate = func(_ context.Context, input daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
					if input.UserID != userID {
						t.Errorf("input.UserID = %v, want %v", input.UserID, userID)
					}
					if input.EndsAt == nil || !input.EndsAt.Equal(endsAt) {
						t.Errorf("EndsAt = %v, want %v", input.EndsAt, endsAt)
					}
					return activeScheduled, nil
				}
			},
			wantStatus: http.StatusCreated,
			assertBody: func(t *testing.T, resp safeOrbitResponse) {
				if resp.Interval == nil || resp.Interval.EndsAt == nil || *resp.Interval.EndsAt != endsAt.Format(time.RFC3339Nano) {
					t.Fatalf("interval = %+v, want ends_at %q", resp.Interval, endsAt.Format(time.RFC3339Nano))
				}
			},
		},
		{
			name:           "activate rejects unknown field end_at typo",
			method:         http.MethodPost,
			path:           "/safe-orbit",
			body:           `{"end_at":"2026-12-21T12:00:00Z"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"body": "invalid JSON body"},
		},
		{
			name:           "activate rejects unknown field starts_at retroactivity attempt",
			method:         http.MethodPost,
			path:           "/safe-orbit",
			body:           `{"starts_at":"2020-01-01T00:00:00Z"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"body": "invalid JSON body"},
		},
		{
			name:           "activate rejects trailing JSON object",
			method:         http.MethodPost,
			path:           "/safe-orbit",
			body:           `{}{}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"body": "invalid JSON body"},
		},
		{
			name:           "activate rejects trailing garbage after valid JSON",
			method:         http.MethodPost,
			path:           "/safe-orbit",
			body:           `{"ends_at":null} garbage`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"body": "invalid JSON body"},
		},
		{
			name:           "activate rejects invalid JSON body",
			method:         http.MethodPost,
			path:           "/safe-orbit",
			body:           `{invalid`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"body": "invalid JSON body"},
		},
		{
			name:           "activate rejects invalid ends_at format",
			method:         http.MethodPost,
			path:           "/safe-orbit",
			body:           `{"ends_at":"not-a-timestamp"}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"ends_at": "must be a valid RFC3339 timestamp"},
		},
		{
			name:           "activate rejects empty ends_at string",
			method:         http.MethodPost,
			path:           "/safe-orbit",
			body:           `{"ends_at":""}`,
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"ends_at": "must be a valid RFC3339 timestamp"},
		},
		{
			name:   "activate maps min duration to 422 validation error",
			method: http.MethodPost,
			path:   "/safe-orbit",
			body:   `{"ends_at":"2026-12-21T10:30:00Z"}`,
			setup: func(m *mockSafeOrbitManager) {
				wantEndsAt := time.Date(2026, 12, 21, 10, 30, 0, 0, time.UTC)
				m.activate = func(_ context.Context, input daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
					if input.UserID != userID || input.EndsAt == nil || !input.EndsAt.Equal(wantEndsAt) {
						t.Errorf("input = %+v, want userID=%v endsAt=%v", input, userID, wantEndsAt)
					}
					return daily.SafeOrbitState{}, daily.ErrSafeOrbitMinDuration
				}
			},
			wantStatus:     http.StatusUnprocessableEntity,
			wantFieldError: map[string]string{"ends_at": "must be at least 1 hour from now"},
		},
		{
			name:   "activate maps already active to 409",
			method: http.MethodPost,
			path:   "/safe-orbit",
			setup: func(m *mockSafeOrbitManager) {
				m.activate = func(_ context.Context, input daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
					if input.UserID != userID {
						t.Errorf("input.UserID = %v, want %v", input.UserID, userID)
					}
					return daily.SafeOrbitState{}, daily.ErrSafeOrbitAlreadyActive
				}
			},
			wantStatus:    http.StatusConflict,
			wantErrorCode: "SAFE_ORBIT_ALREADY_ACTIVE",
		},
		{
			name:   "activate maps player not ready to 503",
			method: http.MethodPost,
			path:   "/safe-orbit",
			setup: func(m *mockSafeOrbitManager) {
				m.activate = func(context.Context, daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{}, daily.ErrPlayerNotReady
				}
			},
			wantStatus:    http.StatusServiceUnavailable,
			wantErrorCode: "DAILY_PLAYER_NOT_READY",
		},
		{
			name:   "activate internal error returns 500",
			method: http.MethodPost,
			path:   "/safe-orbit",
			setup: func(m *mockSafeOrbitManager) {
				m.activate = func(context.Context, daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{}, errors.New("db down")
				}
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
		{
			name:   "exit succeeds",
			method: http.MethodPost,
			path:   "/safe-orbit/exit",
			setup: func(m *mockSafeOrbitManager) {
				m.exit = func(_ context.Context, gotUserID uuid.UUID) (daily.SafeOrbitState, error) {
					if gotUserID != userID {
						t.Errorf("userID = %v, want %v", gotUserID, userID)
					}
					return exited, nil
				}
			},
			wantStatus: http.StatusOK,
			assertBody: func(t *testing.T, resp safeOrbitResponse) {
				if resp.Active || resp.Interval == nil || resp.Interval.EndsAt == nil {
					t.Fatalf("resp = %+v, want exited interval", resp)
				}
				if *resp.Interval.EndsAt != endsAt.Format(time.RFC3339Nano) {
					t.Errorf("ends_at = %q, want %q", *resp.Interval.EndsAt, endsAt.Format(time.RFC3339Nano))
				}
			},
		},
		{
			name:   "exit maps not active to 404",
			method: http.MethodPost,
			path:   "/safe-orbit/exit",
			setup: func(m *mockSafeOrbitManager) {
				m.exit = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{}, daily.ErrSafeOrbitNotActive
				}
			},
			wantStatus:    http.StatusNotFound,
			wantErrorCode: "SAFE_ORBIT_NOT_ACTIVE",
		},
		{
			name:   "exit maps min duration to 409",
			method: http.MethodPost,
			path:   "/safe-orbit/exit",
			setup: func(m *mockSafeOrbitManager) {
				m.exit = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{}, daily.ErrSafeOrbitMinDuration
				}
			},
			wantStatus:    http.StatusConflict,
			wantErrorCode: "SAFE_ORBIT_MIN_DURATION",
		},
		{
			name:   "exit maps player not ready to 503",
			method: http.MethodPost,
			path:   "/safe-orbit/exit",
			setup: func(m *mockSafeOrbitManager) {
				m.exit = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{}, daily.ErrPlayerNotReady
				}
			},
			wantStatus:    http.StatusServiceUnavailable,
			wantErrorCode: "DAILY_PLAYER_NOT_READY",
		},
		{
			name:   "exit internal error returns 500",
			method: http.MethodPost,
			path:   "/safe-orbit/exit",
			setup: func(m *mockSafeOrbitManager) {
				m.exit = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{}, errors.New("db down")
				}
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mgr := &mockSafeOrbitManager{}
			if tc.setup != nil {
				tc.setup(mgr)
			}
			router, signer := newTestSafeOrbitRouter(t, mgr)
			rec := httptest.NewRecorder()
			req := sharedhttptest.NewRequest(t, tc.method, tc.path, tc.body)
			if !tc.noAuth {
				req.Header.Set("Authorization", "Bearer "+signer.Token(userID.String()))
			}

			router.ServeHTTP(rec, req)
			sharedhttptest.WantStatus(t, rec, tc.wantStatus)

			if tc.wantFieldError != nil {
				for field, msg := range tc.wantFieldError {
					sharedhttptest.WantFieldError(t, rec, field, msg)
				}
				return
			}
			if tc.wantErrorCode != "" {
				sharedhttptest.WantErrorCode(t, rec, tc.wantErrorCode)
				return
			}
			if tc.assertBody != nil {
				var resp safeOrbitResponse
				sharedhttptest.DecodeBody(t, rec, &resp)
				tc.assertBody(t, resp)
			}
		})
	}
}
