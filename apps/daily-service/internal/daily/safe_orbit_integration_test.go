//go:build integration

package daily

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thalesraymond/galaxify-monorepo/apps/daily-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

func newTestSafeOrbitManager(pool *pgxpool.Pool, clock func() time.Time) *DailyManager {
	return NewDailyManager(
		pool,
		func(tx pgx.Tx) Store { return database.New(tx) },
		database.New(pool),
		WithDailyManagerClock(clock),
	)
}

func seedUser(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), "INSERT INTO users_cache (id) VALUES ($1)", userID); err != nil {
		t.Fatalf("seed user: %v", err)
	}
}

func TestSafeOrbit_LifecycleAndConstraints_Postgres(t *testing.T) {
	pool := pgtest.New(t, "../../sql/schema")
	userID := uuid.New()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	mgr := newTestSafeOrbitManager(pool, func() time.Time { return now })

	// Unprovisioned user: GET returns inactive, POST returns ErrPlayerNotReady.
	state, err := mgr.GetSafeOrbit(t.Context(), userID)
	if err != nil {
		t.Fatalf("GetSafeOrbit unprovisioned: %v", err)
	}
	if state.Active || state.Interval != nil {
		t.Fatalf("unprovisioned state = %+v, want inactive/nil", state)
	}
	if _, err := mgr.ActivateSafeOrbit(t.Context(), ActivateSafeOrbitInput{UserID: userID}); !errors.Is(err, ErrPlayerNotReady) {
		t.Fatalf("ActivateSafeOrbit unprovisioned error = %v, want ErrPlayerNotReady", err)
	}
	if _, err := mgr.ExitSafeOrbit(t.Context(), userID); !errors.Is(err, ErrPlayerNotReady) {
		t.Fatalf("ExitSafeOrbit unprovisioned error = %v, want ErrPlayerNotReady", err)
	}

	seedUser(t, pool, userID)

	// DB CHECK constraint enforces ends_at >= starts_at + 1 hour.
	if _, err := pool.Exec(t.Context(),
		"INSERT INTO safe_orbit_intervals (user_id, starts_at, ends_at) VALUES ($1, $2, $3)",
		userID, now, now.Add(59*time.Minute)); err == nil {
		t.Fatal("expected CHECK constraint failure for < 1h duration")
	}

	// Activate open-ended Safe Orbit.
	activated, err := mgr.ActivateSafeOrbit(t.Context(), ActivateSafeOrbitInput{UserID: userID})
	if err != nil {
		t.Fatalf("ActivateSafeOrbit open-ended: %v", err)
	}
	if !activated.Active || activated.Interval == nil || activated.Interval.EndsAt != nil {
		t.Fatalf("activated = %+v, want active open-ended", activated)
	}

	// Duplicate open-ended insert fails partial unique index at DB level too.
	if _, err := pool.Exec(t.Context(),
		"INSERT INTO safe_orbit_intervals (user_id, starts_at) VALUES ($1, $2)",
		userID, now.Add(time.Minute)); err == nil {
		t.Fatal("expected partial unique index violation for duplicate open-ended Safe Orbit")
	}

	// Early exit before starts_at + 1 hour fails.
	now = now.Add(59*time.Minute + 59*time.Second)
	if _, err := mgr.ExitSafeOrbit(t.Context(), userID); !errors.Is(err, ErrSafeOrbitMinDuration) {
		t.Fatalf("early ExitSafeOrbit error = %v, want ErrSafeOrbitMinDuration", err)
	}

	// Completing a Daily during Safe Orbit still works normally.
	dailyItem, err := mgr.Create(t.Context(), CreateInput{
		UserID:     userID,
		Title:      "Read docs",
		Difficulty: DifficultyMedium,
		DueDate:    now.Add(2 * time.Hour),
		TimeZone:   "UTC",
	})
	if err != nil {
		t.Fatalf("Create daily during Safe Orbit: %v", err)
	}
	completion, err := mgr.Complete(t.Context(), userID, dailyItem.ID)
	if err != nil {
		t.Fatalf("Complete daily during Safe Orbit: %v", err)
	}
	if completion.Status != StatusCompleted || completion.AwardedMaterials != 20 {
		t.Fatalf("completion = %+v, want COMPLETED with 20 materials", completion)
	}

	// Exit at exact starts_at + 1 hour succeeds.
	now = activated.Interval.StartsAt.Add(time.Hour)
	exited, err := mgr.ExitSafeOrbit(t.Context(), userID)
	if err != nil {
		t.Fatalf("ExitSafeOrbit at +1h: %v", err)
	}
	if exited.Active || exited.Interval == nil || exited.Interval.EndsAt == nil || !exited.Interval.EndsAt.Equal(now) {
		t.Fatalf("exited = %+v, want inactive with ends_at=%v", exited, now)
	}

	// Scheduled interval expires naturally at exact ends_at without exit sweep.
	scheduledEnd := now.Add(2 * time.Hour)
	if _, err := mgr.ActivateSafeOrbit(t.Context(), ActivateSafeOrbitInput{UserID: userID, EndsAt: &scheduledEnd}); err != nil {
		t.Fatalf("ActivateSafeOrbit scheduled: %v", err)
	}
	now = scheduledEnd
	state, err = mgr.GetSafeOrbit(t.Context(), userID)
	if err != nil {
		t.Fatalf("GetSafeOrbit at scheduledEnd: %v", err)
	}
	if state.Active {
		t.Fatalf("expected Safe Orbit inactive at exact ends_at (half-open): %+v", state)
	}
	if _, err := mgr.ExitSafeOrbit(t.Context(), userID); !errors.Is(err, ErrSafeOrbitNotActive) {
		t.Fatalf("ExitSafeOrbit after expiry error = %v, want ErrSafeOrbitNotActive", err)
	}
	// Re-activating after a scheduled interval naturally expired succeeds.
	reActivated, err := mgr.ActivateSafeOrbit(t.Context(), ActivateSafeOrbitInput{UserID: userID})
	if err != nil {
		t.Fatalf("re-ActivateSafeOrbit after expiry: %v", err)
	}
	if !reActivated.Active || reActivated.Interval == nil || !reActivated.Interval.StartsAt.Equal(now) {
		t.Fatalf("reActivated = %+v, want active starting at %v", reActivated, now)
	}

	// Deleting users_cache cascades to safe_orbit_intervals.
	if _, err := pool.Exec(t.Context(), "DELETE FROM users_cache WHERE id = $1", userID); err != nil {
		t.Fatalf("delete user_cache: %v", err)
	}
	var count int
	if err := pool.QueryRow(t.Context(), "SELECT COUNT(*) FROM safe_orbit_intervals WHERE user_id = $1", userID).Scan(&count); err != nil {
		t.Fatalf("count intervals: %v", err)
	}
	if count != 0 {
		t.Fatalf("safe_orbit_intervals after user delete = %d, want 0", count)
	}
}

