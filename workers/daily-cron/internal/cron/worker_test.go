package cron

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/workers/daily-cron/internal/database"
)

var (
	userID   = uuid.MustParse("11111111-1111-1111-1111-111111111111")
	dailyID  = uuid.MustParse("22222222-2222-2222-2222-222222222222")
	fixedNow = time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
)

func pgUUID(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: id, Valid: true}
}

// --- mocks ---

type mockTx struct {
	listPendingExpiredDailies   func(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error)
	isUserInSafeOrbitAt         func(ctx context.Context, userID pgtype.UUID, dueDate time.Time) (bool, error)
	getDamageAmount             func(ctx context.Context, difficulty string) (int32, error)
	rollOverPendingDaily        func(ctx context.Context, daily database.ListPendingExpiredDailiesRow, now time.Time) error
	skipPendingDaily            func(ctx context.Context, daily database.ListPendingExpiredDailiesRow, now time.Time) error
	listCompletedExpiredDailies func(ctx context.Context, before time.Time, limit int32) ([]database.ListCompletedExpiredDailiesRow, error)
	resetCompletedDaily         func(ctx context.Context, daily database.ListCompletedExpiredDailiesRow, now time.Time) error
	insertOutbox                func(ctx context.Context, arg database.InsertOutboxParams) error
}

func (m *mockTx) ListPendingExpiredDailies(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error) {
	if m.listPendingExpiredDailies != nil {
		return m.listPendingExpiredDailies(ctx, before, limit)
	}
	return nil, nil
}

func (m *mockTx) IsUserInSafeOrbitAt(ctx context.Context, userID pgtype.UUID, dueDate time.Time) (bool, error) {
	if m.isUserInSafeOrbitAt != nil {
		return m.isUserInSafeOrbitAt(ctx, userID, dueDate)
	}
	return false, nil
}

func (m *mockTx) GetDamageAmount(ctx context.Context, difficulty string) (int32, error) {
	if m.getDamageAmount != nil {
		return m.getDamageAmount(ctx, difficulty)
	}
	return 0, errors.New("unexpected GetDamageAmount call")
}

func (m *mockTx) RollOverPendingDaily(ctx context.Context, daily database.ListPendingExpiredDailiesRow, now time.Time) error {
	if m.rollOverPendingDaily != nil {
		return m.rollOverPendingDaily(ctx, daily, now)
	}
	return errors.New("unexpected RollOverPendingDaily call")
}

func (m *mockTx) SkipPendingDaily(ctx context.Context, daily database.ListPendingExpiredDailiesRow, now time.Time) error {
	if m.skipPendingDaily != nil {
		return m.skipPendingDaily(ctx, daily, now)
	}
	return errors.New("unexpected SkipPendingDaily call")
}

func (m *mockTx) ListCompletedExpiredDailies(ctx context.Context, before time.Time, limit int32) ([]database.ListCompletedExpiredDailiesRow, error) {
	if m.listCompletedExpiredDailies != nil {
		return m.listCompletedExpiredDailies(ctx, before, limit)
	}
	return nil, nil
}

func (m *mockTx) ResetCompletedDaily(ctx context.Context, daily database.ListCompletedExpiredDailiesRow, now time.Time) error {
	if m.resetCompletedDaily != nil {
		return m.resetCompletedDaily(ctx, daily, now)
	}
	return errors.New("unexpected ResetCompletedDaily call")
}

func (m *mockTx) InsertOutbox(ctx context.Context, arg database.InsertOutboxParams) error {
	if m.insertOutbox != nil {
		return m.insertOutbox(ctx, arg)
	}
	return errors.New("unexpected InsertOutbox call")
}

type mockStore struct {
	withTx func(ctx context.Context, fn func(Tx) error) error
}

func (m *mockStore) WithTx(ctx context.Context, fn func(Tx) error) error {
	if m.withTx != nil {
		return m.withTx(ctx, fn)
	}
	return errors.New("unexpected WithTx call")
}

type mockDrainer struct {
	drain func(ctx context.Context, maxRows int32)
	calls int
}

func (m *mockDrainer) Drain(ctx context.Context, maxRows int32) {
	m.calls++
	if m.drain != nil {
		m.drain(ctx, maxRows)
	}
}

// newSilentLogger discards all log output (keeps test output clean).
func newSilentLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// --- tests ---

