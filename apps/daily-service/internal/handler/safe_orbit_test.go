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
	startsAt := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	endsAt := startsAt.Add(2 * time.Hour)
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
		setup          func(*mockSafeOrbitManager)
		wantStatus     int
		wantErrorCode  string
		wantFieldError map[string]string
		assertBody     func(t *testing.T, resp safeOrbitResponse)
	}{
		{
			name:   "get inactive safe orbit",
			method: http.MethodGet,
			path:   "/safe-orbit",
			setup: func(m *mockSafeOrbitManager) {
				m.get = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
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
			name:   "get active safe orbit",
			method: http.MethodGet,
			path:   "/safe-orbit",
			setup: func(m *mockSafeOrbitManager) {
				m.get = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
					return activeScheduled, nil
				}
			},
			wantStatus: http.StatusOK,
			assertBody: func(t *testing.T, resp safeOrbitResponse) {
				if !resp.Active || resp.Interval == nil {
					t.Fatalf("resp = %+v, want active interval", resp)
				}
				if resp.Interval.ID != intervalID.String() || resp.Interval.EndsAt == nil || *resp.Interval.EndsAt != endsAt.Format(time.RFC3339) {
					t.Fatalf("interval = %+v", resp.Interval)
				}
			},
		},
		{
			name:   "activate open-ended with empty body",
			method: http.MethodPost,
			path:   "/safe-orbit",
			setup: func(m *mockSafeOrbitManager) {
				m.activate = func(_ context.Context, input daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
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
			},
		},
		{
			name:   "activate open-ended with explicit null ends_at",
			method: http.MethodPost,
			path:   "/safe-orbit",
			body:   `{"ends_at":null}`,
			setup: func(m *mockSafeOrbitManager) {
				m.activate = func(_ context.Context, input daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
					if input.EndsAt != nil {
						t.Errorf("EndsAt = %v, want nil", input.EndsAt)
					}
					return activeOpen, nil
				}
			},
			wantStatus: http.StatusCreated,
		},
		{
			name:   "activate scheduled accepts fractional RFC3339",
			method: http.MethodPost,
			path:   "/safe-orbit",
			body:   `{"ends_at":"2026-12-21T12:00:00.500Z"}`,
			setup: func(m *mockSafeOrbitManager) {
				m.activate = func(_ context.Context, input daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
					if input.EndsAt == nil || input.EndsAt.Nanosecond() != 500_000_000 {
						t.Errorf("EndsAt = %v, want .500Z", input.EndsAt)
					}
					return activeScheduled, nil
				}
			},
			wantStatus: http.StatusCreated,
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
				m.activate = func(context.Context, daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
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
				m.activate = func(context.Context, daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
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
			name:   "exit succeeds",
			method: http.MethodPost,
			path:   "/safe-orbit/exit",
			setup: func(m *mockSafeOrbitManager) {
				m.exit = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
					return exited, nil
				}
			},
			wantStatus: http.StatusOK,
			assertBody: func(t *testing.T, resp safeOrbitResponse) {
				if resp.Active || resp.Interval == nil || resp.Interval.EndsAt == nil {
					t.Fatalf("resp = %+v, want exited interval", resp)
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
			req.Header.Set("Authorization", "Bearer "+signer.Token(userID.String()))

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