func TestSafeOrbit_ConcurrentActivateAndExit_Postgres(t *testing.T) {
	pool := pgtest.New(t, "../../sql/schema")
	userID := uuid.New()
	seedUser(t, pool, userID)

	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	mgr := newTestSafeOrbitManager(pool, func() time.Time { return now })

	// Concurrent activations: exactly 1 succeeds, 1 gets ErrSafeOrbitAlreadyActive.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	start := make(chan struct{})
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, errs[idx] = mgr.ActivateSafeOrbit(t.Context(), ActivateSafeOrbitInput{UserID: userID})
		}(i)
	}
	close(start)
	wg.Wait()

	var okCount, alreadyActiveCount int
	for _, err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, ErrSafeOrbitAlreadyActive):
			alreadyActiveCount++
		default:
			t.Fatalf("unexpected concurrent activate error: %v", err)
		}
	}
	if okCount != 1 || alreadyActiveCount != 1 {
		t.Fatalf("concurrent activate outcomes: ok=%d already_active=%d, want 1/1", okCount, alreadyActiveCount)
	}

	// Concurrent exits after 1 hour: exactly 1 succeeds, 1 gets ErrSafeOrbitNotActive.
	now = now.Add(time.Hour)
	errs = make([]error, 2)
	start = make(chan struct{})
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, errs[idx] = mgr.ExitSafeOrbit(t.Context(), userID)
		}(i)
	}
	close(start)
	wg.Wait()

	var exitOK, notActive int
	for _, err := range errs {
		switch {
		case err == nil:
			exitOK++
		case errors.Is(err, ErrSafeOrbitNotActive):
			notActive++
		default:
			t.Fatalf("unexpected concurrent exit error: %v", err)
		}
	}
	if exitOK != 1 || notActive != 1 {
		t.Fatalf("concurrent exit outcomes: ok=%d not_active=%d, want 1/1", exitOK, notActive)
	}
}