func TestWorkerTickNoExpiredDailies(t *testing.T) {
	store := &mockStore{
		withTx: func(ctx context.Context, fn func(Tx) error) error {
			return fn(&mockTx{
				listPendingExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error) {
					if !before.Equal(fixedNow) {
						t.Errorf("before = %v, want %v", before, fixedNow)
					}
					if limit != 500 {
						t.Errorf("limit = %d, want 500", limit)
					}
					return nil, nil
				},
				listCompletedExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListCompletedExpiredDailiesRow, error) {
					if !before.Equal(fixedNow) {
						t.Errorf("before = %v, want %v", before, fixedNow)
					}
					if limit != 500 {
						t.Errorf("limit = %d, want 500", limit)
					}
					return nil, nil
				},
			})
		},
	}
	drainer := &mockDrainer{drain: func(_ context.Context, _ int32) {
		t.Error("Drain should not be called when there are no expired dailies")
	}}
	worker := NewMissedDailyWorker(store, drainer, WithClock(func() time.Time { return fixedNow }))

	if err := worker.Tick(context.Background()); err != nil {
		t.Fatalf("Tick returned error: %v", err)
	}
}

func TestWorkerTickRollsOverExpiredPendingDailyAndStagesEvent(t *testing.T) {
	var (
		capturedEventType    string
		capturedDailyID      string
		capturedDamageAmount float64
		outboxCalls          int
		markCalls            int
		rolledOverDaily      *database.ListPendingExpiredDailiesRow
		rolledOverTime       time.Time
	)

	store := &mockStore{
		withTx: func(ctx context.Context, fn func(Tx) error) error {
			return fn(&mockTx{
				listPendingExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error) {
					markCalls++
					if markCalls == 1 {
						return []database.ListPendingExpiredDailiesRow{{
							ID:          pgUUID(dailyID),
							UserID:      pgUUID(userID),
							Title:       "Morning run",
							Description: "5km",
							Difficulty:  "MEDIUM",
							DueDate:     pgtype.Timestamptz{Time: fixedNow.Add(-2 * time.Hour), Valid: true},
						}}, nil
					}
					return nil, nil
				},
				getDamageAmount: func(_ context.Context, difficulty string) (int32, error) {
					if difficulty != "MEDIUM" {
						t.Errorf("difficulty = %q, want MEDIUM", difficulty)
					}
					return 10, nil
				},
				rollOverPendingDaily: func(_ context.Context, daily database.ListPendingExpiredDailiesRow, now time.Time) error {
					rolledOverDaily = &daily
					rolledOverTime = now
					return nil
				},
				insertOutbox: func(_ context.Context, arg database.InsertOutboxParams) error {
					outboxCalls++
					capturedEventType = arg.EventType
					var payload events.DailyMissed
					if err := json.Unmarshal(arg.Payload, &payload); err != nil {
						return err
					}
					capturedDailyID = payload.DailyID
					capturedDamageAmount = float64(payload.DamageAmount)
					return nil
				},
			})
		},
	}
	drainer := &mockDrainer{}
	worker := NewMissedDailyWorker(store, drainer, WithClock(func() time.Time { return fixedNow }))

	if err := worker.Tick(context.Background()); err != nil {
		t.Fatalf("Tick returned error: %v", err)
	}

	if rolledOverDaily == nil {
		t.Fatal("expected RollOverPendingDaily to be called")
	}
	if rolledOverDaily.ID != pgUUID(dailyID) {
		t.Errorf("rolledOverDaily.ID = %v, want %v", rolledOverDaily.ID, pgUUID(dailyID))
	}
	if rolledOverDaily.Title != "Morning run" {
		t.Errorf("rolledOverDaily.Title = %q, want Morning run", rolledOverDaily.Title)
	}
	if !rolledOverTime.Equal(fixedNow) {
		t.Errorf("rolledOverTime = %v, want %v", rolledOverTime, fixedNow)
	}
	if outboxCalls != 1 {
		t.Fatalf("outbox insert calls = %d, want 1", outboxCalls)
	}
	if capturedEventType != "daily.missed" {
		t.Errorf("event_type = %q, want daily.missed", capturedEventType)
	}
	if capturedDailyID != dailyID.String() {
		t.Errorf("payload.daily_id = %v, want %v", capturedDailyID, dailyID.String())
	}
	if capturedDamageAmount != 10 {
		t.Errorf("payload.damage_amount = %v, want 10", capturedDamageAmount)
	}
	if drainer.calls != 1 {
		t.Errorf("Drain calls = %d, want 1", drainer.calls)
	}
}

