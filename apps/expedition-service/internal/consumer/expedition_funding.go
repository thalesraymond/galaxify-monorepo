package consumer

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/expedition"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

type fundingConfirmConfig struct {
	now    func() time.Time
	jitter func() time.Duration
}

// FundingConfirmOption configures deterministic confirmation timing in tests.
type FundingConfirmOption func(*fundingConfirmConfig)

// WithFundingClock overrides the confirmation timestamp clock.
func WithFundingClock(now func() time.Time) FundingConfirmOption {
	return func(cfg *fundingConfirmConfig) {
		if now != nil {
			cfg.now = now
		}
	}
}

// WithFundingJitter overrides resolve-time jitter generation on confirmation.
func WithFundingJitter(jitter func() time.Duration) FundingConfirmOption {
	return func(cfg *fundingConfirmConfig) {
		if jitter != nil {
			cfg.jitter = jitter
		}
	}
}

// HandleExpeditionFundingConfirmed transitions a FUNDING_PENDING expedition to
// IN_FLIGHT using the event's authoritative hull_health to recompute
// success_chance and anchoring resolve_at at confirmation time. It never
// mutates user_ship_state_cache (owned exclusively by ship.status_updated).
func HandleExpeditionFundingConfirmed(
	ctx context.Context,
	tx pgx.Tx,
	_ events.Envelope,
	data events.ExpeditionFundingConfirmed,
	opts ...FundingConfirmOption,
) error {
	if data.Version != events.ExpeditionFundingVersion1 {
		return events.NonRetryable(fmt.Errorf("unsupported expedition.funding_confirmed version %d", data.Version))
	}
	expeditionID, userID, materialsInvested, err := validateFundingIdentity(data.ExpeditionID, data.UserID, data.MaterialsInvested)
	if err != nil {
		return err
	}
	if data.HullHealth < 0 || data.HullHealth > 100 {
		return events.NonRetryable(fmt.Errorf("invalid hull_health %d", data.HullHealth))
	}
	if data.MaterialsBalance < 0 || data.MaterialsBalance > math.MaxInt32 {
		return events.NonRetryable(fmt.Errorf("invalid materials_balance %d", data.MaterialsBalance))
	}

	cfg := fundingConfirmConfig{
		now:    time.Now,
		jitter: expedition.DefaultLaunchJitter,
	}
	for _, opt := range opts {
		opt(&cfg)
	}

	canonicalExpeditionID := uuid.UUID(expeditionID.Bytes).String()
	q := database.New(tx)
	row, err := lockAndCheckFundingRow(ctx, q, expeditionID, userID, materialsInvested, canonicalExpeditionID)
	if err != nil {
		return err
	}

	switch row.Status {
	case expedition.StatusFundingPending:
		successChance := expedition.CalculateSuccessChance(row.MaterialsInvested, int32(data.HullHealth))
		resolveAt := expedition.ComputeResolveAt(cfg.now(), cfg.jitter())
		if _, err := q.ConfirmFunding(ctx, database.ConfirmFundingParams{
			ID:            expeditionID,
			SuccessChance: successChance,
			ResolveAt:     pgtype.Timestamptz{Time: resolveAt, Valid: true},
		}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return events.NonRetryable(fmt.Errorf("expedition %s is no longer FUNDING_PENDING: %w", canonicalExpeditionID, err))
			}
			return fmt.Errorf("confirm expedition funding: %w", err)
		}
		return nil
	case expedition.StatusInFlight, expedition.StatusResolved, expedition.StatusFailed:
		// Duplicate/late confirmation for an already-confirmed expedition.
		return nil
	case expedition.StatusFundingRejected:
		return events.NonRetryable(fmt.Errorf("funding conflict: cannot confirm expedition %s in status %s", canonicalExpeditionID, row.Status))
	default:
		return events.NonRetryable(fmt.Errorf("unexpected expedition status %q for expedition %s", row.Status, canonicalExpeditionID))
	}
}

