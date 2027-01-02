//go:build integration

package daily

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

func insertHistoryRow(
	t *testing.T,
	pool *pgxpool.Pool,
	dailyID, userID uuid.UUID,
	title, status string,
	dueDate time.Time,
	timeZone string,
	completedAt, missedAt *time.Time,
	archivedAt time.Time,
) {
	t.Helper()
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO daily_history (daily_id, user_id, title, difficulty, due_date, time_zone, status, completed_at, missed_at, archived_at)
		 VALUES ($1, $2, $3, 'MEDIUM', $4, $5, $6, $7, $8, $9)`,
		dailyID, userID, title, dueDate, timeZone, status, completedAt, missedAt, archivedAt,
	); err != nil {
		t.Fatalf("insert daily_history (%s %s): %v", title, status, err)
	}
}

func TestListStreaks_RulesAndEdgeCases_Postgres(t *testing.T) {
	pool := pgtest.New(t, "../../sql/schema")
	userID := uuid.New()
	otherUserID := uuid.New()
	mgr := newTestSafeOrbitManager(pool, time.Now)

	// Unprovisioned user returns ErrPlayerNotReady (503).
	if _, err := mgr.ListStreaks(t.Context(), userID, StreaksQuery{IncludeDeleted: true}); !errors.Is(err, ErrPlayerNotReady) {
		t.Fatalf("unprovisioned ListStreaks error = %v, want ErrPlayerNotReady", err)
	}

	seedUser(t, pool, userID)
	seedUser(t, pool, otherUserID)

	base := time.Date(2026, 3, 6, 23, 59, 59, 0, time.UTC)

	// 1. Active Daily with COMPLETED + SKIPPED + COMPLETED (pause transparency)
	//    + repeated completion attempt (409 single history row per cycle)
	//    + economy check (exact difficulty reward, zero streak bonus).
	activeTransparent, err := mgr.Create(t.Context(), CreateInput{
		UserID:     userID,
		Title:      "Calibrate sensors",
		Difficulty: DifficultyMedium,
		DueDate:    base.Add(4 * 24 * time.Hour),
		TimeZone:   "UTC",
	})
	if err != nil {
		t.Fatalf("Create activeTransparent: %v", err)
	}
	c1 := base.Add(-time.Hour)
	c2 := base.Add(24*time.Hour - time.Hour)
	insertHistoryRow(t, pool, activeTransparent.ID, userID, "Old title", "COMPLETED", base, "UTC", &c1, nil, c1)
	insertHistoryRow(t, pool, activeTransparent.ID, userID, "Old title", "COMPLETED", base.Add(24*time.Hour), "UTC", &c2, nil, c2)
	insertHistoryRow(t, pool, activeTransparent.ID, userID, "Old title", "SKIPPED", base.Add(48*time.Hour), "UTC", nil, nil, base.Add(49*time.Hour))
	insertHistoryRow(t, pool, activeTransparent.ID, userID, "Old title", "SKIPPED", base.Add(72*time.Hour), "UTC", nil, nil, base.Add(73*time.Hour))
	// Defensive PENDING row in daily_history must be ignored.
	insertHistoryRow(t, pool, activeTransparent.ID, userID, "Old title", "PENDING", base.Add(75*time.Hour), "UTC", nil, nil, base.Add(75*time.Hour))

	// Complete the active cycle once: awards exact MEDIUM reward (20), no multiplier.
	completion, err := mgr.Complete(t.Context(), userID, activeTransparent.ID)
	if err != nil {
		t.Fatalf("Complete activeTransparent: %v", err)
	}
	if completion.AwardedMaterials != 20 {
		t.Fatalf("AwardedMaterials = %d, want 20 (no streak bonus)", completion.AwardedMaterials)
	}
	// Repeating completion returns ErrDailyAlreadyCompleted and writes no second history row.
	if _, err := mgr.Complete(t.Context(), userID, activeTransparent.ID); !errors.Is(err, ErrDailyAlreadyCompleted) {
		t.Fatalf("repeat Complete error = %v, want ErrDailyAlreadyCompleted", err)
	}

	// 2. Active Daily paused in Safe Orbit with current_streak > 0 -> frozen_by_pause = true.
	activePaused, err := mgr.Create(t.Context(), CreateInput{
		UserID:     userID,
		Title:      "Hydrate coolant",
		Difficulty: DifficultyEasy,
		DueDate:    base.Add(10 * 24 * time.Hour),
		TimeZone:   "UTC",
	})
	if err != nil {
		t.Fatalf("Create activePaused: %v", err)
	}
	insertHistoryRow(t, pool, activePaused.ID, userID, activePaused.Title, "COMPLETED", base, "UTC", &c1, nil, c1)
	insertHistoryRow(t, pool, activePaused.ID, userID, activePaused.Title, "COMPLETED", base.Add(24*time.Hour), "UTC", &c2, nil, c2)
	skipArchived := base.Add(49 * time.Hour)
	insertHistoryRow(t, pool, activePaused.ID, userID, activePaused.Title, "SKIPPED", base.Add(48*time.Hour), "UTC", nil, nil, skipArchived)

	// 3. Active Daily reset by MISSED then SKIPPED -> current_streak = 0, best_streak = 2, frozen_by_pause = false.
	activeReset, err := mgr.Create(t.Context(), CreateInput{
		UserID:     userID,
		Title:      "Check hull bolts",
		Difficulty: DifficultyHard,
		DueDate:    base.Add(10 * 24 * time.Hour),
		TimeZone:   "UTC",
	})
	if err != nil {
		t.Fatalf("Create activeReset: %v", err)
	}
	m3 := base.Add(48*time.Hour + time.Minute)
	insertHistoryRow(t, pool, activeReset.ID, userID, activeReset.Title, "COMPLETED", base, "UTC", &c1, nil, c1)
	insertHistoryRow(t, pool, activeReset.ID, userID, activeReset.Title, "COMPLETED", base.Add(24*time.Hour), "UTC", &c2, nil, c2)
	insertHistoryRow(t, pool, activeReset.ID, userID, activeReset.Title, "MISSED", base.Add(48*time.Hour), "UTC", nil, &m3, m3)
	insertHistoryRow(t, pool, activeReset.ID, userID, activeReset.Title, "SKIPPED", base.Add(72*time.Hour), "UTC", nil, nil, base.Add(73*time.Hour))

	// 4. Active Daily with SKIPPED-only history -> current_streak = 0, best_streak = 0, frozen_by_pause = false.
	activeSkippedOnly, err := mgr.Create(t.Context(), CreateInput{
		UserID:     userID,
		Title:      "Skipped only task",
		Difficulty: DifficultyEasy,
		DueDate:    base.Add(10 * 24 * time.Hour),
		TimeZone:   "UTC",
	})
	if err != nil {
		t.Fatalf("Create activeSkippedOnly: %v", err)
	}
	insertHistoryRow(t, pool, activeSkippedOnly.ID, userID, activeSkippedOnly.Title, "SKIPPED", base, "UTC", nil, nil, base.Add(time.Hour))

	// 5. Active Daily spanning DST spring-forward (2026-03-08) and fall-back (2026-11-01) in America/New_York.
	dstDaily, err := mgr.Create(t.Context(), CreateInput{
		UserID:     userID,
		Title:      "DST navigation check",
		Difficulty: DifficultyEasy,
		DueDate:    base.Add(300 * 24 * time.Hour),
		TimeZone:   "America/New_York",
	})
	if err != nil {
		t.Fatalf("Create dstDaily: %v", err)
	}
	for _, localDay := range []string{"2026-03-07", "2026-03-08", "2026-03-09", "2026-10-31", "2026-11-01", "2026-11-02"} {
		due, resolveErr := ResolveLocalDeadline(localDay, "02:30", "America/New_York")
		if resolveErr != nil {
			t.Fatalf("ResolveLocalDeadline(%s): %v", localDay, resolveErr)
		}
		doneAt := due.Add(-10 * time.Minute)
		insertHistoryRow(t, pool, dstDaily.ID, userID, dstDaily.Title, "COMPLETED", due, "America/New_York", &doneAt, nil, doneAt)
	}

	// 6. Deleted Daily with best_streak = 2 (preserved, current_streak = 0, frozen_by_pause = false, latest title kept).
	deletedWithBest, err := mgr.Create(t.Context(), CreateInput{
		UserID:     userID,
		Title:      "Decommissioned radar",
		Difficulty: DifficultyMedium,
		DueDate:    base.Add(10 * 24 * time.Hour),
		TimeZone:   "UTC",
	})
	if err != nil {
		t.Fatalf("Create deletedWithBest: %v", err)
	}
	insertHistoryRow(t, pool, deletedWithBest.ID, userID, "Early radar name", "COMPLETED", base, "UTC", &c1, nil, c1)
	insertHistoryRow(t, pool, deletedWithBest.ID, userID, "Decommissioned radar", "COMPLETED", base.Add(24*time.Hour), "UTC", &c2, nil, c2)
	insertHistoryRow(t, pool, deletedWithBest.ID, userID, "Decommissioned radar", "SKIPPED", base.Add(48*time.Hour), "UTC", nil, nil, base.Add(49*time.Hour))
	if err := mgr.Delete(t.Context(), userID, deletedWithBest.ID); err != nil {
		t.Fatalf("Delete deletedWithBest: %v", err)
	}

	// 7. Deleted Daily with best_streak == 0 (only MISSED/SKIPPED) -> MUST be omitted without deleting history.
	deletedZeroBest, err := mgr.Create(t.Context(), CreateInput{
		UserID:     userID,
		Title:      "Never completed task",
		Difficulty: DifficultyEasy,
		DueDate:    base.Add(10 * 24 * time.Hour),
		TimeZone:   "UTC",
	})
	if err != nil {
		t.Fatalf("Create deletedZeroBest: %v", err)
	}
	insertHistoryRow(t, pool, deletedZeroBest.ID, userID, deletedZeroBest.Title, "MISSED", base, "UTC", nil, &m3, m3)
	insertHistoryRow(t, pool, deletedZeroBest.ID, userID, deletedZeroBest.Title, "SKIPPED", base.Add(24*time.Hour), "UTC", nil, nil, base.Add(25*time.Hour))
	if err := mgr.Delete(t.Context(), userID, deletedZeroBest.ID); err != nil {
		t.Fatalf("Delete deletedZeroBest: %v", err)
	}

	// 8. Another user's history must never leak.
	insertHistoryRow(t, pool, uuid.New(), otherUserID, "Other player task", "COMPLETED", base, "UTC", &c1, nil, c1)

	// Verify full page with include_deleted=true.
	allPage, err := mgr.ListStreaks(t.Context(), userID, StreaksQuery{IncludeDeleted: true, Limit: 20})
	if err != nil {
		t.Fatalf("ListStreaks(all): %v", err)
	}
	if allPage.NextCursor != "" {
		t.Fatalf("unexpected NextCursor = %q", allPage.NextCursor)
	}

	// Expected deterministic order:
	// is_deleted ASC, current_streak DESC, best_streak DESC, daily_id ASC
	// 1. dstDaily          (active, cur=6, best=6, frozen=false)
	// 2. activeTransparent (active, cur=3, best=3, frozen=false, uses active title "Calibrate sensors")
	// 3. activePaused      (active, cur=2, best=2, frozen=true)
	// 4. activeReset       (active, cur=0, best=2, frozen=false)
	// 5. activeSkippedOnly (active, cur=0, best=0, frozen=false)
	// 6. deletedWithBest   (deleted, cur=0, best=2, frozen=false, title="Decommissioned radar")
	// (deletedZeroBest omitted!)
	want := []struct {
		id      uuid.UUID
		title   string
		deleted bool
		cur     int
		best    int
		frozen  bool
	}{
		{dstDaily.ID, "DST navigation check", false, 6, 6, false},
		{activeTransparent.ID, "Calibrate sensors", false, 3, 3, false},
		{activePaused.ID, "Hydrate coolant", false, 2, 2, true},
		{activeReset.ID, "Check hull bolts", false, 0, 2, false},
		{activeSkippedOnly.ID, "Skipped only task", false, 0, 0, false},
		{deletedWithBest.ID, "Decommissioned radar", true, 0, 2, false},
	}

	if len(allPage.Items) != len(want) {
		t.Fatalf("got %d streak items, want %d: %+v", len(allPage.Items), len(want), allPage.Items)
	}
	for i, w := range want {
		got := allPage.Items[i]
		if got.DailyID != w.id || got.Title != w.title || got.IsDeleted != w.deleted ||
			got.CurrentStreak != w.cur || got.BestStreak != w.best || got.FrozenByPause != w.frozen {
			t.Errorf("item[%d] = %+v, want %+v", i, got, w)
		}
		if got.LastResolvedAt == nil {
			t.Errorf("item[%d] LastResolvedAt is nil, want resolved timestamp", i)
		}
	}

	// Verify deletedZeroBest's daily_history rows were NOT rewritten or deleted.
	var deletedZeroHistoryCount int
	if err := pool.QueryRow(t.Context(),
		"SELECT COUNT(*) FROM daily_history WHERE daily_id = $1 AND user_id = $2",
		deletedZeroBest.ID, userID,
	).Scan(&deletedZeroHistoryCount); err != nil {
		t.Fatalf("count deletedZeroBest history: %v", err)
	}
	if deletedZeroHistoryCount != 2 {
		t.Fatalf("deletedZeroBest history rows = %d, want 2 (history untouched)", deletedZeroHistoryCount)
	}

	// Verify include_deleted=false omits deletedWithBest.
	activeOnly, err := mgr.ListStreaks(t.Context(), userID, StreaksQuery{IncludeDeleted: false, Limit: 20})
	if err != nil {
		t.Fatalf("ListStreaks(include_deleted=false): %v", err)
	}
	if len(activeOnly.Items) != 5 {
		t.Fatalf("activeOnly len = %d, want 5", len(activeOnly.Items))
	}
	for _, item := range activeOnly.Items {
		if item.IsDeleted {
			t.Errorf("include_deleted=false returned deleted item %+v", item)
		}
	}

	// Verify multi-page cursor pagination (limit=2) returns exact same sequence with no duplicates/omissions.
	var paged []DailyStreak
	cursor := ""
	pages := 0
	for {
		p, pageErr := mgr.ListStreaks(t.Context(), userID, StreaksQuery{
			IncludeDeleted: true,
			Limit:          2,
			Cursor:         cursor,
		})
		if pageErr != nil {
			t.Fatalf("ListStreaks(page %d): %v", pages, pageErr)
		}
		pages++
		paged = append(paged, p.Items...)
		if p.NextCursor == "" {
			break
		}
		cursor = p.NextCursor
	}
	if pages != 3 {
		t.Fatalf("pages = %d, want 3", pages)
	}
	if len(paged) != len(want) {
		t.Fatalf("paged len = %d, want %d", len(paged), len(want))
	}
	for i, w := range want {
		if paged[i].DailyID != w.id {
			t.Errorf("paged[%d].DailyID = %v, want %v", i, paged[i].DailyID, w.id)
		}
	}
}