func TestWorkerTickResetsExpiredCompletedDaily(t *testing.T) {
	var (
		completedCalls int
		resetDailyID   pgtype.UUID
		resetTime      time.Time
	)

	store := &mockStore{
		withTx: func(ctx context.Context, fn func(Tx) error) error {
			return fn(&mockTx{
				listCompletedExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListCompletedExpiredDailiesRow, error) {
					completedCalls++
					if completedCalls == 1 {
						return []database.ListCompletedExpiredDailiesRow{{ID: pgUUID(dailyID), DueDate: pgtype.Timestamptz{Time: fixedNow.Add(-time.Hour), Valid: true}, TimeZone: "UTC"}}, nil
					}
					return nil, nil
				},
				resetCompletedDaily: func(ctx context.Context, daily database.ListCompletedExpiredDailiesRow, now time.Time) error {
					resetDailyID = daily.ID
					resetTime = now
					return nil
				},
			})
		},
	}
	drainer := &mockDrainer{drain: func(_ context.Context, _ int32) {
		t.Error("Drain should NOT be called during completed reset sweep")
	}}
	worker := NewMissedDailyWorker(store, drainer, WithClock(func() time.Time { return fixedNow }))

	if err := worker.Tick(context.Background()); err != nil {
		t.Fatalf("Tick returned error: %v", err)
	}

	if resetDailyID != pgUUID(dailyID) {
		t.Errorf("resetDailyID = %v, want %v", resetDailyID, pgUUID(dailyID))
	}
	if !resetTime.Equal(fixedNow) {
		t.Errorf("resetTime = %v, want %v", resetTime, fixedNow)
	}
}

func TestWorkerTickRunsBothSweeps(t *testing.T) {
	var (
		pendingProcessed   bool
		completedProcessed bool
		pendingCalls       int
		completedCalls     int
	)

	store := &mockStore{
		withTx: func(ctx context.Context, fn func(Tx) error) error {
			return fn(&mockTx{
				listPendingExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error) {
					pendingCalls++
					if pendingCalls == 1 {
						return []database.ListPendingExpiredDailiesRow{{
							ID:         pgUUID(dailyID),
							UserID:     pgUUID(userID),
							Difficulty: "EASY",
						}}, nil
					}
					return nil, nil
				},
				getDamageAmount: func(_ context.Context, _ string) (int32, error) { return 5, nil },
				rollOverPendingDaily: func(_ context.Context, daily database.ListPendingExpiredDailiesRow, now time.Time) error {
					pendingProcessed = true
					return nil
				},
				insertOutbox: func(_ context.Context, _ database.InsertOutboxParams) error { return nil },
				listCompletedExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListCompletedExpiredDailiesRow, error) {
					completedCalls++
					if completedCalls == 1 {
						return []database.ListCompletedExpiredDailiesRow{{ID: pgUUID(dailyID), DueDate: pgtype.Timestamptz{Time: fixedNow.Add(-time.Hour), Valid: true}, TimeZone: "UTC"}}, nil
					}
					return nil, nil
				},
				resetCompletedDaily: func(ctx context.Context, daily database.ListCompletedExpiredDailiesRow, now time.Time) error {
					completedProcessed = true
					return nil
				},
			})
		},
	}
	drainer := &mockDrainer{}
	worker := NewMissedDailyWorker(store, drainer, WithClock(func() time.Time { return fixedNow }))

	if err := worker.Tick(context.Background()); err != nil {
		t.Fatalf("Tick returned error: %v", err)
	}

	if !pendingProcessed {
		t.Errorf("pending sweep did not process daily")
	}
	if !completedProcessed {
		t.Errorf("completed sweep did not process daily")
	}
}

