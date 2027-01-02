package daily

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/daily-service/internal/database"
)

func TestDailyManager_Consistency_ValidationAndDefaults(t *testing.T) {
	userID := uuid.New()
	fixedNow := time.Date(2026, 3, 10, 16, 0, 0, 0, time.UTC)

	t.Run("rejects invalid window before hitting store", func(t *testing.T) {
		mgr := NewDailyManager(nil, nil, &mockStore{}, WithDailyManagerClock(func() time.Time { return fixedNow }))
		_, err := mgr.Consistency(context.Background(), userID, ConsistencyQuery{Window: "14d", TimeZone: "UTC"})
		if !errors.Is(err, ErrInvalidConsistencyWindow) {
			t.Fatalf("err = %v, want ErrInvalidConsistencyWindow", err)
		}
	})

	t.Run("rejects invalid or Local timezone before hitting store", func(t *testing.T) {
		mgr := NewDailyManager(nil, nil, &mockStore{}, WithDailyManagerClock(func() time.Time { return fixedNow }))
		for _, tz := range []string{"Local", "EST", "Mars/Olympus"} {
			_, err := mgr.Consistency(context.Background(), userID, ConsistencyQuery{Window: ConsistencyWindow7d, TimeZone: tz})
			if !errors.Is(err, ErrInvalidTimeZone) {
				t.Fatalf("tz=%q err = %v, want ErrInvalidTimeZone", tz, err)
			}
		}
	})

	t.Run("returns ErrPlayerNotReady when users_cache is absent", func(t *testing.T) {
		store := &mockStore{
			userCacheExists: func(context.Context, pgtype.UUID) (bool, error) { return false, nil },
		}
		mgr := NewDailyManager(nil, nil, store, WithDailyManagerClock(func() time.Time { return fixedNow }))
		_, err := mgr.Consistency(context.Background(), userID, ConsistencyQuery{})
		if !errors.Is(err, ErrPlayerNotReady) {
			t.Fatalf("err = %v, want ErrPlayerNotReady", err)
		}
	})

	t.Run("defaults window to 30d and tz to UTC with zero-denominator nil rate", func(t *testing.T) {
		var gotSeriesParams database.GetDailyConsistencySeriesParams
		var gotPerDailyParams database.GetPerDailyConsistencyParams
		store := &mockStore{
			userCacheExists: func(context.Context, pgtype.UUID) (bool, error) { return true, nil },
			getDailyConsistencySeries: func(_ context.Context, arg database.GetDailyConsistencySeriesParams) ([]database.GetDailyConsistencySeriesRow, error) {
				gotSeriesParams = arg
				return []database.GetDailyConsistencySeriesRow{
					{LocalDate: "2026-03-10", CompletedCount: 0, MissedCount: 0, SkippedCount: 2},
				}, nil
			},
			getPerDailyConsistency: func(_ context.Context, arg database.GetPerDailyConsistencyParams) ([]database.GetPerDailyConsistencyRow, error) {
				gotPerDailyParams = arg
				return []database.GetPerDailyConsistencyRow{
					{
						DailyID:      pgtype.UUID{Bytes: uuid.New(), Valid: true},
						Title:        "Paused Daily",
						IsDeleted:    false,
						SkippedCount: 2,
					},
				}, nil
			},
		}
		mgr := NewDailyManager(nil, nil, store, WithDailyManagerClock(func() time.Time { return fixedNow }))

		summary, err := mgr.Consistency(context.Background(), userID, ConsistencyQuery{})
		if err != nil {
			t.Fatalf("Consistency() error = %v", err)
		}
		if summary.Window != ConsistencyWindow30d || summary.TimeZone != "UTC" {
			t.Fatalf("window/tz = (%q, %q), want (30d, UTC)", summary.Window, summary.TimeZone)
		}
		if len(summary.DailySeries) != 30 {
			t.Fatalf("len(daily_series) = %d, want 30", len(summary.DailySeries))
		}
		if summary.DailySeries[0].Date != "2026-02-09" || summary.DailySeries[29].Date != "2026-03-10" {
			t.Fatalf("series range = [%s .. %s], want [2026-02-09 .. 2026-03-10]", summary.DailySeries[0].Date, summary.DailySeries[29].Date)
		}
		wantFrom := time.Date(2026, 2, 9, 0, 0, 0, 0, time.UTC)
		wantTo := time.Date(2026, 3, 11, 0, 0, 0, 0, time.UTC)
		if !gotSeriesParams.FromTs.Time.Equal(wantFrom) || !gotSeriesParams.ToTs.Time.Equal(wantTo) {
			t.Fatalf("series bounds = [%v, %v), want [%v, %v)", gotSeriesParams.FromTs.Time, gotSeriesParams.ToTs.Time, wantFrom, wantTo)
		}
		if gotPerDailyParams.MaxItems != MaxPerDailyConsistencyItems+1 {
			t.Fatalf("MaxItems = %d, want %d", gotPerDailyParams.MaxItems, MaxPerDailyConsistencyItems+1)
		}
		if summary.ConsistencyRate != nil {
			t.Fatalf("ConsistencyRate = %v, want nil when completed+missed == 0", *summary.ConsistencyRate)
		}
		if summary.SkippedCount != 2 || summary.CompletedCount != 0 || summary.MissedCount != 0 {
			t.Fatalf("totals = (%d,%d,%d), want (0,0,2)", summary.CompletedCount, summary.MissedCount, summary.SkippedCount)
		}
		if len(summary.PerDaily) != 1 || summary.PerDaily[0].ConsistencyRate != nil {
			t.Fatalf("per_daily = %+v, want 1 item with nil rate", summary.PerDaily)
		}
	})
}

