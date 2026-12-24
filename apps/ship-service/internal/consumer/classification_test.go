package consumer_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/thalesraymond/galaxify-monorepo/apps/ship-service/internal/consumer"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
)

func TestShipConsumerErrorClassification(t *testing.T) {
	validUserID := uuid.New().String()

	t.Run("missing ship pgx.ErrNoRows is retryable across all ship-mutating consumers", func(t *testing.T) {
		tx := &shipMutationTx{row: fakeRow{scanErr: pgx.ErrNoRows}}

		if err := consumer.HandleDailyCompleted(t.Context(), tx, newTestConsumerEnvelope("daily.completed"), events.DailyCompleted{
			Version: 1, UserID: validUserID, RewardMaterials: 5,
		}); !events.IsRetryable(err) {
			t.Errorf("HandleDailyCompleted(ErrNoRows) IsRetryable = false, want true (err=%v)", err)
		}

		if err := consumer.HandleDailyMissed(t.Context(), tx, newTestConsumerEnvelope("daily.missed"), events.DailyMissed{
			Version: 1, UserID: validUserID, DamageAmount: 5,
		}); !events.IsRetryable(err) {
			t.Errorf("HandleDailyMissed(ErrNoRows) IsRetryable = false, want true (err=%v)", err)
		}

		if err := consumer.HandleExpeditionLaunched(t.Context(), tx, newTestConsumerEnvelope("expedition.launched"), events.ExpeditionLaunched{
			Version: 1, UserID: validUserID, MaterialsInvested: 10,
		}); !events.IsRetryable(err) {
			t.Errorf("HandleExpeditionLaunched(ErrNoRows) IsRetryable = false, want true (err=%v)", err)
		}

		if err := consumer.HandleExpeditionCompleted(t.Context(), tx, newTestConsumerEnvelope("expedition.completed"), events.ExpeditionCompleted{
			Version: 1, UserID: validUserID, Outcome: "SUCCESS", MaterialsReward: 10,
		}); !events.IsRetryable(err) {
			t.Errorf("HandleExpeditionCompleted(ErrNoRows) IsRetryable = false, want true (err=%v)", err)
		}

		fundingTx := &fundingFakeTx{lockErr: pgx.ErrNoRows}
		if err := consumer.HandleExpeditionFundingRequested(t.Context(), fundingTx, newTestConsumerEnvelope(events.ExpeditionFundingRequestedEventType), events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: uuid.New().String(), UserID: validUserID, MaterialsInvested: 10,
		}); !events.IsRetryable(err) {
			t.Errorf("HandleExpeditionFundingRequested(ErrNoRows) IsRetryable = false, want true (err=%v)", err)
		}
	})

	t.Run("invalid UUID, invalid outcome, and 23514 constraint violation remain non-retryable", func(t *testing.T) {
		txOK := &shipMutationTx{}
		if err := consumer.HandleDailyCompleted(t.Context(), txOK, newTestConsumerEnvelope("daily.completed"), events.DailyCompleted{
			Version: 1, UserID: "not-a-uuid",
		}); err == nil || events.IsRetryable(err) {
			t.Errorf("HandleDailyCompleted(bad uuid) = %v, want non-retryable error", err)
		}

		if err := consumer.HandleExpeditionCompleted(t.Context(), txOK, newTestConsumerEnvelope("expedition.completed"), events.ExpeditionCompleted{
			Version: 1, UserID: validUserID, Outcome: "INVALID",
		}); err == nil || events.IsRetryable(err) {
			t.Errorf("HandleExpeditionCompleted(invalid outcome) = %v, want non-retryable error", err)
		}

		fundingTx := &fundingFakeTx{}
		if err := consumer.HandleExpeditionFundingRequested(t.Context(), fundingTx, newTestConsumerEnvelope(events.ExpeditionFundingRequestedEventType), events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: "not-a-uuid", UserID: validUserID, MaterialsInvested: 10,
		}); err == nil || events.IsRetryable(err) {
			t.Errorf("HandleExpeditionFundingRequested(bad expedition_id) = %v, want non-retryable error", err)
		}

		txConstraint := &shipMutationTx{row: fakeRow{scanErr: &pgconn.PgError{Code: "23514", Message: "materials_balance >= 0"}}}
		if err := consumer.HandleExpeditionLaunched(t.Context(), txConstraint, newTestConsumerEnvelope("expedition.launched"), events.ExpeditionLaunched{
			Version: 1, UserID: validUserID, MaterialsInvested: 999,
		}); err == nil || events.IsRetryable(err) {
			t.Errorf("HandleExpeditionLaunched(23514) = %v, want non-retryable error", err)
		}
	})
}