func TestWorkerTickProcessesMultipleBatches(t *testing.T) {
	pendingCalls := 0
	completedCalls := 0
	store := &mockStore{
		withTx: func(ctx context.Context, fn func(Tx) error) error {
			return fn(&mockTx{
				listPendingExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error) {
					pendingCalls++
					if pendingCalls == 1 {
						return []database.ListPendingExpiredDailiesRow{
							{ID: pgUUID(dailyID), UserID: pgUUID(userID), Difficulty: "EASY"},
						}, nil
					}
					return nil, nil
				},
				getDamageAmount: func(_ context.Context, _ string) (int32, error) { return 5, nil },
				rollOverPendingDaily: func(_ context.Context, _ database.ListPendingExpiredDailiesRow, _ time.Time) error {
					return nil
				},
				insertOutbox: func(_ context.Context, _ database.InsertOutboxParams) error { return nil },
				listCompletedExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListCompletedExpiredDailiesRow, error) {
					completedCalls++
					if completedCalls == 1 {
						return []database.ListCompletedExpiredDailiesRow{{ID: pgUUID(dailyID), DueDate: pgtype.Timestamptz{Time: fixedNow.Add(-time.Hour), Valid: true}, TimeZone: "UTC"}}, nil
					}
					return nil, nil
				},
				resetCompletedDaily: func(ctx context.Context, daily database.ListCompletedExpiredDailiesRow, now time.Time) error {
					return nil
				},
			})
		},
	}
	drainer := &mockDrainer{}
	worker := NewMissedDailyWorker(store, drainer,
		WithClock(func() time.Time { return fixedNow }),
		WithBatchSize(1),
	)

	if err := worker.Tick(context.Background()); err != nil {
		t.Fatalf("Tick returned error: %v", err)
	}

	// For pending: batch 1 has row, batch 2 is empty -> 2 calls.
	if pendingCalls != 2 {
		t.Errorf("ListPendingExpiredDailies calls = %d, want 2", pendingCalls)
	}
	// For completed: batch 1 has row, batch 2 is empty -> 2 calls.
	if completedCalls != 2 {
		t.Errorf("ListCompletedExpiredDailies calls = %d, want 2", completedCalls)
	}
}

func TestWorkerTickOutboxFailureReturnsError(t *testing.T) {
	var markCalls int
	store := &mockStore{
		withTx: func(ctx context.Context, fn func(Tx) error) error {
			return fn(&mockTx{
				listPendingExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error) {
					markCalls++
					if markCalls == 1 {
						return []database.ListPendingExpiredDailiesRow{{
							ID:         pgUUID(dailyID),
							UserID:     pgUUID(userID),
							Difficulty: "HARD",
						}}, nil
					}
					return nil, nil
				},
				getDamageAmount: func(_ context.Context, _ string) (int32, error) { return 20, nil },
				rollOverPendingDaily: func(_ context.Context, _ database.ListPendingExpiredDailiesRow, _ time.Time) error {
					return nil
				},
				insertOutbox: func(_ context.Context, _ database.InsertOutboxParams) error {
					return errors.New("outbox write failed")
				},
			})
		},
	}
	drainer := &mockDrainer{}
	worker := NewMissedDailyWorker(store, drainer,
		WithLogger(newSilentLogger()),
		WithClock(func() time.Time { return fixedNow }),
	)

	if err := worker.Tick(context.Background()); err == nil {
		t.Fatal("expected Tick to return error when outbox staging fails")
	}
	if drainer.calls != 0 {
		t.Errorf("Drain calls = %d, want 0", drainer.calls)
	}
}

func TestWorkerTickRollOverPendingDailyError(t *testing.T) {
	store := &mockStore{
		withTx: func(ctx context.Context, fn func(Tx) error) error {
			return fn(&mockTx{
				listPendingExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error) {
					return []database.ListPendingExpiredDailiesRow{
						{ID: pgUUID(dailyID), UserID: pgUUID(userID), Difficulty: "HARD"},
					}, nil
				},
				getDamageAmount: func(_ context.Context, _ string) (int32, error) { return 5, nil },
				rollOverPendingDaily: func(_ context.Context, _ database.ListPendingExpiredDailiesRow, _ time.Time) error {
					return errors.New("db write failed")
				},
			})
		},
	}
	drainer := &mockDrainer{drain: func(_ context.Context, _ int32) {
		t.Error("Drain must not be called when RollOverPendingDaily fails")
	}}
	worker := NewMissedDailyWorker(store, drainer, WithClock(func() time.Time { return fixedNow }))

	if err := worker.Tick(context.Background()); err == nil {
		t.Fatal("expected Tick to return error when RollOverPendingDaily fails")
	}
}

