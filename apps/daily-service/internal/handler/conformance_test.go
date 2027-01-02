package handler

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/thalesraymond/galaxify-monorepo/apps/daily-service/internal/daily"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
	"github.com/thalesraymond/galaxify-monorepo/pkg/httpcontract"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

func newDailyConformance(t *testing.T, manager dailyManager, safeOrbit safeOrbitManager) (*http.ServeMux, http.Handler, *testTokenSigner) {
	t.Helper()
	signer := newTestTokenSigner()
	authHandshake := sharedhttp.NewAuthHandshake(auth.NewStaticJWKSCache(signer.kid, signer.priv.Public()))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	mux := http.NewServeMux()
	NewHealthHandler("daily-service").RegisterHealthRoutes(mux)
	telemetry.RegisterMetricsRoute(mux)
	NewDailyHandler(manager, authHandshake, logger).RegisterDailyRoutes(mux)
	NewSafeOrbitHandler(safeOrbit, authHandshake, logger).RegisterSafeOrbitRoutes(mux)
	return mux, sharedhttp.RequestIDMiddleware(mux), signer
}

func TestOpenAPIConformance(t *testing.T) {
	doc := httpcontract.LoadSpec(t, "daily")
	registered := []httpcontract.Operation{
		{Method: http.MethodGet, Path: "/health"},
		{Method: http.MethodPost, Path: "/dailies"},
		{Method: http.MethodGet, Path: "/dailies"},
		{Method: http.MethodGet, Path: "/dailies/history"},
		{Method: http.MethodGet, Path: "/dailies/streaks"},
		{Method: http.MethodGet, Path: "/dailies/consistency"},
		{Method: http.MethodGet, Path: "/dailies/difficulties"},
		{Method: http.MethodGet, Path: "/dailies/{id}"},
		{Method: http.MethodPatch, Path: "/dailies/{id}"},
		{Method: http.MethodDelete, Path: "/dailies/{id}"},
		{Method: http.MethodPost, Path: "/dailies/{id}/complete"},
		{Method: http.MethodGet, Path: "/safe-orbit"},
		{Method: http.MethodPost, Path: "/safe-orbit"},
		{Method: http.MethodPost, Path: "/safe-orbit/exit"},
	}

	mux, _, _ := newDailyConformance(t, &mockDailyManager{}, &mockSafeOrbitManager{})
	httpcontract.AssertRoutePatterns(t, mux, registered)
	httpcontract.AssertRouteCoverage(t, doc, registered)

	userID := uuid.New()
	dailyID := uuid.New()
	dueDate := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	createdAt := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	item := daily.Daily{
		ID: dailyID, UserID: userID, Title: "Explore Mars", Description: "scan surface",
		Difficulty: daily.DifficultyMedium, DueDate: dueDate, TimeZone: "UTC", Status: daily.StatusPending,
		CreatedAt: createdAt, UpdatedAt: createdAt,
	}
	historyID := uuid.New()
	completedAt := dueDate.Add(time.Hour)
	history := daily.DailyHistory{
		ID: historyID, DailyID: dailyID, UserID: userID, Title: "Explore Mars",
		Description: "scan surface", Difficulty: daily.DifficultyMedium, DueDate: dueDate, TimeZone: "UTC",
		Status: daily.StatusCompleted, CompletedAt: &completedAt, ArchivedAt: completedAt.Add(time.Second),
	}

	safeOrbitID := uuid.New()
	safeOrbitStarts := dueDate
	safeOrbitEnds := dueDate.Add(24 * time.Hour)
	safeOrbitActive := daily.SafeOrbitState{
		Active: true,
		Interval: &daily.SafeOrbitInterval{
			ID:       safeOrbitID,
			UserID:   userID,
			StartsAt: safeOrbitStarts,
			EndsAt:   &safeOrbitEnds,
		},
	}
	safeOrbitExited := daily.SafeOrbitState{
		Active: false,
		Interval: &daily.SafeOrbitInterval{
			ID:       safeOrbitID,
			UserID:   userID,
			StartsAt: safeOrbitStarts,
			EndsAt:   &safeOrbitEnds,
		},
	}
	skippedHistory := daily.DailyHistory{
		ID: uuid.New(), DailyID: dailyID, UserID: userID, Title: "Explore Mars",
		Description: "scan surface", Difficulty: daily.DifficultyMedium, DueDate: dueDate, TimeZone: "UTC",
		Status: daily.StatusSkipped, ArchivedAt: completedAt.Add(time.Second),
	}

	createBody := `{"title":"Explore Mars","description":"scan surface","difficulty":"MEDIUM","due_date":"2026-09-15T10:00:00Z","time_zone":"UTC"}`
	createLocalDeadlineBody := `{"title":"Explore Mars","description":"scan surface","difficulty":"MEDIUM","due_local_date":"2026-09-15","due_local_time":"09:00","time_zone":"America/New_York"}`

	tests := []struct {
		name               string
		method             string
		target             string
		body               string
		noAuth             bool
		configure          func(*mockDailyManager)
		configureSafeOrbit func(*mockSafeOrbitManager)
		wantStatus         int
		responseOnly       bool
	}{
		{name: "health", method: http.MethodGet, target: "/health", noAuth: true, wantStatus: http.StatusOK},
		{
			name: "create daily", method: http.MethodPost, target: "/dailies", body: createBody,
			configure: func(m *mockDailyManager) {
				m.create = func(context.Context, daily.CreateInput) (daily.Daily, error) { return item, nil }
			},
			wantStatus: http.StatusCreated,
		},
		{
			name: "create daily from local deadline", method: http.MethodPost, target: "/dailies", body: createLocalDeadlineBody,
			configure: func(m *mockDailyManager) {
				m.create = func(context.Context, daily.CreateInput) (daily.Daily, error) { return item, nil }
			},
			wantStatus: http.StatusCreated,
		},
		{
			name: "create daily at the title limit", method: http.MethodPost, target: "/dailies",
			body: `{"title":"` + strings.Repeat("a", daily.MaxTitleLength) + `","difficulty":"MEDIUM","due_date":"2026-09-15T10:00:00Z","time_zone":"UTC"}`,
			configure: func(m *mockDailyManager) {
				m.create = func(context.Context, daily.CreateInput) (daily.Daily, error) { return item, nil }
			},
			wantStatus: http.StatusCreated,
		},
		{
			name: "create daily title over the limit", method: http.MethodPost, target: "/dailies",
			body:         `{"title":"` + strings.Repeat("a", daily.MaxTitleLength+1) + `","difficulty":"MEDIUM","due_date":"2026-09-15T10:00:00Z","time_zone":"UTC"}`,
			wantStatus:   http.StatusUnprocessableEntity,
			responseOnly: true,
		},
		{
			name: "create daily validation error", method: http.MethodPost, target: "/dailies",
			body:         `{"difficulty":"EXTREME","due_date":"2026-09-15T10:00:00Z","time_zone":"UTC"}`,
			wantStatus:   http.StatusUnprocessableEntity,
			responseOnly: true,
		},
		{
			name: "create daily internal error", method: http.MethodPost, target: "/dailies", body: createBody,
			configure: func(m *mockDailyManager) {
				m.create = func(context.Context, daily.CreateInput) (daily.Daily, error) {
					return daily.Daily{}, errors.New("db down")
				}
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "list dailies", method: http.MethodGet, target: "/dailies?status=PENDING",
			configure: func(m *mockDailyManager) {
				m.list = func(context.Context, uuid.UUID, daily.ListFilter) ([]daily.Daily, error) {
					return []daily.Daily{item}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "list dailies with instant range", method: http.MethodGet,
			target: "/dailies?from=2026-09-15T00:00:00Z&to=2026-09-16T00:00:00Z",
			configure: func(m *mockDailyManager) {
				m.list = func(context.Context, uuid.UUID, daily.ListFilter) ([]daily.Daily, error) {
					return []daily.Daily{item}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "list dailies with legacy date", method: http.MethodGet, target: "/dailies?date=2026-09-15",
			configure: func(m *mockDailyManager) {
				m.list = func(context.Context, uuid.UUID, daily.ListFilter) ([]daily.Daily, error) {
					return []daily.Daily{item}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "list dailies invalid status", method: http.MethodGet, target: "/dailies?status=NOPE",
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "list dailies internal error", method: http.MethodGet, target: "/dailies",
			configure: func(m *mockDailyManager) {
				m.list = func(context.Context, uuid.UUID, daily.ListFilter) ([]daily.Daily, error) {
					return nil, errors.New("db down")
				}
			},
			wantStatus: http.StatusInternalServerError,
		},
		{name: "list dailies missing auth", method: http.MethodGet, target: "/dailies", noAuth: true, wantStatus: http.StatusUnauthorized},
		{
			name: "history page", method: http.MethodGet, target: "/dailies/history?limit=5",
			configure: func(m *mockDailyManager) {
				m.listHistory = func(_ context.Context, _ uuid.UUID, query daily.HistoryQuery) (daily.HistoryPage, error) {
					if query.Limit != 5 {
						return daily.HistoryPage{}, errors.New("unexpected limit")
					}
					return daily.HistoryPage{Items: []daily.DailyHistory{history}, NextCursor: "next-token"}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "history final page", method: http.MethodGet, target: "/dailies/history",
			configure: func(m *mockDailyManager) {
				m.listHistory = func(_ context.Context, _ uuid.UUID, query daily.HistoryQuery) (daily.HistoryPage, error) {
					return daily.HistoryPage{Items: []daily.DailyHistory{}}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "history invalid cursor", method: http.MethodGet, target: "/dailies/history?cursor=tampered",
			configure: func(m *mockDailyManager) {
				m.listHistory = func(context.Context, uuid.UUID, daily.HistoryQuery) (daily.HistoryPage, error) {
					return daily.HistoryPage{}, daily.ErrInvalidHistoryCursor
				}
			},
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "history internal error", method: http.MethodGet, target: "/dailies/history",
			configure: func(m *mockDailyManager) {
				m.listHistory = func(context.Context, uuid.UUID, daily.HistoryQuery) (daily.HistoryPage, error) {
					return daily.HistoryPage{}, errors.New("db down")
				}
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "streaks page", method: http.MethodGet, target: "/dailies/streaks?limit=5&include_deleted=true",
			configure: func(m *mockDailyManager) {
				m.listStreaks = func(_ context.Context, _ uuid.UUID, query daily.StreaksQuery) (daily.StreaksPage, error) {
					if query.Limit != 5 || !query.IncludeDeleted {
						return daily.StreaksPage{}, errors.New("unexpected query")
					}
					return daily.StreaksPage{
						Items: []daily.DailyStreak{{
							DailyID:        dailyID,
							Title:          "Explore Mars",
							IsDeleted:      false,
							CurrentStreak:  3,
							BestStreak:     5,
							FrozenByPause:  true,
							LastResolvedAt: &completedAt,
						}},
						NextCursor: "next-streak-token",
					}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "streaks final page active only", method: http.MethodGet, target: "/dailies/streaks?include_deleted=false",
			configure: func(m *mockDailyManager) {
				m.listStreaks = func(_ context.Context, _ uuid.UUID, query daily.StreaksQuery) (daily.StreaksPage, error) {
					if query.IncludeDeleted {
						return daily.StreaksPage{}, errors.New("expected include_deleted=false")
					}
					return daily.StreaksPage{Items: []daily.DailyStreak{}}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "streaks invalid cursor", method: http.MethodGet, target: "/dailies/streaks?cursor=tampered",
			configure: func(m *mockDailyManager) {
				m.listStreaks = func(context.Context, uuid.UUID, daily.StreaksQuery) (daily.StreaksPage, error) {
					return daily.StreaksPage{}, daily.ErrInvalidStreakCursor
				}
			},
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "streaks invalid include_deleted", method: http.MethodGet, target: "/dailies/streaks?include_deleted=nope",
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "streaks player not ready", method: http.MethodGet, target: "/dailies/streaks",
			configure: func(m *mockDailyManager) {
				m.listStreaks = func(context.Context, uuid.UUID, daily.StreaksQuery) (daily.StreaksPage, error) {
					return daily.StreaksPage{}, daily.ErrPlayerNotReady
				}
			},
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "streaks internal error", method: http.MethodGet, target: "/dailies/streaks",
			configure: func(m *mockDailyManager) {
				m.listStreaks = func(context.Context, uuid.UUID, daily.StreaksQuery) (daily.StreaksPage, error) {
					return daily.StreaksPage{}, errors.New("db down")
				}
			},
			wantStatus: http.StatusInternalServerError,
		},
		{name: "streaks missing auth", method: http.MethodGet, target: "/dailies/streaks", noAuth: true, wantStatus: http.StatusUnauthorized},
		{
			name: "difficulties", method: http.MethodGet, target: "/dailies/difficulties",
			configure: func(m *mockDailyManager) {
				m.difficulties = func(context.Context) ([]daily.DifficultyMetadata, error) {
					return []daily.DifficultyMetadata{
						{Difficulty: daily.DifficultyEasy, RewardMaterials: 10, DamageAmount: 5},
						{Difficulty: daily.DifficultyMedium, RewardMaterials: 20, DamageAmount: 10},
						{Difficulty: daily.DifficultyHard, RewardMaterials: 30, DamageAmount: 20},
					}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "difficulties internal error", method: http.MethodGet, target: "/dailies/difficulties",
			configure: func(m *mockDailyManager) {
				m.difficulties = func(context.Context) ([]daily.DifficultyMetadata, error) {
					return nil, errors.New("db down")
				}
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "get daily", method: http.MethodGet, target: "/dailies/" + dailyID.String(),
			configure: func(m *mockDailyManager) {
				m.get = func(context.Context, uuid.UUID, uuid.UUID) (daily.Daily, error) { return item, nil }
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "get daily not found", method: http.MethodGet, target: "/dailies/" + dailyID.String(),
			configure: func(m *mockDailyManager) {
				m.get = func(context.Context, uuid.UUID, uuid.UUID) (daily.Daily, error) {
					return daily.Daily{}, daily.ErrDailyNotFound
				}
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name: "get daily invalid id", method: http.MethodGet, target: "/dailies/not-a-uuid",
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "get daily internal error", method: http.MethodGet, target: "/dailies/" + dailyID.String(),
			configure: func(m *mockDailyManager) {
				m.get = func(context.Context, uuid.UUID, uuid.UUID) (daily.Daily, error) {
					return daily.Daily{}, errors.New("db down")
				}
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "update daily", method: http.MethodPatch, target: "/dailies/" + dailyID.String(),
			body: `{"title":"Colonize Mars"}`,
			configure: func(m *mockDailyManager) {
				m.update = func(context.Context, uuid.UUID, uuid.UUID, daily.UpdateInput) (daily.Daily, error) { return item, nil }
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "update completed daily", method: http.MethodPatch, target: "/dailies/" + dailyID.String(),
			body: `{"title":"Colonize Mars"}`,
			configure: func(m *mockDailyManager) {
				m.update = func(context.Context, uuid.UUID, uuid.UUID, daily.UpdateInput) (daily.Daily, error) {
					completed := item
					completed.Status = daily.StatusCompleted
					return completed, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "update daily invalid difficulty", method: http.MethodPatch, target: "/dailies/" + dailyID.String(),
			body:       `{"difficulty":"EXTREME"}`,
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "update daily not found", method: http.MethodPatch, target: "/dailies/" + dailyID.String(),
			body: `{"title":"Colonize Mars"}`,
			configure: func(m *mockDailyManager) {
				m.update = func(context.Context, uuid.UUID, uuid.UUID, daily.UpdateInput) (daily.Daily, error) {
					return daily.Daily{}, daily.ErrDailyNotFound
				}
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name: "delete daily", method: http.MethodDelete, target: "/dailies/" + dailyID.String(),
			configure: func(m *mockDailyManager) {
				m.delete = func(context.Context, uuid.UUID, uuid.UUID) error { return nil }
			},
			wantStatus: http.StatusNoContent,
		},
		{
			name: "delete completed daily", method: http.MethodDelete, target: "/dailies/" + dailyID.String(),
			configure: func(m *mockDailyManager) {
				m.delete = func(context.Context, uuid.UUID, uuid.UUID) error { return nil }
			},
			wantStatus: http.StatusNoContent,
		},
		{
			name: "delete daily not found", method: http.MethodDelete, target: "/dailies/" + dailyID.String(),
			configure: func(m *mockDailyManager) {
				m.delete = func(context.Context, uuid.UUID, uuid.UUID) error { return daily.ErrDailyNotFound }
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name: "complete daily", method: http.MethodPost, target: "/dailies/" + dailyID.String() + "/complete",
			configure: func(m *mockDailyManager) {
				m.complete = func(context.Context, uuid.UUID, uuid.UUID) (daily.Completion, error) {
					return daily.Completion{Daily: item, AwardedMaterials: 20}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "complete daily not ready", method: http.MethodPost, target: "/dailies/" + dailyID.String() + "/complete",
			configure: func(m *mockDailyManager) {
				m.complete = func(context.Context, uuid.UUID, uuid.UUID) (daily.Completion, error) {
					return daily.Completion{}, daily.ErrPlayerNotReady
				}
			},
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "complete daily conflict", method: http.MethodPost, target: "/dailies/" + dailyID.String() + "/complete",
			configure: func(m *mockDailyManager) {
				m.complete = func(context.Context, uuid.UUID, uuid.UUID) (daily.Completion, error) {
					return daily.Completion{}, daily.ErrDailyAlreadyCompleted
				}
			},
			wantStatus: http.StatusConflict,
		},
		{
			name: "complete daily not found", method: http.MethodPost, target: "/dailies/" + dailyID.String() + "/complete",
			configure: func(m *mockDailyManager) {
				m.complete = func(context.Context, uuid.UUID, uuid.UUID) (daily.Completion, error) {
					return daily.Completion{}, daily.ErrDailyNotFound
				}
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name: "complete daily internal error", method: http.MethodPost, target: "/dailies/" + dailyID.String() + "/complete",
			configure: func(m *mockDailyManager) {
				m.complete = func(context.Context, uuid.UUID, uuid.UUID) (daily.Completion, error) {
					return daily.Completion{}, errors.New("db down")
				}
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "history filtered by skipped status", method: http.MethodGet, target: "/dailies/history?status=SKIPPED",
			configure: func(m *mockDailyManager) {
				m.listHistory = func(_ context.Context, _ uuid.UUID, query daily.HistoryQuery) (daily.HistoryPage, error) {
					if query.Status == nil || *query.Status != daily.StatusSkipped {
						return daily.HistoryPage{}, errors.New("unexpected status filter")
					}
					return daily.HistoryPage{Items: []daily.DailyHistory{skippedHistory}}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "history invalid status filter", method: http.MethodGet, target: "/dailies/history?status=PENDING",
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "history filtered by range and daily_id", method: http.MethodGet,
			target: "/dailies/history?status=COMPLETED&from=2026-09-01T00:00:00Z&to=2026-09-30T00:00:00Z&daily_id=" + dailyID.String(),
			configure: func(m *mockDailyManager) {
				m.listHistory = func(_ context.Context, _ uuid.UUID, query daily.HistoryQuery) (daily.HistoryPage, error) {
					if query.From == nil || query.To == nil || query.DailyID == nil || *query.DailyID != dailyID {
						return daily.HistoryPage{}, errors.New("unexpected filter params")
					}
					return daily.HistoryPage{Items: []daily.DailyHistory{history}}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "history invalid date range", method: http.MethodGet,
			target:     "/dailies/history?from=2026-09-30T00:00:00Z&to=2026-09-01T00:00:00Z",
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "history invalid daily_id", method: http.MethodGet,
			target:     "/dailies/history?daily_id=not-a-uuid",
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "consistency summary 7d", method: http.MethodGet,
			target: "/dailies/consistency?window=7d&tz=America/New_York",
			configure: func(m *mockDailyManager) {
				rate := 0.8
				m.consistency = func(_ context.Context, _ uuid.UUID, query daily.ConsistencyQuery) (daily.ConsistencySummary, error) {
					if query.Window != daily.ConsistencyWindow7d || query.TimeZone != "America/New_York" {
						return daily.ConsistencySummary{}, errors.New("unexpected consistency query")
					}
					return daily.ConsistencySummary{
						Window:          daily.ConsistencyWindow7d,
						TimeZone:        "America/New_York",
						CompletedCount:  4,
						MissedCount:     1,
						SkippedCount:    1,
						ConsistencyRate: &rate,
						DailySeries: []daily.ConsistencyDayPoint{
							{Date: "2026-09-15", CompletedCount: 4, MissedCount: 1, SkippedCount: 1},
						},
						PerDaily: []daily.PerDailyConsistency{
							{
								DailyID:         dailyID,
								Title:           "Explore Mars",
								IsDeleted:       false,
								CompletedCount:  4,
								MissedCount:     1,
								SkippedCount:    1,
								ConsistencyRate: &rate,
							},
						},
						PerDailyTruncated: false,
					}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "consistency summary zero denominator", method: http.MethodGet,
			target: "/dailies/consistency",
			configure: func(m *mockDailyManager) {
				m.consistency = func(_ context.Context, _ uuid.UUID, query daily.ConsistencyQuery) (daily.ConsistencySummary, error) {
					return daily.ConsistencySummary{
						Window:            daily.ConsistencyWindow30d,
						TimeZone:          "UTC",
						SkippedCount:      2,
						ConsistencyRate:   nil,
						DailySeries:       []daily.ConsistencyDayPoint{{Date: "2026-09-15", SkippedCount: 2}},
						PerDaily:          []daily.PerDailyConsistency{},
						PerDailyTruncated: false,
					}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "consistency invalid window", method: http.MethodGet,
			target:     "/dailies/consistency?window=90d",
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "consistency invalid tz", method: http.MethodGet,
			target:     "/dailies/consistency?tz=Local",
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "consistency player not ready", method: http.MethodGet,
			target: "/dailies/consistency",
			configure: func(m *mockDailyManager) {
				m.consistency = func(context.Context, uuid.UUID, daily.ConsistencyQuery) (daily.ConsistencySummary, error) {
					return daily.ConsistencySummary{}, daily.ErrPlayerNotReady
				}
			},
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "consistency internal error", method: http.MethodGet,
			target: "/dailies/consistency",
			configure: func(m *mockDailyManager) {
				m.consistency = func(context.Context, uuid.UUID, daily.ConsistencyQuery) (daily.ConsistencySummary, error) {
					return daily.ConsistencySummary{}, errors.New("db down")
				}
			},
			wantStatus: http.StatusInternalServerError,
		},
		{
			name: "consistency missing auth", method: http.MethodGet,
			target: "/dailies/consistency", noAuth: true, wantStatus: http.StatusUnauthorized,
		},
		{
			name: "list dailies rejects skipped status", method: http.MethodGet, target: "/dailies?status=SKIPPED",
			wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "get safe orbit inactive", method: http.MethodGet, target: "/safe-orbit",
			configureSafeOrbit: func(m *mockSafeOrbitManager) {
				m.get = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{Active: false}, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "get safe orbit active", method: http.MethodGet, target: "/safe-orbit",
			configureSafeOrbit: func(m *mockSafeOrbitManager) {
				m.get = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
					return safeOrbitActive, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "get safe orbit missing auth", method: http.MethodGet, target: "/safe-orbit",
			noAuth: true, wantStatus: http.StatusUnauthorized,
		},
		{
			name: "activate safe orbit scheduled", method: http.MethodPost, target: "/safe-orbit",
			body: `{"ends_at":"2026-09-16T10:00:00Z"}`,
			configureSafeOrbit: func(m *mockSafeOrbitManager) {
				m.activate = func(context.Context, daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
					return safeOrbitActive, nil
				}
			},
			wantStatus: http.StatusCreated,
		},
		{
			name: "activate safe orbit open ended", method: http.MethodPost, target: "/safe-orbit",
			body: `{}`,
			configureSafeOrbit: func(m *mockSafeOrbitManager) {
				m.activate = func(context.Context, daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{
						Active: true,
						Interval: &daily.SafeOrbitInterval{
							ID: safeOrbitID, UserID: userID, StartsAt: safeOrbitStarts,
						},
					}, nil
				}
			},
			wantStatus: http.StatusCreated,
		},
		{
			name: "activate safe orbit conflict", method: http.MethodPost, target: "/safe-orbit",
			body: `{}`,
			configureSafeOrbit: func(m *mockSafeOrbitManager) {
				m.activate = func(context.Context, daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{}, daily.ErrSafeOrbitAlreadyActive
				}
			},
			wantStatus: http.StatusConflict,
		},
		{
			name: "activate safe orbit invalid ends_at", method: http.MethodPost, target: "/safe-orbit",
			body: `{"ends_at":"bad"}`, wantStatus: http.StatusUnprocessableEntity, responseOnly: true,
		},
		{
			name: "activate safe orbit not ready", method: http.MethodPost, target: "/safe-orbit",
			body: `{}`,
			configureSafeOrbit: func(m *mockSafeOrbitManager) {
				m.activate = func(context.Context, daily.ActivateSafeOrbitInput) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{}, daily.ErrPlayerNotReady
				}
			},
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "exit safe orbit", method: http.MethodPost, target: "/safe-orbit/exit",
			configureSafeOrbit: func(m *mockSafeOrbitManager) {
				m.exit = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
					return safeOrbitExited, nil
				}
			},
			wantStatus: http.StatusOK,
		},
		{
			name: "exit safe orbit not active", method: http.MethodPost, target: "/safe-orbit/exit",
			configureSafeOrbit: func(m *mockSafeOrbitManager) {
				m.exit = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{}, daily.ErrSafeOrbitNotActive
				}
			},
			wantStatus: http.StatusNotFound,
		},
		{
			name: "exit safe orbit min duration", method: http.MethodPost, target: "/safe-orbit/exit",
			configureSafeOrbit: func(m *mockSafeOrbitManager) {
				m.exit = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{}, daily.ErrSafeOrbitMinDuration
				}
			},
			wantStatus: http.StatusConflict,
		},
		{
			name: "exit safe orbit not ready", method: http.MethodPost, target: "/safe-orbit/exit",
			configureSafeOrbit: func(m *mockSafeOrbitManager) {
				m.exit = func(context.Context, uuid.UUID) (daily.SafeOrbitState, error) {
					return daily.SafeOrbitState{}, daily.ErrPlayerNotReady
				}
			},
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name: "complete daily missing auth", method: http.MethodPost, target: "/dailies/" + dailyID.String() + "/complete",
			noAuth: true, wantStatus: http.StatusUnauthorized,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			manager := &mockDailyManager{}
			if tc.configure != nil {
				tc.configure(manager)
			}
			safeOrbit := &mockSafeOrbitManager{}
			if tc.configureSafeOrbit != nil {
				tc.configureSafeOrbit(safeOrbit)
			}
			_, router, signer := newDailyConformance(t, manager, safeOrbit)

			buildRequest := func() *http.Request {
				var body io.Reader
				if tc.body != "" {
					body = strings.NewReader(tc.body)
				}
				req := httptest.NewRequest(tc.method, tc.target, body)
				req.Header.Set("Content-Type", "application/json")
				if !tc.noAuth {
					req.Header.Set("Authorization", "Bearer "+signer.Token(userID.String()))
				}
				return req
			}

			httpcontract.RunExchange(t, doc, router, buildRequest, httpcontract.ExchangeOptions{
				ValidateRequest: !tc.responseOnly,
				WantStatus:      tc.wantStatus,
			})
		})
	}
}
