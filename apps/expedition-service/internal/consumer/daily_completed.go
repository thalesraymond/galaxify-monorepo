package consumer

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/fleet"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

// HandleDailyCompleted attributes an eligible daily.completed event to the
// player's active Fleet goal using env.OccurredAt and membership-at-completion rules.
// Invalid payloads and non-transient/unmarked errors fail closed (non-retryable -> DLX);
// transient PostgreSQL/network errors are classified as retryable by pkg/events.IsRetryable.
func HandleDailyCompleted(
	ctx context.Context,
	tx pgx.Tx,
	env events.Envelope,
	data events.DailyCompleted,
) error {
	if data.Version != 1 {
		return fmt.Errorf("unsupported daily.completed version %d", data.Version)
	}
	eventPGID, err := sharedhttp.ParseUUID(env.EventId)
	if err != nil {
		return fmt.Errorf("invalid event_id %q: %w", env.EventId, err)
	}
	if env.OccurredAt.IsZero() {
		return fmt.Errorf("missing occurred_at in daily.completed envelope")
	}
	userPGID, err := sharedhttp.ParseUUID(data.UserID)
	if err != nil {
		return fmt.Errorf("invalid user_id %q: %w", data.UserID, err)
	}
	if _, err := sharedhttp.ParseUUID(data.DailyID); err != nil {
		return fmt.Errorf("invalid daily_id %q: %w", data.DailyID, err)
	}

	if _, err := fleet.RecordDailyContribution(
		ctx,
		tx,
		uuid.UUID(userPGID.Bytes),
		uuid.UUID(eventPGID.Bytes),
		env.OccurredAt.UTC(),
	); err != nil {
		return fmt.Errorf("record fleet daily contribution: %w", err)
	}

	return nil
}

// NewDailyCompletedHandler creates an idempotent HandlerFunc for daily.completed events.
func NewDailyCompletedHandler(
	pool events.TxStarter,
	storeFactory func(tx pgx.Tx) events.IdempotencyStore,
	opts ...events.ConsumerOption,
) events.HandlerFunc {
	return events.NewIdempotentHandler(
		pool,
		storeFactory,
		HandleDailyCompleted,
		opts...,
	)
}
