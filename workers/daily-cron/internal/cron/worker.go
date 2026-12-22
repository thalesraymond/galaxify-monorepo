package cron

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"

	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
	"github.com/thalesraymond/galaxify-monorepo/workers/daily-cron/internal/database"
)

const (
	dailyMissedEventType = "daily.missed"
	drainBatchSize       = 50
)

// Drainer publishes bounded batches of staged outbox events.
type Drainer interface {
	Drain(ctx context.Context, maxRows int32)
}

// Worker scans for pending dailies whose due_date has passed, marks them
// MISSED, and stages a daily.missed event in the same transaction. The staged
// events are published by the shared outbox drainer, giving at-least-once
// delivery (ADR-0004).
type Worker struct {
	store     Store
	drainer   Drainer
	batchSize int32
	logger    *slog.Logger
	now       func() time.Time
}

// NewMissedDailyWorker creates a Worker that marks expired pending dailies as
// MISSED and stages daily.missed events in the outbox.
func NewMissedDailyWorker(store Store, drainer Drainer, opts ...WorkerOption) *Worker {
	w := &Worker{
		store:     store,
		drainer:   drainer,
		batchSize: 500,
		logger:    slog.Default(),
		now:       time.Now,
	}
	for _, opt := range opts {
		opt(w)
	}
	return w
}

// WorkerOption configures a Worker.
type WorkerOption func(*Worker)

// WithBatchSize sets the batch size for each SELECT ... FOR UPDATE SKIP LOCKED.
func WithBatchSize(size int32) WorkerOption {
	return func(w *Worker) {
		w.batchSize = size
	}
}

// WithLogger sets the logger used by the worker.
func WithLogger(logger *slog.Logger) WorkerOption {
	return func(w *Worker) {
		w.logger = logger
	}
}

// WithClock sets the clock function used to determine the current UTC time.
// Useful in tests.
func WithClock(now func() time.Time) WorkerOption {
	return func(w *Worker) {
		w.now = now
	}
}

type markBatchStats struct {
	missed  int
	skipped int
}

func (s markBatchStats) total() int {
	return s.missed + s.skipped
}

// Tick runs one full mark and rollover cycle:
// 1. Expired Pending Sweep: finds expired PENDING dailies, evaluates each
// occurrence's due_date against Safe Orbit intervals (recording SKIPPED with no
// outbox event when paused, or MISSED with a daily.missed event otherwise), and
// snaps due_date forward to the next cycle.
// 2. Completed Reset Sweep: finds expired COMPLETED dailies, resets status to
// PENDING, and advances due_date by 1 day.
func (w *Worker) Tick(ctx context.Context) error {
	now := w.now().UTC()
	for {
		stats, err := w.markBatch(ctx, now)
		if err != nil {
			return fmt.Errorf("mark missed batch: %w", err)
		}
		if stats.total() == 0 {
			break
		}
		w.logger.Info("processed expired pending dailies", "missed", stats.missed, "skipped", stats.skipped)
		if stats.missed > 0 {
			w.drainer.Drain(ctx, drainBatchSize)
		}
	}

	for {
		resetCount, err := w.resetCompletedBatch(ctx, now)
		if err != nil {
			return fmt.Errorf("reset completed batch: %w", err)
		}
		if resetCount == 0 {
			break
		}
		w.logger.Info("reset completed dailies", "count", resetCount)
	}

	return nil
}

// markBatch atomically resolves up to batchSize pending expired dailies inside
// a single transaction: occurrences whose due_date falls inside a Safe Orbit
// interval [starts_at, ends_at) are recorded as SKIPPED with no hull damage or
// outbox event; all other occurrences are recorded as MISSED and stage a
// daily.missed outbox event. Both paths snap due_date forward past now.
func (w *Worker) markBatch(ctx context.Context, now time.Time) (markBatchStats, error) {
	var stats markBatchStats
	err := w.store.WithTx(ctx, func(tx Tx) error {
		dailies, err := tx.ListPendingExpiredDailies(ctx, now, w.batchSize)
		if err != nil {
			return err
		}
		if len(dailies) == 0 {
			return nil
		}

		for _, daily := range dailies {
			itemCtx, span := otel.Tracer("galaxify/daily-cron").Start(ctx, "daily.rollover")
			inSafeOrbit, err := tx.IsUserInSafeOrbitAt(itemCtx, daily.UserID, daily.DueDate.Time)
			if err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				span.End()
				return err
			}
			if inSafeOrbit {
				if err := tx.SkipPendingDaily(itemCtx, daily, now); err != nil {
					span.RecordError(err)
					span.SetStatus(codes.Error, err.Error())
					span.End()
					return err
				}
				stats.skipped++
				span.End()
				continue
			}

			damage, err := tx.GetDamageAmount(itemCtx, daily.Difficulty)
			if err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				span.End()
				return err
			}
			if err := tx.RollOverPendingDaily(itemCtx, daily, now); err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				span.End()
				return err
			}
			payload, err := json.Marshal(events.DailyMissed{
				Version:      1,
				UserID:       sharedhttp.UUIDToString(daily.UserID),
				DailyID:      sharedhttp.UUIDToString(daily.ID),
				DamageAmount: int(damage),
			})
			if err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				span.End()
				return fmt.Errorf("marshal daily.missed event: %w", err)
			}
			traceparent, tracestate := telemetry.InjectTraceContext(itemCtx)
			if err := tx.InsertOutbox(itemCtx, database.InsertOutboxParams{
				EventID:     pgtype.UUID{Bytes: uuid.New(), Valid: true},
				EventType:   dailyMissedEventType,
				Payload:     payload,
				Traceparent: pgtype.Text{String: traceparent, Valid: traceparent != ""},
				Tracestate:  pgtype.Text{String: tracestate, Valid: tracestate != ""},
			}); err != nil {
				span.RecordError(err)
				span.SetStatus(codes.Error, err.Error())
				span.End()
				return err
			}
			stats.missed++
			span.End()
		}

		return nil
	})
	if err != nil {
		return markBatchStats{}, err
	}
	return stats, nil
}

// resetCompletedBatch resets up to batchSize expired completed dailies to PENDING
// and advances due_date by 1 day inside a single transaction.
func (w *Worker) resetCompletedBatch(ctx context.Context, now time.Time) (int, error) {
	var count int
	err := w.store.WithTx(ctx, func(tx Tx) error {
		dailies, err := tx.ListCompletedExpiredDailies(ctx, now, w.batchSize)
		if err != nil {
			return err
		}
		if len(dailies) == 0 {
			return nil
		}

		for _, daily := range dailies {
			if err := tx.ResetCompletedDaily(ctx, daily, now); err != nil {
				return err
			}
		}

		count = len(dailies)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}