func TestWorkerTickResetCompletedDailyError(t *testing.T) {
	store := &mockStore{
		withTx: func(ctx context.Context, fn func(Tx) error) error {
			return fn(&mockTx{
				listCompletedExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListCompletedExpiredDailiesRow, error) {
					return []database.ListCompletedExpiredDailiesRow{{ID: pgUUID(dailyID), DueDate: pgtype.Timestamptz{Time: fixedNow.Add(-time.Hour), Valid: true}, TimeZone: "UTC"}}, nil
				},
				resetCompletedDaily: func(ctx context.Context, daily database.ListCompletedExpiredDailiesRow, now time.Time) error {
					return errors.New("db write failed")
				},
			})
		},
	}
	drainer := &mockDrainer{}
	worker := NewMissedDailyWorker(store, drainer, WithClock(func() time.Time { return fixedNow }))

	if err := worker.Tick(context.Background()); err == nil {
		t.Fatal("expected Tick to return error when ResetCompletedDaily fails")
	}
}

func TestWorkerTickSafeOrbitSkipsDamageAndOutbox(t *testing.T) {
	pausedDue := fixedNow.Add(-2 * time.Hour)
	var (
		checkedDue time.Time
		skipCalls  int
		markCalls  int
	)

	store := &mockStore{
		withTx: func(ctx context.Context, fn func(Tx) error) error {
			return fn(&mockTx{
				listPendingExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error) {
					markCalls++
					if markCalls == 1 {
						return []database.ListPendingExpiredDailiesRow{{
							ID:         pgUUID(dailyID),
							UserID:     pgUUID(userID),
							Difficulty: "HARD",
							DueDate:    pgtype.Timestamptz{Time: pausedDue, Valid: true},
						}}, nil
					}
					return nil, nil
				},
				isUserInSafeOrbitAt: func(_ context.Context, uID pgtype.UUID, dueDate time.Time) (bool, error) {
					if uID != pgUUID(userID) {
						t.Errorf("userID = %v, want %v", uID, pgUUID(userID))
					}
					checkedDue = dueDate
					return true, nil
				},
				skipPendingDaily: func(_ context.Context, daily database.ListPendingExpiredDailiesRow, now time.Time) error {
					skipCalls++
					if !now.Equal(fixedNow) {
						t.Errorf("now = %v, want %v", now, fixedNow)
					}
					return nil
				},
			})
		},
	}
	drainer := &mockDrainer{drain: func(_ context.Context, _ int32) {
		t.Error("Drain must not be called when all processed dailies were SKIPPED")
	}}
	worker := NewMissedDailyWorker(store, drainer, WithLogger(newSilentLogger()), WithClock(func() time.Time { return fixedNow }))

	if err := worker.Tick(context.Background()); err != nil {
		t.Fatalf("Tick returned error: %v", err)
	}
	if !checkedDue.Equal(pausedDue) {
		t.Errorf("checkedDue = %v, want %v (occurrence due_date, not sweep now)", checkedDue, pausedDue)
	}
	if skipCalls != 1 {
		t.Errorf("skipCalls = %d, want 1", skipCalls)
	}
	if drainer.calls != 0 {
		t.Errorf("Drain calls = %d, want 0", drainer.calls)
	}
}

