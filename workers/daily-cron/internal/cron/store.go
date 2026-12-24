package cron

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/thalesraymond/galaxify-monorepo/pkg/timestamptz"
	"github.com/thalesraymond/galaxify-monorepo/workers/daily-cron/internal/database"
)

const (
	dailyStatusMissed  = "MISSED"
	dailyStatusSkipped = "SKIPPED"
)

// Tx is the database surface used inside a missed-daily transaction.
type Tx interface {
	ListPendingExpiredDailies(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error)
	IsUserInSafeOrbitAt(ctx context.Context, userID pgtype.UUID, dueDate time.Time) (bool, error)
	GetDamageAmount(ctx context.Context, difficulty string) (int32, error)
	RollOverPendingDaily(ctx context.Context, daily database.ListPendingExpiredDailiesRow, now time.Time) error
	SkipPendingDaily(ctx context.Context, daily database.ListPendingExpiredDailiesRow, now time.Time) error
	ListCompletedExpiredDailies(ctx context.Context, before time.Time, limit int32) ([]database.ListCompletedExpiredDailiesRow, error)
	ResetCompletedDaily(ctx context.Context, daily database.ListCompletedExpiredDailiesRow, now time.Time) error
	InsertOutbox(ctx context.Context, arg database.InsertOutboxParams) error
}

// Store abstracts transaction management for the worker.
type Store interface {
	WithTx(ctx context.Context, fn func(Tx) error) error
}

// Pool is the subset of *pgxpool.Pool the worker needs.
type Pool interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// PgStore is a Store backed by a pgx connection pool.
type PgStore struct {
	pool Pool
}

// NewPgStore creates a PgStore.
func NewPgStore(pool Pool) *PgStore {
	return &PgStore{pool: pool}
}

// WithTx begins a transaction, runs fn, and commits or rolls back.
func (s *PgStore) WithTx(ctx context.Context, fn func(Tx) error) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := fn(&pgTx{q: database.New(tx)}); err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}
	return nil
}

type pgTx struct {
	q *database.Queries
}

func (t *pgTx) ListPendingExpiredDailies(ctx context.Context, before time.Time, limit int32) ([]database.ListPendingExpiredDailiesRow, error) {
	rows, err := t.q.ListPendingExpiredDailies(ctx, database.ListPendingExpiredDailiesParams{
		Before:    timestamptz.FromTime(before),
		BatchSize: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("list pending expired dailies: %w", err)
	}
	return rows, nil
}

func (t *pgTx) IsUserInSafeOrbitAt(ctx context.Context, userID pgtype.UUID, dueDate time.Time) (bool, error) {
	active, err := t.q.IsUserInSafeOrbitAt(ctx, database.IsUserInSafeOrbitAtParams{
		UserID:  userID,
		DueDate: timestamptz.FromTime(dueDate),
	})
	if err != nil {
		return false, fmt.Errorf("check safe orbit for user %v: %w", userID, err)
	}
	return active, nil
}

func (t *pgTx) GetDamageAmount(ctx context.Context, difficulty string) (int32, error) {
	damage, err := t.q.GetDamageAmount(ctx, difficulty)
	if err != nil {
		return 0, fmt.Errorf("get damage amount for %q: %w", difficulty, err)
	}
	return damage, nil
}

func (t *pgTx) RollOverPendingDaily(ctx context.Context, daily database.ListPendingExpiredDailiesRow, now time.Time) error {
	return t.archiveAndRollOverPendingDaily(ctx, daily, now, dailyStatusMissed, timestamptz.FromTime(now))
}

func (t *pgTx) SkipPendingDaily(ctx context.Context, daily database.ListPendingExpiredDailiesRow, now time.Time) error {
	return t.archiveAndRollOverPendingDaily(ctx, daily, now, dailyStatusSkipped, pgtype.Timestamptz{Valid: false})
}

func (t *pgTx) archiveAndRollOverPendingDaily(ctx context.Context, daily database.ListPendingExpiredDailiesRow, now time.Time, status string, missedAt pgtype.Timestamptz) error {
	nowTz := timestamptz.FromTime(now)
	if err := t.q.CreateDailyHistory(ctx, database.CreateDailyHistoryParams{
		DailyID:     daily.ID,
		UserID:      daily.UserID,
		Title:       daily.Title,
		Description: daily.Description,
		Difficulty:  daily.Difficulty,
		DueDate:     daily.DueDate,
		TimeZone:    daily.TimeZone,
		Status:      status,
		MissedAt:    missedAt,
	}); err != nil {
		return fmt.Errorf("create daily history for %v: %w", daily.ID, err)
	}
	nextDueDate, err := nextDailyDueDate(daily.DueDate.Time, now, daily.TimeZone)
	if err != nil {
		return err
	}
	if err := t.q.RollOverPendingDaily(ctx, database.RollOverPendingDailyParams{
		DueDate: timestamptz.FromTime(nextDueDate),
		Now:     nowTz,
		ID:      daily.ID,
	}); err != nil {
		return fmt.Errorf("roll over pending daily %v: %w", daily.ID, err)
	}
	return nil
}

func (t *pgTx) ListCompletedExpiredDailies(ctx context.Context, before time.Time, limit int32) ([]database.ListCompletedExpiredDailiesRow, error) {
	rows, err := t.q.ListCompletedExpiredDailies(ctx, database.ListCompletedExpiredDailiesParams{
		Before:    timestamptz.FromTime(before),
		BatchSize: limit,
	})
	if err != nil {
		return nil, fmt.Errorf("list completed expired dailies: %w", err)
	}
	return rows, nil
}

func (t *pgTx) ResetCompletedDaily(ctx context.Context, daily database.ListCompletedExpiredDailiesRow, now time.Time) error {
	nextDueDate, err := nextDailyDueDate(daily.DueDate.Time, now, daily.TimeZone)
	if err != nil {
		return err
	}
	if err := t.q.ResetCompletedDaily(ctx, database.ResetCompletedDailyParams{
		DueDate: timestamptz.FromTime(nextDueDate),
		Now:     timestamptz.FromTime(now),
		ID:      daily.ID,
	}); err != nil {
		return fmt.Errorf("reset completed daily %v: %w", daily.ID, err)
	}
	return nil
}

func (t *pgTx) InsertOutbox(ctx context.Context, arg database.InsertOutboxParams) error {
	if err := t.q.InsertOutbox(ctx, arg); err != nil {
		return fmt.Errorf("insert %q outbox event: %w", arg.EventType, err)
	}
	return nil
}
