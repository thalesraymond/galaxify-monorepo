package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/ship-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

const shipStatusUpdatedEventType = "ship.status_updated"

// HandleDailyCompleted adds earned materials and stages the resulting ship state.
func HandleDailyCompleted(
	ctx context.Context,
	tx pgx.Tx,
	_ events.Envelope,
	data events.DailyCompleted,
) error {
	userID, err := sharedhttp.ParseUUID(data.UserID)
	if err != nil {
		return fmt.Errorf("invalid user_id %q: %w", data.UserID, err)
	}

	ship, err := database.New(tx).AddMaterials(ctx, database.AddMaterialsParams{
		UserID:           userID,
		MaterialsBalance: int32(data.RewardMaterials),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return events.Retryable(fmt.Errorf("add materials (ship not provisioned yet): %w", err))
		}
		return fmt.Errorf("add materials: %w", err)
	}

	if err := stageShipStatus(ctx, tx, data.UserID, ship); err != nil {
		return err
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
		func(ctx context.Context, tx pgx.Tx, env events.Envelope, data events.DailyCompleted) error {
			return HandleDailyCompleted(ctx, tx, env, data)
		},
		opts...,
	)
}

// stageShipStatus inserts the ship.status_updated event into the outbox in the
// same transaction as the ship mutation. The shared drainer publishes it after
// the transaction commits.
func stageShipStatus(ctx context.Context, tx pgx.Tx, userID string, ship database.Ship) error {
	payload, err := json.Marshal(events.ShipStatusUpdated{
		Version:          events.ShipStatusUpdatedVersion2,
		UserID:           userID,
		HullHealth:       int(ship.HullHealth),
		MaterialsBalance: int(ship.MaterialsBalance),
		Revision:         ship.Revision,
	})
	if err != nil {
		return fmt.Errorf("marshal ship status: %w", err)
	}
	requestID := sharedhttp.RequestIDFromContext(ctx)
	traceparent, tracestate := telemetry.InjectTraceContext(ctx)
	if err := database.New(tx).InsertOutbox(ctx, database.InsertOutboxParams{
		EventID:     pgtype.UUID{Bytes: uuid.New(), Valid: true},
		EventType:   shipStatusUpdatedEventType,
		Payload:     payload,
		RequestID:   pgtype.Text{String: requestID, Valid: requestID != ""},
		Traceparent: pgtype.Text{String: traceparent, Valid: traceparent != ""},
		Tracestate:  pgtype.Text{String: tracestate, Valid: tracestate != ""},
	}); err != nil {
		return fmt.Errorf("insert ship status outbox event: %w", err)
	}
	return nil
}