func TestWorkerTickSafeOrbitMixedBatch(t *testing.T) {
	pausedDailyID := uuid.MustParse("33333333-3333-3333-3333-333333333333")
	pausedDue := fixedNow.Add(-4 * time.Hour)
	missedDue := fixedNow.Add(-time.Hour)
	var (
		markCalls  int
		skipCalls  int
		missCalls  int
		outboxRows int
	)

	store := &mockStore{
		withTx: func(ctx context.Context, fn func(Tx) error) error {
			return fn(&mockTx{
				listPendingExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error) {
					markCalls++
					if markCalls == 1 {
						return []database.ListPendingExpiredDailiesRow{
							{ID: pgUUID(pausedDailyID), UserID: pgUUID(userID), Difficulty: "HARD", DueDate: pgtype.Timestamptz{Time: pausedDue, Valid: true}},
							{ID: pgUUID(dailyID), UserID: pgUUID(userID), Difficulty: "EASY", DueDate: pgtype.Timestamptz{Time: missedDue, Valid: true}},
						}, nil
					}
					return nil, nil
				},
				isUserInSafeOrbitAt: func(_ context.Context, _ pgtype.UUID, dueDate time.Time) (bool, error) {
					return dueDate.Equal(pausedDue), nil
				},
				skipPendingDaily: func(_ context.Context, daily database.ListPendingExpiredDailiesRow, _ time.Time) error {
					skipCalls++
					if daily.ID != pgUUID(pausedDailyID) {
						t.Errorf("unexpected skipped daily id: %v", daily.ID)
					}
					return nil
				},
				getDamageAmount: func(_ context.Context, difficulty string) (int32, error) {
					if difficulty != "EASY" {
						t.Errorf("GetDamageAmount called for %q, want EASY only", difficulty)
					}
					return 5, nil
				},
				rollOverPendingDaily: func(_ context.Context, daily database.ListPendingExpiredDailiesRow, _ time.Time) error {
					missCalls++
					if daily.ID != pgUUID(dailyID) {
						t.Errorf("unexpected missed daily id: %v", daily.ID)
					}
					return nil
				},
				insertOutbox: func(_ context.Context, arg database.InsertOutboxParams) error {
					outboxRows++
					var payload events.DailyMissed
					if err := json.Unmarshal(arg.Payload, &payload); err != nil {
						return err
					}
					if payload.DailyID != dailyID.String() {
						t.Errorf("payload.DailyID = %s, want %s", payload.DailyID, dailyID)
					}
					return nil
				},
			})
		},
	}
	drainer := &mockDrainer{}
	worker := NewMissedDailyWorker(store, drainer, WithLogger(newSilentLogger()), WithClock(func() time.Time { return fixedNow }))

	if err := worker.Tick(context.Background()); err != nil {
		t.Fatalf("Tick returned error: %v", err)
	}
	if skipCalls != 1 || missCalls != 1 || outboxRows != 1 || drainer.calls != 1 {
		t.Fatalf("got skip=%d miss=%d outbox=%d drain=%d, want 1/1/1/1", skipCalls, missCalls, outboxRows, drainer.calls)
	}
}

func TestWorkerTickSafeOrbitErrors(t *testing.T) {
	t.Run("IsUserInSafeOrbitAt error", func(t *testing.T) {
		wantErr := errors.New("safe orbit lookup failed")
		store := &mockStore{
			withTx: func(ctx context.Context, fn func(Tx) error) error {
				return fn(&mockTx{
					listPendingExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error) {
						return []database.ListPendingExpiredDailiesRow{{ID: pgUUID(dailyID), UserID: pgUUID(userID), DueDate: pgtype.Timestamptz{Time: fixedNow.Add(-time.Hour), Valid: true}}}, nil
					},
					isUserInSafeOrbitAt: func(context.Context, pgtype.UUID, time.Time) (bool, error) {
						return false, wantErr
					},
				})
			},
		}
		drainer := &mockDrainer{}
		worker := NewMissedDailyWorker(store, drainer, WithLogger(newSilentLogger()), WithClock(func() time.Time { return fixedNow }))
		if err := worker.Tick(context.Background()); !errors.Is(err, wantErr) {
			t.Fatalf("error = %v, want errors.Is(wantErr)", err)
		}
		if drainer.calls != 0 {
			t.Errorf("Drain calls = %d, want 0", drainer.calls)
		}
	})

	t.Run("SkipPendingDaily error", func(t *testing.T) {
		wantErr := errors.New("skip write failed")
		store := &mockStore{
			withTx: func(ctx context.Context, fn func(Tx) error) error {
				return fn(&mockTx{
					listPendingExpiredDailies: func(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error) {
						return []database.ListPendingExpiredDailiesRow{{ID: pgUUID(dailyID), UserID: pgUUID(userID), DueDate: pgtype.Timestamptz{Time: fixedNow.Add(-time.Hour), Valid: true}}}, nil
					},
					isUserInSafeOrbitAt: func(context.Context, pgtype.UUID, time.Time) (bool, error) {
						return true, nil
					},
					skipPendingDaily: func(context.Context, database.ListPendingExpiredDailiesRow, time.Time) error {
						return wantErr
					},
				})
			},
		}
		drainer := &mockDrainer{}
		worker := NewMissedDailyWorker(store, drainer, WithLogger(newSilentLogger()), WithClock(func() time.Time { return fixedNow }))
		if err := worker.Tick(context.Background()); !errors.Is(err, wantErr) {
			t.Fatalf("error = %v, want errors.Is(wantErr)", err)
		}
		if drainer.calls != 0 {
			t.Errorf("Drain calls = %d, want 0", drainer.calls)
		}
	})
}