func TestDailyManager_Consistency_DSTBoundsAndTruncation(t *testing.T) {
	userID := uuid.New()

	t.Run("spring-forward 23h day produces exact 7 contiguous dates and 167h window", func(t *testing.T) {
		// 2026-03-08 is US spring-forward day (23h) in America/New_York.
		now := time.Date(2026, 3, 10, 16, 0, 0, 0, time.UTC) // 12:00 EDT
		var gotFrom, gotTo time.Time
		store := &mockStore{
			userCacheExists: func(context.Context, pgtype.UUID) (bool, error) { return true, nil },
			getDailyConsistencySeries: func(_ context.Context, arg database.GetDailyConsistencySeriesParams) ([]database.GetDailyConsistencySeriesRow, error) {
				gotFrom = arg.FromTs.Time
				gotTo = arg.ToTs.Time
				return []database.GetDailyConsistencySeriesRow{
					{LocalDate: "2026-03-08", CompletedCount: 2, MissedCount: 1, SkippedCount: 1},
					{LocalDate: "2026-03-10", CompletedCount: 1, MissedCount: 0, SkippedCount: 0},
				}, nil
			},
			getPerDailyConsistency: func(context.Context, database.GetPerDailyConsistencyParams) ([]database.GetPerDailyConsistencyRow, error) {
				return nil, nil
			},
		}
		mgr := NewDailyManager(nil, nil, store, WithDailyManagerClock(func() time.Time { return now }))

		summary, err := mgr.Consistency(context.Background(), userID, ConsistencyQuery{
			Window:   ConsistencyWindow7d,
			TimeZone: "America/New_York",
		})
		if err != nil {
			t.Fatalf("Consistency() error = %v", err)
		}
		if gotTo.Sub(gotFrom) != 167*time.Hour {
			t.Fatalf("window duration = %v, want 167h across spring-forward", gotTo.Sub(gotFrom))
		}
		wantDates := []string{"2026-03-04", "2026-03-05", "2026-03-06", "2026-03-07", "2026-03-08", "2026-03-09", "2026-03-10"}
		if len(summary.DailySeries) != len(wantDates) {
			t.Fatalf("len(DailySeries) = %d, want %d", len(summary.DailySeries), len(wantDates))
		}
		for i, want := range wantDates {
			if summary.DailySeries[i].Date != want {
				t.Errorf("DailySeries[%d].Date = %q, want %q", i, summary.DailySeries[i].Date, want)
			}
		}
		if summary.ConsistencyRate == nil || math.Abs(*summary.ConsistencyRate-0.75) > 1e-9 {
			t.Fatalf("ConsistencyRate = %v, want 0.75", summary.ConsistencyRate)
		}
	})

	t.Run("fall-back 25h day produces exact 7 contiguous dates and 169h window", func(t *testing.T) {
		// 2026-11-01 is US fall-back day (25h) in America/New_York.
		now := time.Date(2026, 11, 3, 17, 0, 0, 0, time.UTC) // 12:00 EST
		var gotFrom, gotTo time.Time
		store := &mockStore{
			userCacheExists: func(context.Context, pgtype.UUID) (bool, error) { return true, nil },
			getDailyConsistencySeries: func(_ context.Context, arg database.GetDailyConsistencySeriesParams) ([]database.GetDailyConsistencySeriesRow, error) {
				gotFrom = arg.FromTs.Time
				gotTo = arg.ToTs.Time
				return nil, nil
			},
			getPerDailyConsistency: func(context.Context, database.GetPerDailyConsistencyParams) ([]database.GetPerDailyConsistencyRow, error) {
				return nil, nil
			},
		}
		mgr := NewDailyManager(nil, nil, store, WithDailyManagerClock(func() time.Time { return now }))

		summary, err := mgr.Consistency(context.Background(), userID, ConsistencyQuery{
			Window:   ConsistencyWindow7d,
			TimeZone: "America/New_York",
		})
		if err != nil {
			t.Fatalf("Consistency() error = %v", err)
		}
		if gotTo.Sub(gotFrom) != 169*time.Hour {
			t.Fatalf("window duration = %v, want 169h across fall-back", gotTo.Sub(gotFrom))
		}
		if len(summary.DailySeries) != 7 || summary.DailySeries[0].Date != "2026-10-28" || summary.DailySeries[6].Date != "2026-11-03" {
			t.Fatalf("DailySeries = %+v, want 2026-10-28..2026-11-03", summary.DailySeries)
		}
	})

	t.Run("caps per_daily at 50 and sets per_daily_truncated", func(t *testing.T) {
		rows := make([]database.GetPerDailyConsistencyRow, MaxPerDailyConsistencyItems+1)
		for i := range rows {
			rows[i] = database.GetPerDailyConsistencyRow{
				DailyID:        pgtype.UUID{Bytes: uuid.New(), Valid: true},
				Title:          fmt.Sprintf("Daily %02d", i+1),
				CompletedCount: 1,
			}
		}
		store := &mockStore{
			userCacheExists: func(context.Context, pgtype.UUID) (bool, error) { return true, nil },
			getDailyConsistencySeries: func(context.Context, database.GetDailyConsistencySeriesParams) ([]database.GetDailyConsistencySeriesRow, error) {
				return nil, nil
			},
			getPerDailyConsistency: func(context.Context, database.GetPerDailyConsistencyParams) ([]database.GetPerDailyConsistencyRow, error) {
				return rows, nil
			},
		}
		mgr := NewDailyManager(nil, nil, store, WithDailyManagerClock(func() time.Time {
			return time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
		}))

		summary, err := mgr.Consistency(context.Background(), userID, ConsistencyQuery{Window: ConsistencyWindow7d})
		if err != nil {
			t.Fatalf("Consistency() error = %v", err)
		}
		if !summary.PerDailyTruncated {
			t.Fatal("PerDailyTruncated = false, want true")
		}
		if len(summary.PerDaily) != MaxPerDailyConsistencyItems {
			t.Fatalf("len(PerDaily) = %d, want %d", len(summary.PerDaily), MaxPerDailyConsistencyItems)
		}
	})
}

