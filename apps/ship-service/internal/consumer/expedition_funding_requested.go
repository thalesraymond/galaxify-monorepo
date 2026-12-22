package consumer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/ship-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

const (
	fundingStatusConfirmed = "CONFIRMED"
	fundingStatusRejected  = "REJECTED"
)

// HandleExpeditionFundingRequested atomically settles an Expedition funding request
// against the Ship's authoritative materials balance and expedition_funding_ledger.
func HandleExpeditionFundingRequested(
	ctx context.Context,
	tx pgx.Tx,
	_ events.Envelope,
	data events.ExpeditionFundingRequested,
) error {
	if data.Version != events.ExpeditionFundingVersion1 {
		return events.NonRetryable(fmt.Errorf("unsupported expedition.funding_requested version %d", data.Version))
	}
	expeditionID, err := sharedhttp.ParseUUID(data.ExpeditionID)
	if err != nil {
		return events.NonRetryable(fmt.Errorf("invalid expedition_id %q: %w", data.ExpeditionID, err))
	}
	userID, err := sharedhttp.ParseUUID(data.UserID)
	if err != nil {
		return events.NonRetryable(fmt.Errorf("invalid user_id %q: %w", data.UserID, err))
	}
	if data.MaterialsInvested <= 0 || data.MaterialsInvested > math.MaxInt32 {
		return events.NonRetryable(fmt.Errorf("invalid materials_invested %d: must be between 1 and %d", data.MaterialsInvested, math.MaxInt32))
	}

	canonicalExpeditionID := uuid.UUID(expeditionID.Bytes).String()
	canonicalUserID := uuid.UUID(userID.Bytes).String()
	materialsInvested := int32(data.MaterialsInvested)
	q := database.New(tx)

	// Fast-path already-settled replays and cross-user conflicts without taking a Ship lock.
	settled, err := checkFundingLedger(ctx, q, expeditionID, userID, materialsInvested, canonicalExpeditionID)
	if err != nil {
		return err
	}
	if settled {
		return nil
	}

	current, err := q.GetByUserForUpdate(ctx, userID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return events.Retryable(fmt.Errorf("lock ship for funding (ship not provisioned yet): %w", err))
		}
		return fmt.Errorf("lock ship for funding: %w", err)
	}

	// Re-check after locking the Ship row so concurrent duplicate deliveries for the
	// same (expedition_id, user_id) with distinct event_ids ack cleanly instead of
	// colliding on expedition_funding_ledger's primary key.
	settled, err = checkFundingLedger(ctx, q, expeditionID, userID, materialsInvested, canonicalExpeditionID)
	if err != nil {
		return err
	}
	if settled {
		return nil
	}

	if current.MaterialsBalance < materialsInvested {
		if err := q.InsertFundingLedger(ctx, database.InsertFundingLedgerParams{
			ExpeditionID:      expeditionID,
			UserID:            userID,
			MaterialsInvested: materialsInvested,
			Status:            fundingStatusRejected,
			HullHealth:        current.HullHealth,
			MaterialsBalance:  current.MaterialsBalance,
		}); err != nil {
			return fmt.Errorf("insert rejected funding ledger: %w", err)
		}
		return stageFundingEvent(ctx, q, events.ExpeditionFundingRejectedEventType, events.ExpeditionFundingRejected{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      canonicalExpeditionID,
			UserID:            canonicalUserID,
			MaterialsInvested: data.MaterialsInvested,
			Reason:            events.ExpeditionFundingRejectReasonInsufficientMaterials,
		})
	}

	updated, err := q.DeductMaterialsIfSufficient(ctx, database.DeductMaterialsIfSufficientParams{
		UserID:           userID,
		MaterialsBalance: materialsInvested,
	})
	if err != nil {
		return fmt.Errorf("deduct materials for expedition funding: %w", err)
	}

	if err := q.InsertFundingLedger(ctx, database.InsertFundingLedgerParams{
		ExpeditionID:      expeditionID,
		UserID:            userID,
		MaterialsInvested: materialsInvested,
		Status:            fundingStatusConfirmed,
		HullHealth:        updated.HullHealth,
		MaterialsBalance:  updated.MaterialsBalance,
	}); err != nil {
		return fmt.Errorf("insert confirmed funding ledger: %w", err)
	}

	if err := stageFundingEvent(ctx, q, events.ExpeditionFundingConfirmedEventType, events.ExpeditionFundingConfirmed{
		Version:           events.ExpeditionFundingVersion1,
		ExpeditionID:      canonicalExpeditionID,
		UserID:            canonicalUserID,
		MaterialsInvested: data.MaterialsInvested,
		HullHealth:        int(updated.HullHealth),
		MaterialsBalance:  int(updated.MaterialsBalance),
	}); err != nil {
		return err
	}

	return stageShipStatus(ctx, tx, canonicalUserID, updated)
}

// NewExpeditionFundingRequestedHandler creates an idempotent HandlerFunc for expedition.funding_requested events.
func NewExpeditionFundingRequestedHandler(
	pool events.TxStarter,
	storeFactory func(tx pgx.Tx) events.IdempotencyStore,
	opts ...events.ConsumerOption,
) events.HandlerFunc {
	return events.NewIdempotentHandler(
		pool,
		storeFactory,
		func(ctx context.Context, tx pgx.Tx, env events.Envelope, data events.ExpeditionFundingRequested) error {
			return HandleExpeditionFundingRequested(ctx, tx, env, data)
		},
		opts...,
	)
}

func checkFundingLedger(
	ctx context.Context,
	q *database.Queries,
	expeditionID pgtype.UUID,
	userID pgtype.UUID,
	materialsInvested int32,
	rawExpeditionID string,
) (bool, error) {
	existing, err := q.GetFundingLedgerByExpedition(ctx, expeditionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("get funding ledger: %w", err)
	}
	if existing.UserID != userID || existing.MaterialsInvested != materialsInvested {
		return false, events.NonRetryable(fmt.Errorf("funding ledger conflict for expedition_id %s", rawExpeditionID))
	}
	return true, nil
}

func stageFundingEvent(ctx context.Context, q *database.Queries, eventType string, event any) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", eventType, err)
	}
	requestID := sharedhttp.RequestIDFromContext(ctx)
	traceparent, tracestate := telemetry.InjectTraceContext(ctx)
	if err := q.InsertOutbox(ctx, database.InsertOutboxParams{
		EventID:     pgtype.UUID{Bytes: uuid.New(), Valid: true},
		EventType:   eventType,
		Payload:     payload,
		RequestID:   pgtype.Text{String: requestID, Valid: requestID != ""},
		Traceparent: pgtype.Text{String: traceparent, Valid: traceparent != ""},
		Tracestate:  pgtype.Text{String: tracestate, Valid: tracestate != ""},
	}); err != nil {
		return fmt.Errorf("insert %s outbox event: %w", eventType, err)
	}
	return nil
}
