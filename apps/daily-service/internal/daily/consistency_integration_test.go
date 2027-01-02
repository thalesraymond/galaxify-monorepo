//go:build integration

package daily

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

func TestConsistency_RulesDSTDeletedEditedAndTruncation_Postgres(t *testing.T) {
	pool := pgtest.New(t, "../../sql/schema")
	userID := uuid.New()
	otherUserID := uuid.New()
	seedUser(t, pool, userID)
	seedUser(t, pool, otherUserID)

	// Anchor on 2026-03-10 12:00 EDT (16:00Z), 2 days after US spring-forward (2026-03-08, 23h day).
	now := time.Date(2026, 3, 10, 16, 0, 0, 0, time.UTC)
	mgr := newTestSafeOrbitManager(pool, func() time.Time { return now })

	insertHistory := func(uid, did uuid.UUID, title string, due time.Time, tz, status string, archivedAt time.Time) {
		t.Helper()
		var completedAt, missedAt *time.Time
		switch status {
		case "COMPLETED":
			ts := due.Add(-time.Hour)
			completedAt = &ts
		case "MISSED":
			ts := due.Add(time.Minute)
			missedAt = &ts
		}
		if _, err := pool.Exec(t.Context(),
			`INSERT INTO daily_history (daily_id, user_id, title, difficulty, due_date, time_zone, status, completed_at, missed_at, archived_at)
			 VALUES ($1, $2, $3, 'EASY', $4, $5, $6, $7, $8, $9)`,
			did, uid, title, due, tz, status, completedAt, missedAt, archivedAt); err != nil {
			t.Fatalf("insert history (%s, %s): %v", title, status, err)
		}
	}

	// 1. Active Daily that was later edited: history has old title, active table has new title.
	activeDaily, err := mgr.Create(t.Context(), CreateInput{
		UserID:     userID,
		Title:      "Calibrate sensors v2",
		Difficulty: DifficultyMedium,
		DueDate:    time.Date(2026, 3, 11, 3, 59, 59, 0, time.UTC), // 2026-03-10 23:59:59 EDT
		TimeZone:   "America/New_York",
	})
	if err != nil {
		t.Fatalf("Create active daily: %v", err)
	}
	// Early-today completion: due 2026-03-10 23:59:59 EDT (2026-03-11T03:59:59Z), completed before due_date!
	insertHistory(userID, activeDaily.ID, "Calibrate sensors v1", time.Date(2026, 3, 11, 3, 59, 59, 0, time.UTC), "America/New_York", "COMPLETED", now)
	// Spring-forward day (2026-03-08): 23:59:59 EDT = 2026-03-09T03:59:59Z -> bucketed on 2026-03-08 in America/New_York.
	insertHistory(userID, activeDaily.ID, "Calibrate sensors v1", time.Date(2026, 3, 9, 3, 59, 59, 0, time.UTC), "America/New_York", "COMPLETED", now.Add(-48*time.Hour))
	// Paused SKIPPED occurrence on 2026-03-07: must not affect consistency rate!
	insertHistory(userID, activeDaily.ID, "Calibrate sensors v1", time.Date(2026, 3, 8, 4, 59, 59, 0, time.UTC), "America/New_York", "SKIPPED", now.Add(-72*time.Hour))

	// 2. Deleted Daily with two different archived titles; latest archived title wins, still counted in player consistency.
	deletedID := uuid.New()
	insertHistory(userID, deletedID, "Legacy drill old", time.Date(2026, 3, 6, 4, 59, 59, 0, time.UTC), "America/New_York", "COMPLETED", now.Add(-96*time.Hour))
	insertHistory(userID, deletedID, "Legacy drill latest", time.Date(2026, 3, 7, 4, 59, 59, 0, time.UTC), "America/New_York", "MISSED", now.Add(-80*time.Hour))

	// 3. Skipped-only Daily inside the window -> consistency_rate must be nil, sorted after resolved Dailies.
	skippedOnlyID := uuid.New()
	insertHistory(userID, skippedOnlyID, "Safe Orbit task", time.Date(2026, 3, 9, 15, 0, 0, 0, time.UTC), "America/New_York", "SKIPPED", now.Add(-24*time.Hour))

	// 4. Out-of-window occurrence (2026-03-03 23:59:59 EST = 2026-03-04T04:59:59Z < 2026-03-04T05:00:00Z) -> must be excluded from 7d!
	insertHistory(userID, activeDaily.ID, "Old occurrence", time.Date(2026, 3, 4, 4, 59, 59, 0, time.UTC), "America/New_York", "MISSED", now.Add(-168*time.Hour))

	// 5. Another user's row -> must never bleed into userID's summary.
	insertHistory(otherUserID, uuid.New(), "Other player", time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC), "America/New_York", "MISSED", now)

	summary, err := mgr.Consistency(t.Context(), userID, ConsistencyQuery{
		Window:   ConsistencyWindow7d,
		TimeZone: "America/New_York",
	})
	if err != nil {
		t.Fatalf("Consistency(7d, America/New_York): %v", err)
	}

	// Totals: activeDaily (2C, 0M, 1S) + deleted (1C, 1M, 0S) + skippedOnly (0C, 0M, 1S) => 3C, 1M, 2S, rate = 0.75.
	if summary.CompletedCount != 3 || summary.MissedCount != 1 || summary.SkippedCount != 2 {
		t.Fatalf("totals = (%d,%d,%d), want (3,1,2)", summary.CompletedCount, summary.MissedCount, summary.SkippedCount)
	}
	if summary.ConsistencyRate == nil || math.Abs(*summary.ConsistencyRate-0.75) > 1e-9 {
		t.Fatalf("ConsistencyRate = %v, want 0.75", summary.ConsistencyRate)
	}
	if len(summary.DailySeries) != 7 {
		t.Fatalf("len(DailySeries) = %d, want 7", len(summary.DailySeries))
	}

	// Verify spring-forward day (2026-03-08) and early-today (2026-03-10) buckets.
	byDate := make(map[string]ConsistencyDayPoint, len(summary.DailySeries))
	for _, pt := range summary.DailySeries {
		byDate[pt.Date] = pt
	}
	if byDate["2026-03-08"].CompletedCount != 1 {
		t.Errorf("2026-03-08 completed = %d, want 1", byDate["2026-03-08"].CompletedCount)
	}
	if byDate["2026-03-10"].CompletedCount != 1 {
		t.Errorf("2026-03-10 early-today completed = %d, want 1", byDate["2026-03-10"].CompletedCount)
	}
	if byDate["2026-03-07"].SkippedCount != 1 {
		t.Errorf("2026-03-07 skipped = %d, want 1", byDate["2026-03-07"].SkippedCount)
	}

	// Verify per_daily order: both deletedID (1C+1M=2, rate 0.5) and activeDaily (2C+0M=2, rate 1.0)
	// have resolved count 2, so lower consistency_rate (deletedID 0.5) comes FIRST, then activeDaily (1.0),
	// then skippedOnlyID (resolved=0, rate=nil).
	if len(summary.PerDaily) != 3 {
		t.Fatalf("len(PerDaily) = %d, want 3", len(summary.PerDaily))
	}
	if summary.PerDaily[0].DailyID != deletedID || !summary.PerDaily[0].IsDeleted || summary.PerDaily[0].Title != "Legacy drill latest" {
		t.Errorf("PerDaily[0] = %+v, want deleted daily with latest archived title", summary.PerDaily[0])
	}
	if summary.PerDaily[1].DailyID != activeDaily.ID || summary.PerDaily[1].IsDeleted || summary.PerDaily[1].Title != "Calibrate sensors v2" {
		t.Errorf("PerDaily[1] = %+v, want active daily with current edited title", summary.PerDaily[1])
	}
	if summary.PerDaily[2].DailyID != skippedOnlyID || summary.PerDaily[2].ConsistencyRate != nil {
		t.Errorf("PerDaily[2] = %+v, want skipped-only daily with nil rate", summary.PerDaily[2])
	}
	if summary.PerDailyTruncated {
		t.Error("PerDailyTruncated = true, want false")
	}

	// Seed 50 more distinct Dailies in the window to verify cap at 50 + per_daily_truncated=true.
	for i := range 50 {
		did := uuid.New()
		insertHistory(userID, did, fmt.Sprintf("Extra %02d", i), time.Date(2026, 3, 9, 12, 0, 0, 0, time.UTC), "UTC", "COMPLETED", now)
	}
	truncatedSummary, err := mgr.Consistency(t.Context(), userID, ConsistencyQuery{
		Window:   ConsistencyWindow7d,
		TimeZone: "America/New_York",
	})
	if err != nil {
		t.Fatalf("Consistency truncated: %v", err)
	}
	if len(truncatedSummary.PerDaily) != MaxPerDailyConsistencyItems || !truncatedSummary.PerDailyTruncated {
		t.Fatalf("truncated per_daily = (len=%d, truncated=%v), want (50, true)", len(truncatedSummary.PerDaily), truncatedSummary.PerDailyTruncated)
	}

	// Verify DST fall-back 25h day (2026-11-01 in America/New_York) emits exact 7 contiguous dates
	// and buckets both 01:30 EDT (05:30Z) and 01:30 EST (06:30Z) onto 2026-11-01.
	fallUserID := uuid.New()
	seedUser(t, pool, fallUserID)
	fallNow := time.Date(2026, 11, 3, 17, 0, 0, 0, time.UTC) // 12:00 EST
	fallMgr := newTestSafeOrbitManager(pool, func() time.Time { return fallNow })
	fallDailyID := uuid.New()
	insertHistory(fallUserID, fallDailyID, "Fall-back task", time.Date(2026, 11, 1, 5, 30, 0, 0, time.UTC), "America/New_York", "COMPLETED", fallNow)
	insertHistory(fallUserID, fallDailyID, "Fall-back task", time.Date(2026, 11, 1, 6, 30, 0, 0, time.UTC), "America/New_York", "MISSED", fallNow)

	fallSummary, err := fallMgr.Consistency(t.Context(), fallUserID, ConsistencyQuery{
		Window:   ConsistencyWindow7d,
		TimeZone: "America/New_York",
	})
	if err != nil {
		t.Fatalf("Consistency(fall-back 7d): %v", err)
	}
	if len(fallSummary.DailySeries) != 7 || fallSummary.DailySeries[0].Date != "2026-10-28" || fallSummary.DailySeries[6].Date != "2026-11-03" {
		t.Fatalf("fall-back series = %+v, want 7 contiguous dates 2026-10-28..2026-11-03", fallSummary.DailySeries)
	}
	if fallSummary.DailySeries[4].Date != "2026-11-01" || fallSummary.DailySeries[4].CompletedCount != 1 || fallSummary.DailySeries[4].MissedCount != 1 {
		t.Fatalf("2026-11-01 bucket = %+v, want 1 completed and 1 missed", fallSummary.DailySeries[4])
	}
}

