package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/thalesraymond/galaxify-monorepo/apps/daily-service/internal/daily"
	sharedhttptest "github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp/test"
)

func TestGetConsistency(t *testing.T) {
	userID := uuid.New()
	dailyID := uuid.New()
	rate := 0.75

	tests := []struct {
		name           string
		target         string
		setupManager   func(m *mockDailyManager)
		wantStatus     int
		wantErrorCode  string
		wantFieldError map[string]string
		assertBody     func(t *testing.T, resp consistencySummaryResponse)
	}{
		{
			name:   "defaults window to 30d and tz to UTC",
			target: "/dailies/consistency",
			setupManager: func(m *mockDailyManager) {
				m.consistency = func(_ context.Context, uid uuid.UUID, query daily.ConsistencyQuery) (daily.ConsistencySummary, error) {
					if uid != userID {
						t.Errorf("userID = %v, want %v", uid, userID)
					}
					if query.Window != daily.ConsistencyWindow30d || query.TimeZone != "UTC" {
						t.Errorf("query = %+v, want 30d/UTC", query)
					}
					return daily.ConsistencySummary{
						Window:            daily.ConsistencyWindow30d,
						TimeZone:          "UTC",
						CompletedCount:    3,
						MissedCount:       1,
						SkippedCount:      2,
						ConsistencyRate:   &rate,
						DailySeries:       []daily.ConsistencyDayPoint{{Date: "2026-03-10", CompletedCount: 3, MissedCount: 1, SkippedCount: 2}},
						PerDaily:          []daily.PerDailyConsistency{{DailyID: dailyID, Title: "Scan hull", CompletedCount: 3, MissedCount: 1, SkippedCount: 2, ConsistencyRate: &rate}},
						PerDailyTruncated: false,
					}, nil
				}
			},
			wantStatus: http.StatusOK,
			assertBody: func(t *testing.T, resp consistencySummaryResponse) {
				if resp.Window != "30d" || resp.TimeZone != "UTC" {
					t.Errorf("window/tz = (%q, %q), want (30d, UTC)", resp.Window, resp.TimeZone)
				}
				if resp.ConsistencyRate == nil || *resp.ConsistencyRate != 0.75 {
					t.Errorf("consistency_rate = %v, want 0.75", resp.ConsistencyRate)
				}
				if len(resp.PerDaily) != 1 || resp.PerDaily[0].DailyID != dailyID.String() {
					t.Errorf("per_daily = %+v, want 1 item for %v", resp.PerDaily, dailyID)
				}
			},
		},
		{
			name:   "accepts 7d window and explicit IANA tz with null consistency rate",
			target: "/dailies/consistency?window=7d&tz=America/New_York",
			setupManager: func(m *mockDailyManager) {
				m.consistency = func(_ context.Context, _ uuid.UUID, query daily.ConsistencyQuery) (daily.ConsistencySummary, error) {
					if query.Window != daily.ConsistencyWindow7d || query.TimeZone != "America/New_York" {
						t.Errorf("query = %+v, want 7d/America/New_York", query)
					}
					return daily.ConsistencySummary{
						Window:          daily.ConsistencyWindow7d,
						TimeZone:        "America/New_York",
						SkippedCount:    4,
						ConsistencyRate: nil,
						DailySeries:     []daily.ConsistencyDayPoint{{Date: "2026-03-10", SkippedCount: 4}},
						PerDaily:        []daily.PerDailyConsistency{},
					}, nil
				}
			},
			wantStatus: http.StatusOK,
			assertBody: func(t *testing.T, resp consistencySummaryResponse) {
				if resp.ConsistencyRate != nil {
					t.Errorf("consistency_rate = %v, want nil", *resp.ConsistencyRate)
				}
				if resp.PerDaily == nil {
					t.Error("per_daily = nil, want empty slice")
				}
			},
		},
		{
			name:           "rejects invalid window",
			target:         "/dailies/consistency?window=14d",
			wantStatus:     http.StatusUnprocessableEntity,
			wantErrorCode:  "VALIDATION_FAILED",
			wantFieldError: map[string]string{"window": "must be one of: 7d, 30d"},
		},
		{
			name:           "rejects Local and invalid timezone",
			target:         "/dailies/consistency?tz=Local",
			wantStatus:     http.StatusUnprocessableEntity,
			wantErrorCode:  "VALIDATION_FAILED",
			wantFieldError: map[string]string{"tz": "must be a valid IANA time zone"},
		},
		{
			name:   "returns 503 DAILY_PLAYER_NOT_READY when unprovisioned",
			target: "/dailies/consistency",
			setupManager: func(m *mockDailyManager) {
				m.consistency = func(context.Context, uuid.UUID, daily.ConsistencyQuery) (daily.ConsistencySummary, error) {
					return daily.ConsistencySummary{}, daily.ErrPlayerNotReady
				}
			},
			wantStatus:    http.StatusServiceUnavailable,
			wantErrorCode: dailyPlayerNotReadyCode,
		},
		{
			name:   "returns 500 on internal error",
			target: "/dailies/consistency",
			setupManager: func(m *mockDailyManager) {
				m.consistency = func(context.Context, uuid.UUID, daily.ConsistencyQuery) (daily.ConsistencySummary, error) {
					return daily.ConsistencySummary{}, errors.New("boom")
				}
			},
			wantStatus:    http.StatusInternalServerError,
			wantErrorCode: "INTERNAL_ERROR",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mgr := &mockDailyManager{}
			if tc.setupManager != nil {
				tc.setupManager(mgr)
			}
			router, signer := newTestDailyRouter(t, mgr)
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			req.Header.Set("Authorization", "Bearer "+signer.Token(userID.String()))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			sharedhttptest.WantStatus(t, rec, tc.wantStatus)
			if len(tc.wantFieldError) > 0 {
				for field, msg := range tc.wantFieldError {
					sharedhttptest.WantFieldError(t, rec, field, msg)
				}
			} else if tc.wantErrorCode != "" {
				sharedhttptest.WantErrorCode(t, rec, tc.wantErrorCode)
			}
			if tc.assertBody != nil {
				var resp consistencySummaryResponse
				sharedhttptest.DecodeBody(t, rec, &resp)
				tc.assertBody(t, resp)
			}
		})
	}
}