func TestDailyManager_ListHistory_Filters(t *testing.T) {
	userID := uuid.New()
	dailyID := uuid.New()
	from := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC)

	t.Run("rejects from >= to", func(t *testing.T) {
		store := &mockStore{
			userCacheExists: func(context.Context, pgtype.UUID) (bool, error) { return true, nil },
		}
		mgr := NewDailyManager(nil, nil, store)
		_, err := mgr.ListHistory(context.Background(), userID, HistoryQuery{From: &to, To: &from})
		if !errors.Is(err, ErrInvalidDateRange) {
			t.Fatalf("err = %v, want ErrInvalidDateRange", err)
		}
		_, err = mgr.ListHistory(context.Background(), userID, HistoryQuery{From: &from, To: &from})
		if !errors.Is(err, ErrInvalidDateRange) {
			t.Fatalf("equal bounds err = %v, want ErrInvalidDateRange", err)
		}
	})

	t.Run("passes status, from, to, and daily_id to store", func(t *testing.T) {
		var captured database.ListDailyHistoryParams
		store := &mockStore{
			userCacheExists: func(context.Context, pgtype.UUID) (bool, error) { return true, nil },
			listDailyHistory: func(_ context.Context, arg database.ListDailyHistoryParams) ([]database.DailyHistory, error) {
				captured = arg
				return nil, nil
			},
		}
		mgr := NewDailyManager(nil, nil, store)
		status := StatusCompleted
		_, err := mgr.ListHistory(context.Background(), userID, HistoryQuery{
			Status:  &status,
			From:    &from,
			To:      &to,
			DailyID: &dailyID,
		})
		if err != nil {
			t.Fatalf("ListHistory() error = %v", err)
		}
		if !captured.Status.Valid || captured.Status.String != "COMPLETED" {
			t.Errorf("Status = %+v, want COMPLETED", captured.Status)
		}
		if !captured.From.Valid || !captured.From.Time.Equal(from) {
			t.Errorf("From = %+v, want %v", captured.From, from)
		}
		if !captured.To.Valid || !captured.To.Time.Equal(to) {
			t.Errorf("To = %+v, want %v", captured.To, to)
		}
		if !captured.DailyID.Valid || captured.DailyID.Bytes != dailyID {
			t.Errorf("DailyID = %+v, want %v", captured.DailyID, dailyID)
		}
	})
}
