package daily

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/daily-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/dailytime"
)

// Consistency computes read-time player and per-Daily consistency summaries over
// [start_of_day(today - (N-1)d in tz), start_of_day(tomorrow in tz)).
//
// Consistency rate is completed / (completed + missed), excluding SKIPPED and
// PENDING occurrences and returning nil when completed + missed == 0.
// Deleted Dailies remain included in both per-Player totals and per_daily
// (resolved from the latest archived title with IsDeleted = true).
func (m *DailyManager) Consistency(ctx context.Context, userID uuid.UUID, query ConsistencyQuery) (ConsistencySummary, error) {
	window := query.Window
	if window == "" {
		window = ConsistencyWindow30d
	}
	if !IsValidConsistencyWindow(window) {
		return ConsistencySummary{}, ErrInvalidConsistencyWindow
	}

	tz := query.TimeZone
	if tz == "" {
		tz = "UTC"
	}
	loc, err := LoadTimeZone(tz)
	if err != nil {
		return ConsistencySummary{}, err
	}

	if err := ensurePlayerReady(ctx, m.baseStore, userID); err != nil {
		return ConsistencySummary{}, err
	}

	days := window.Days()
	nowLocal := m.now().In(loc)
	year, month, day := nowLocal.Date()

	startCal := time.Date(year, month, day-(days-1), 0, 0, 0, 0, time.UTC)
	endCal := time.Date(year, month, day+1, 0, 0, 0, 0, time.UTC)
	windowStart := dailytime.ResolveWallClock(startCal, loc).UTC()
	windowEnd := dailytime.ResolveWallClock(endCal, loc).UTC()

	pgUserID := pgtype.UUID{Bytes: userID, Valid: true}
	pgFrom := pgtype.Timestamptz{Time: windowStart, Valid: true}
	pgTo := pgtype.Timestamptz{Time: windowEnd, Valid: true}

	seriesRows, err := m.baseStore.GetDailyConsistencySeries(ctx, database.GetDailyConsistencySeriesParams{
		Tz:     tz,
		UserID: pgUserID,
		FromTs: pgFrom,
		ToTs:   pgTo,
	})
	if err != nil {
		return ConsistencySummary{}, fmt.Errorf("get daily consistency series: %w", err)
	}

	perDailyRows, err := m.baseStore.GetPerDailyConsistency(ctx, database.GetPerDailyConsistencyParams{
		UserID:   pgUserID,
		MaxItems: int32(MaxPerDailyConsistencyItems + 1),
		FromTs:   pgFrom,
		ToTs:     pgTo,
	})
	if err != nil {
		return ConsistencySummary{}, fmt.Errorf("get per-daily consistency: %w", err)
	}

	countsByDate := make(map[string]database.GetDailyConsistencySeriesRow, len(seriesRows))
	var totalCompleted, totalMissed, totalSkipped int
	for _, row := range seriesRows {
		countsByDate[row.LocalDate] = row
		totalCompleted += int(row.CompletedCount)
		totalMissed += int(row.MissedCount)
		totalSkipped += int(row.SkippedCount)
	}

	dailySeries := make([]ConsistencyDayPoint, 0, days)
	for offset := -(days - 1); offset <= 0; offset++ {
		dateKey := time.Date(year, month, day+offset, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
		point := ConsistencyDayPoint{Date: dateKey}
		if row, ok := countsByDate[dateKey]; ok {
			point.CompletedCount = int(row.CompletedCount)
			point.MissedCount = int(row.MissedCount)
			point.SkippedCount = int(row.SkippedCount)
		}
		dailySeries = append(dailySeries, point)
	}

	truncated := len(perDailyRows) > MaxPerDailyConsistencyItems
	if truncated {
		perDailyRows = perDailyRows[:MaxPerDailyConsistencyItems]
	}

	perDaily := make([]PerDailyConsistency, 0, len(perDailyRows))
	for _, row := range perDailyRows {
		var dailyID uuid.UUID
		if row.DailyID.Valid {
			dailyID = row.DailyID.Bytes
		}
		completed := int(row.CompletedCount)
		missed := int(row.MissedCount)
		skipped := int(row.SkippedCount)
		perDaily = append(perDaily, PerDailyConsistency{
			DailyID:         dailyID,
			Title:           row.Title,
			IsDeleted:       row.IsDeleted,
			CompletedCount:  completed,
			MissedCount:     missed,
			SkippedCount:    skipped,
			ConsistencyRate: computeConsistencyRate(completed, missed),
		})
	}

	return ConsistencySummary{
		Window:            window,
		TimeZone:          tz,
		CompletedCount:    totalCompleted,
		MissedCount:       totalMissed,
		SkippedCount:      totalSkipped,
		ConsistencyRate:   computeConsistencyRate(totalCompleted, totalMissed),
		DailySeries:       dailySeries,
		PerDaily:          perDaily,
		PerDailyTruncated: truncated,
	}, nil
}

func computeConsistencyRate(completed, missed int) *float64 {
	denominator := completed + missed
	if denominator == 0 {
		return nil
	}
	rate := float64(completed) / float64(denominator)
	return &rate
}