// HandleExpeditionFundingRejected transitions a FUNDING_PENDING expedition to
// FUNDING_REJECTED while leaving resolve_at NULL and provisional success_chance
// intact.
func HandleExpeditionFundingRejected(
	ctx context.Context,
	tx pgx.Tx,
	_ events.Envelope,
	data events.ExpeditionFundingRejected,
) error {
	if data.Version != events.ExpeditionFundingVersion1 {
		return events.NonRetryable(fmt.Errorf("unsupported expedition.funding_rejected version %d", data.Version))
	}
	expeditionID, userID, materialsInvested, err := validateFundingIdentity(data.ExpeditionID, data.UserID, data.MaterialsInvested)
	if err != nil {
		return err
	}
	if data.Reason != events.ExpeditionFundingRejectReasonInsufficientMaterials {
		return events.NonRetryable(fmt.Errorf("unsupported expedition.funding_rejected reason %q", data.Reason))
	}

	canonicalExpeditionID := uuid.UUID(expeditionID.Bytes).String()
	q := database.New(tx)
	row, err := lockAndCheckFundingRow(ctx, q, expeditionID, userID, materialsInvested, canonicalExpeditionID)
	if err != nil {
		return err
	}

	switch row.Status {
	case expedition.StatusFundingPending:
		if _, err := q.RejectFunding(ctx, expeditionID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return events.NonRetryable(fmt.Errorf("expedition %s is no longer FUNDING_PENDING: %w", canonicalExpeditionID, err))
			}
			return fmt.Errorf("reject expedition funding: %w", err)
		}
		return nil
	case expedition.StatusFundingRejected:
		// Duplicate/late rejection for an already-rejected expedition.
		return nil
	case expedition.StatusInFlight, expedition.StatusResolved, expedition.StatusFailed:
		return events.NonRetryable(fmt.Errorf("funding conflict: cannot reject expedition %s in status %s", canonicalExpeditionID, row.Status))
	default:
		return events.NonRetryable(fmt.Errorf("unexpected expedition status %q for expedition %s", row.Status, canonicalExpeditionID))
	}
}

// NewExpeditionFundingConfirmedHandler creates an idempotent HandlerFunc for
// expedition.funding_confirmed events.
func NewExpeditionFundingConfirmedHandler(
	pool events.TxStarter,
	storeFactory func(tx pgx.Tx) events.IdempotencyStore,
	opts ...events.ConsumerOption,
) events.HandlerFunc {
	return events.NewIdempotentHandler(
		pool,
		storeFactory,
		func(ctx context.Context, tx pgx.Tx, env events.Envelope, data events.ExpeditionFundingConfirmed) error {
			return HandleExpeditionFundingConfirmed(ctx, tx, env, data)
		},
		opts...,
	)
}

// NewExpeditionFundingRejectedHandler creates an idempotent HandlerFunc for
// expedition.funding_rejected events.
func NewExpeditionFundingRejectedHandler(
	pool events.TxStarter,
	storeFactory func(tx pgx.Tx) events.IdempotencyStore,
	opts ...events.ConsumerOption,
) events.HandlerFunc {
	return events.NewIdempotentHandler(
		pool,
		storeFactory,
		HandleExpeditionFundingRejected,
		opts...,
	)
}

func validateFundingIdentity(rawExpeditionID, rawUserID string, rawMaterials int) (pgtype.UUID, pgtype.UUID, int32, error) {
	expeditionID, err := sharedhttp.ParseUUID(rawExpeditionID)
	if err != nil {
		return pgtype.UUID{}, pgtype.UUID{}, 0, events.NonRetryable(fmt.Errorf("invalid expedition_id %q: %w", rawExpeditionID, err))
	}
	userID, err := sharedhttp.ParseUUID(rawUserID)
	if err != nil {
		return pgtype.UUID{}, pgtype.UUID{}, 0, events.NonRetryable(fmt.Errorf("invalid user_id %q: %w", rawUserID, err))
	}
	if rawMaterials <= 0 || rawMaterials > math.MaxInt32 {
		return pgtype.UUID{}, pgtype.UUID{}, 0, events.NonRetryable(fmt.Errorf("invalid materials_invested %d: must be between 1 and %d", rawMaterials, math.MaxInt32))
	}
	return expeditionID, userID, int32(rawMaterials), nil
}

func lockAndCheckFundingRow(
	ctx context.Context,
	q *database.Queries,
	expeditionID, userID pgtype.UUID,
	materialsInvested int32,
	canonicalExpeditionID string,
) (database.Expedition, error) {
	row, err := q.GetForUpdateByID(ctx, expeditionID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return database.Expedition{}, events.NonRetryable(fmt.Errorf("unknown expedition_id %s: %w", canonicalExpeditionID, err))
		}
		return database.Expedition{}, fmt.Errorf("lock expedition %s for funding: %w", canonicalExpeditionID, err)
	}
	if row.UserID != userID {
		return database.Expedition{}, events.NonRetryable(fmt.Errorf("user_id mismatch for expedition_id %s", canonicalExpeditionID))
	}
	if row.MaterialsInvested != materialsInvested {
		return database.Expedition{}, events.NonRetryable(fmt.Errorf("materials_invested mismatch for expedition_id %s: got %d, want %d", canonicalExpeditionID, materialsInvested, row.MaterialsInvested))
	}
	return row, nil
}