func TestListDailyHistory_BoundedFilters(t *testing.T) {
	userID := uuid.New()
	dailyID := uuid.New()
	from := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name           string
		target         string
		setupManager   func(m *mockDailyManager)
		wantStatus     int
		wantErrorCode  string
		wantFieldError map[string]string
	}{
		{
			name:   "passes status, from, to, daily_id to manager",
			target: "/dailies/history?status=SKIPPED&from=2026-03-01T00:00:00Z&to=2026-03-10T00:00:00Z&daily_id=" + dailyID.String(),
			setupManager: func(m *mockDailyManager) {
				m.listHistory = func(_ context.Context, uid uuid.UUID, query daily.HistoryQuery) (daily.HistoryPage, error) {
					if uid != userID {
						t.Errorf("userID = %v, want %v", uid, userID)
					}
					if query.Status == nil || *query.Status != daily.StatusSkipped {
						t.Errorf("status = %v, want SKIPPED", query.Status)
					}
					if query.From == nil || !query.From.Equal(from) {
						t.Errorf("from = %v, want %v", query.From, from)
					}
					if query.To == nil || !query.To.Equal(to) {
						t.Errorf("to = %v, want %v", query.To, to)
					}
					if query.DailyID == nil || *query.DailyID != dailyID {
						t.Errorf("daily_id = %v, want %v", query.DailyID, dailyID)
					}
					return daily.HistoryPage{Items: []daily.DailyHistory{}}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name:           "rejects invalid from timestamp",
			target:         "/dailies/history?from=not-a-timestamp",
			wantStatus:     http.StatusUnprocessableEntity,
			wantErrorCode:  "VALIDATION_FAILED",
			wantFieldError: map[string]string{"from": "must be a valid RFC3339 timestamp"},
		},
		{
			name:           "rejects invalid to timestamp",
			target:         "/dailies/history?to=2026-03-10",
			wantStatus:     http.StatusUnprocessableEntity,
			wantErrorCode:  "VALIDATION_FAILED",
			wantFieldError: map[string]string{"to": "must be a valid RFC3339 timestamp"},
		},
		{
			name:          "rejects both invalid from and to deterministically",
			target:        "/dailies/history?from=bad-from&to=bad-to",
			wantStatus:    http.StatusUnprocessableEntity,
			wantErrorCode: "VALIDATION_FAILED",
			wantFieldError: map[string]string{
				"from": "must be a valid RFC3339 timestamp",
				"to":   "must be a valid RFC3339 timestamp",
			},
		},
		{
			name:           "rejects from equal to to",
			target:         "/dailies/history?from=2026-03-10T00:00:00Z&to=2026-03-10T00:00:00Z",
			wantStatus:     http.StatusUnprocessableEntity,
			wantErrorCode:  "VALIDATION_FAILED",
			wantFieldError: map[string]string{"to": "must be after from"},
		},
		{
			name:           "rejects from after to",
			target:         "/dailies/history?from=2026-03-11T00:00:00Z&to=2026-03-10T00:00:00Z",
			wantStatus:     http.StatusUnprocessableEntity,
			wantErrorCode:  "VALIDATION_FAILED",
			wantFieldError: map[string]string{"to": "must be after from"},
		},
		{
			name:           "rejects invalid daily_id UUID",
			target:         "/dailies/history?daily_id=not-a-uuid",
			wantStatus:     http.StatusUnprocessableEntity,
			wantErrorCode:  "VALIDATION_FAILED",
			wantFieldError: map[string]string{"daily_id": "invalid UUID"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mgr := &mockDailyManager{}
			if tc.setupManager != nil {
				tc.setupManager(mgr)
			}
			router, signer := newTestDailyRouter(t, mgr)
			req := httptest.NewRequest(http.MethodGet, tc.target, nil)
			req.Header.Set("Authorization", "Bearer "+signer.Token(userID.String()))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			sharedhttptest.WantStatus(t, rec, tc.wantStatus)
			if len(tc.wantFieldError) > 0 {
				var env struct {
					Error struct {
						Code    string `json:"code"`
						Details struct {
							FieldErrors map[string]string `json:"field_errors"`
						} `json:"details"`
					} `json:"error"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
					t.Fatalf("decode validation error: %v", err)
				}
				if env.Error.Code != "VALIDATION_FAILED" {
					t.Errorf("error.code = %q, want VALIDATION_FAILED", env.Error.Code)
				}
				for field, msg := range tc.wantFieldError {
					if got := env.Error.Details.FieldErrors[field]; got != msg {
						t.Errorf("field_errors[%q] = %q, want %q", field, got, msg)
					}
				}
			} else if tc.wantErrorCode != "" {
				sharedhttptest.WantErrorCode(t, rec, tc.wantErrorCode)
			}
		})
	}
}
