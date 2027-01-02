package expedition

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

const (
	StatusFundingPending  = "FUNDING_PENDING"
	StatusFundingRejected = "FUNDING_REJECTED"
	StatusInFlight        = "IN_FLIGHT"
	StatusResolved        = "RESOLVED"
	StatusFailed          = "FAILED"

	expeditionLength = 7 * 24 * time.Hour
	jitterRange      = 12 * time.Hour
)

var (
	ErrInvalidMaterials      = errors.New("materials invested must be positive")
	ErrInsufficientMaterials = errors.New("insufficient materials")
	ErrAlreadyActive         = errors.New("expedition already active")
	ErrCooldown              = errors.New("expedition cooldown active")
	// ErrShipStateNotReady signals the player's ship cache has not been
	// provisioned yet. It is a retryable, service-specific readiness outcome.
	ErrShipStateNotReady = errors.New("ship state not ready")
)

// launchBlockerError maps a launch evaluation blocker onto the sentinel error
// launch reports. BlockerNone maps to nil.
func launchBlockerError(blocker Blocker) error {
	switch blocker {
	case BlockerInsufficientMaterials:
		return ErrInsufficientMaterials
	case BlockerAlreadyActive:
		return ErrAlreadyActive
	case BlockerCooldown:
		return ErrCooldown
	default:
		return nil
	}
}

// TxStarter abstracts opening the transaction that atomically creates an
// expedition and its outbox event.
type TxStarter interface {
	Begin(context.Context) (pgx.Tx, error)
}

// LaunchStore is the database surface required by the expedition launch lifecycle.
type LaunchStore interface {
	GetShipCache(context.Context, pgtype.UUID) (database.UserShipStateCache, error)
	GetCurrentByUser(context.Context, pgtype.UUID) (database.Expedition, error)
	GetLastResolveAt(context.Context, pgtype.UUID) (pgtype.Timestamptz, error)
	InsertExpedition(context.Context, database.InsertExpeditionParams) (database.Expedition, error)
	InsertOutbox(context.Context, database.InsertOutboxParams) error
}

// LaunchInput contains the user-controlled expedition investment.
type LaunchInput struct {
	MaterialsInvested int32
	RequestID         string
}

// Launcher creates expeditions while enforcing launch invariants.
type Launcher interface {
	Launch(context.Context, uuid.UUID, LaunchInput) (Record, error)
}

// ManagerOption configures deterministic expedition lifecycle dependencies.
type ManagerOption func(*manager)

// WithClock overrides the launch clock.
func WithClock(now func() time.Time) ManagerOption {
	return func(manager *manager) {
		if now != nil {
			manager.now = now
		}
	}
}

// DefaultLaunchJitter returns a uniform travel-window jitter in [-12h, +12h].
func DefaultLaunchJitter() time.Duration {
	return time.Duration(rand.Int64N(int64(2*jitterRange)+1)) - jitterRange
}

// ComputeResolveAt anchors the 7-day travel window at funding confirmation time.
func ComputeResolveAt(confirmedAt time.Time, jitter time.Duration) time.Time {
	return confirmedAt.UTC().Add(expeditionLength + jitter)
}

func (manager *manager) Launch(ctx context.Context, userID uuid.UUID, input LaunchInput) (Record, error) {
	if input.MaterialsInvested <= 0 {
		return Record{}, ErrInvalidMaterials
	}

	tx, err := manager.txStarter.Begin(ctx)
	if err != nil {
		return Record{}, fmt.Errorf("begin launch transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := manager.launchStoreFactory(tx)
	pgUserID := pgUUID(userID)
	ship, err := store.GetShipCache(ctx, pgUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return Record{}, ErrShipStateNotReady
	}
	if err != nil {
		return Record{}, fmt.Errorf("get ship cache: %w", err)
	}

	active := false
	if _, err := store.GetCurrentByUser(ctx, pgUserID); err == nil {
		active = true
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Record{}, fmt.Errorf("get current expedition: %w", err)
	}

	now := manager.now().UTC()
	var lastResolveAt *time.Time
	switch last, err := store.GetLastResolveAt(ctx, pgUserID); {
	case err == nil:
		if last.Valid {
			resolvedAt := last.Time
			lastResolveAt = &resolvedAt
		}
	case errors.Is(err, pgx.ErrNoRows):
	default:
		return Record{}, fmt.Errorf("get last expedition resolve time: %w", err)
	}

	evaluation := evaluateLaunch(input.MaterialsInvested, ship, active, lastResolveAt, now)
	if err := launchBlockerError(evaluation.blocker); err != nil {
		return Record{}, err
	}

	successChance := evaluation.successChance
	row, err := store.InsertExpedition(ctx, database.InsertExpeditionParams{
		UserID:            pgUserID,
		MaterialsInvested: input.MaterialsInvested,
		SuccessChance:     successChance,
		ResolveAt:         pgtype.Timestamptz{Valid: false},
		Status:            StatusFundingPending,
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.ConstraintName == "expeditions_current_idx" {
			return Record{}, ErrAlreadyActive
		}
		return Record{}, fmt.Errorf("insert expedition: %w", err)
	}

	payload, err := json.Marshal(events.ExpeditionFundingRequested{
		Version:           events.ExpeditionFundingVersion1,
		ExpeditionID:      uuid.UUID(row.ID.Bytes).String(),
		UserID:            userID.String(),
		MaterialsInvested: int(input.MaterialsInvested),
	})
	if err != nil {
		return Record{}, fmt.Errorf("marshal expedition funding requested event: %w", err)
	}
	traceparent, tracestate := telemetry.InjectTraceContext(ctx)
	if err := store.InsertOutbox(ctx, database.InsertOutboxParams{
		EventID:     pgUUID(uuid.New()),
		EventType:   events.ExpeditionFundingRequestedEventType,
		Payload:     payload,
		RequestID:   pgtype.Text{String: input.RequestID, Valid: input.RequestID != ""},
		Traceparent: pgtype.Text{String: traceparent, Valid: traceparent != ""},
		Tracestate:  pgtype.Text{String: tracestate, Valid: tracestate != ""},
	}); err != nil {
		return Record{}, fmt.Errorf("insert expedition funding requested outbox event: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Record{}, fmt.Errorf("commit launch transaction: %w", err)
	}
	return recordFromDatabase(row), nil
}

var _ Launcher = (*manager)(nil)
