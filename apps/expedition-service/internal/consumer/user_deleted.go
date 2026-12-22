package consumer

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/fleet"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

// HandleUserDeleted applies Fleet departure, longest-tenure ownership transfer,
// or last-member disband rules and removes the player's local ship-state cache.
// Invalid payloads and non-transient/unmarked errors fail closed (non-retryable -> DLX);
// transient PostgreSQL/network errors are classified as retryable by pkg/events.IsRetryable,
// and fleet.ErrConcurrentMembershipChange is explicitly wrapped with events.Retryable.
func HandleUserDeleted(
	ctx context.Context,
	tx pgx.Tx,
	_ events.Envelope,
	data events.UserDeleted,
) error {
	if data.Version != 1 {
		return fmt.Errorf("unsupported user.deleted version %d", data.Version)
	}
	userPGID, err := sharedhttp.ParseUUID(data.UserID)
	if err != nil {
		return fmt.Errorf("invalid user_id %q: %w", data.UserID, err)
	}

	if err := fleet.HandleUserDeleted(ctx, tx, uuid.UUID(userPGID.Bytes)); err != nil {
		if errors.Is(err, fleet.ErrConcurrentMembershipChange) {
			return events.Retryable(fmt.Errorf("handle user deleted in fleet: %w", err))
		}
		return fmt.Errorf("handle user deleted in fleet: %w", err)
	}

	if err := database.New(tx).DeleteShipCache(ctx, userPGID); err != nil {
		return fmt.Errorf("delete ship cache: %w", err)
	}

	return nil
}

// NewUserDeletedHandler creates an idempotent HandlerFunc for user.deleted events.
func NewUserDeletedHandler(
	pool events.TxStarter,
	storeFactory func(tx pgx.Tx) events.IdempotencyStore,
	opts ...events.ConsumerOption,
) events.HandlerFunc {
	return events.NewIdempotentHandler(
		pool,
		storeFactory,
		HandleUserDeleted,
		opts...,
	)
}