func TestListHistory_RangeAndDailyIDFilters_Postgres(t *testing.T) {
	pool := pgtest.New(t, "../../sql/schema")
	userID := uuid.New()
	otherUserID := uuid.New()
	seedUser(t, pool, userID)
	seedUser(t, pool, otherUserID)

	dailyA := uuid.New()
	dailyB := uuid.New()
	otherDaily := uuid.New()

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	insert := func(uid, did uuid.UUID, due time.Time, status string) {
		t.Helper()
		if _, err := pool.Exec(t.Context(),
			`INSERT INTO daily_history (daily_id, user_id, title, difficulty, due_date, time_zone, status)
			 VALUES ($1, $2, 'task', 'EASY', $3, 'UTC', $4)`,
			did, uid, due, status); err != nil {
			t.Fatalf("insert history: %v", err)
		}
	}
	insert(userID, dailyA, base, "COMPLETED")
	insert(userID, dailyA, base.Add(24*time.Hour), "MISSED")
	insert(userID, dailyA, base.Add(48*time.Hour), "COMPLETED")
	insert(userID, dailyB, base.Add(24*time.Hour), "SKIPPED")
	insert(otherUserID, otherDaily, base.Add(24*time.Hour), "COMPLETED")

	mgr := newTestSafeOrbitManager(pool, time.Now)

	// Filter by daily_id + keyset pagination.
	first, err := mgr.ListHistory(t.Context(), userID, HistoryQuery{DailyID: &dailyA, Limit: 2})
	if err != nil {
		t.Fatalf("ListHistory(dailyA, limit=2): %v", err)
	}
	if len(first.Items) != 2 || first.NextCursor == "" {
		t.Fatalf("first page = %+v, want 2 items + cursor", first)
	}
	second, err := mgr.ListHistory(t.Context(), userID, HistoryQuery{DailyID: &dailyA, Limit: 2, Cursor: first.NextCursor})
	if err != nil {
		t.Fatalf("ListHistory(dailyA, cursor): %v", err)
	}
	if len(second.Items) != 1 || second.NextCursor != "" {
		t.Fatalf("second page = %+v, want 1 item + empty cursor", second)
	}

	// Filter by [from, to) half-open range.
	from := base.Add(24 * time.Hour)
	to := base.Add(48 * time.Hour)
	ranged, err := mgr.ListHistory(t.Context(), userID, HistoryQuery{From: &from, To: &to})
	if err != nil {
		t.Fatalf("ListHistory([from,to)): %v", err)
	}
	if len(ranged.Items) != 2 {
		t.Fatalf("ranged len = %d, want 2 (only day+24h, excluding day+48h)", len(ranged.Items))
	}

	// Unowned daily_id returns 200 empty page without leaking otherUserID's data.
	unowned, err := mgr.ListHistory(t.Context(), userID, HistoryQuery{DailyID: &otherDaily})
	if err != nil {
		t.Fatalf("ListHistory(otherDaily): %v", err)
	}
	if len(unowned.Items) != 0 || unowned.NextCursor != "" {
		t.Fatalf("unowned page = %+v, want empty page", unowned)
	}
}