func TestListHistory_StatusFilter_Postgres(t *testing.T) {
	pool := pgtest.New(t, "../../sql/schema")
	userID := uuid.New()
	seedUser(t, pool, userID)

	baseDue := time.Date(2026, 12, 20, 23, 59, 59, 0, time.UTC)
	seedHistory := func(status string, offset time.Duration, completedAt, missedAt *time.Time) {
		t.Helper()
		if _, err := pool.Exec(t.Context(),
			`INSERT INTO daily_history (daily_id, user_id, title, difficulty, due_date, time_zone, status, completed_at, missed_at)
			 VALUES ($1, $2, $3, 'EASY', $4, 'UTC', $5, $6, $7)`,
			uuid.New(), userID, "task-"+status, baseDue.Add(offset), status, completedAt, missedAt); err != nil {
			t.Fatalf("seed history %s: %v", status, err)
		}
	}

	completedAt := baseDue.Add(-time.Hour)
	missedAt := baseDue.Add(time.Hour)
	seedHistory("COMPLETED", 0, &completedAt, nil)
	seedHistory("MISSED", 24*time.Hour, nil, &missedAt)
	seedHistory("SKIPPED", 48*time.Hour, nil, nil)
	seedHistory("SKIPPED", 72*time.Hour, nil, nil)

	mgr := newTestSafeOrbitManager(pool, time.Now)

	// Unfiltered returns all 4 rows.
	allPage, err := mgr.ListHistory(t.Context(), userID, HistoryQuery{})
	if err != nil {
		t.Fatalf("ListHistory(all): %v", err)
	}
	if len(allPage.Items) != 4 {
		t.Fatalf("all page len = %d, want 4", len(allPage.Items))
	}

	for _, tc := range []struct {
		status Status
		want   int
	}{
		{StatusCompleted, 1},
		{StatusMissed, 1},
		{StatusSkipped, 2},
	} {
		s := tc.status
		page, err := mgr.ListHistory(t.Context(), userID, HistoryQuery{Status: &s})
		if err != nil {
			t.Fatalf("ListHistory(%s): %v", s, err)
		}
		if len(page.Items) != tc.want {
			t.Fatalf("%s page len = %d, want %d", s, len(page.Items), tc.want)
		}
		for _, item := range page.Items {
			if item.Status != s {
				t.Fatalf("item status = %s, want %s", item.Status, s)
			}
			if s == StatusSkipped && (item.CompletedAt != nil || item.MissedAt != nil) {
				t.Fatalf("SKIPPED timestamps = completed:%v missed:%v, want nil/nil", item.CompletedAt, item.MissedAt)
			}
		}
	}

	// Cursor pagination with status filter traverses SKIPPED rows with no duplicates/omissions.
	skipped := StatusSkipped
	first, err := mgr.ListHistory(t.Context(), userID, HistoryQuery{Status: &skipped, Limit: 1})
	if err != nil {
		t.Fatalf("ListHistory(SKIPPED, limit=1): %v", err)
	}
	if len(first.Items) != 1 || first.NextCursor == "" {
		t.Fatalf("first SKIPPED page = %+v, want 1 item and next_cursor", first)
	}
	second, err := mgr.ListHistory(t.Context(), userID, HistoryQuery{Status: &skipped, Limit: 1, Cursor: first.NextCursor})
	if err != nil {
		t.Fatalf("ListHistory(SKIPPED, cursor): %v", err)
	}
	if len(second.Items) != 1 || second.NextCursor != "" || second.Items[0].ID == first.Items[0].ID {
		t.Fatalf("second SKIPPED page = %+v, want distinct final item", second)
	}
}
