package consumer_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/consumer"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
)

func TestHandleExpeditionFundingConfirmed_ValidationErrorsAreNonRetryable(t *testing.T) {
	validExpID := uuid.New().String()
	validUserID := uuid.New().String()
	fixedNow := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		data events.ExpeditionFundingConfirmed
	}{
		{
			name: "unsupported version",
			data: events.ExpeditionFundingConfirmed{
				Version: 2, ExpeditionID: validExpID, UserID: validUserID, MaterialsInvested: 10, HullHealth: 80, MaterialsBalance: 20,
			},
		},
		{
			name: "invalid expedition_id",
			data: events.ExpeditionFundingConfirmed{
				Version: 1, ExpeditionID: "bad-id", UserID: validUserID, MaterialsInvested: 10, HullHealth: 80, MaterialsBalance: 20,
			},
		},
		{
			name: "invalid user_id",
			data: events.ExpeditionFundingConfirmed{
				Version: 1, ExpeditionID: validExpID, UserID: "bad-id", MaterialsInvested: 10, HullHealth: 80, MaterialsBalance: 20,
			},
		},
		{
			name: "zero materials_invested",
			data: events.ExpeditionFundingConfirmed{
				Version: 1, ExpeditionID: validExpID, UserID: validUserID, MaterialsInvested: 0, HullHealth: 80, MaterialsBalance: 20,
			},
		},
		{
			name: "hull_health below zero",
			data: events.ExpeditionFundingConfirmed{
				Version: 1, ExpeditionID: validExpID, UserID: validUserID, MaterialsInvested: 10, HullHealth: -1, MaterialsBalance: 20,
			},
		},
		{
			name: "hull_health above 100",
			data: events.ExpeditionFundingConfirmed{
				Version: 1, ExpeditionID: validExpID, UserID: validUserID, MaterialsInvested: 10, HullHealth: 101, MaterialsBalance: 20,
			},
		},
		{
			name: "negative materials_balance",
			data: events.ExpeditionFundingConfirmed{
				Version: 1, ExpeditionID: validExpID, UserID: validUserID, MaterialsInvested: 10, HullHealth: 80, MaterialsBalance: -1,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := consumer.HandleExpeditionFundingConfirmed(
				t.Context(),
				&fakeTx{},
				events.Envelope{},
				tc.data,
				consumer.WithFundingClock(func() time.Time { return fixedNow }),
				consumer.WithFundingJitter(func() time.Duration { return 0 }),
			)
			if err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
			if events.IsRetryable(err) {
				t.Fatalf("%s: expected non-retryable error, got retryable: %v", tc.name, err)
			}
		})
	}
}

func TestHandleExpeditionFundingRejected_ValidationErrorsAreNonRetryable(t *testing.T) {
	validExpID := uuid.New().String()
	validUserID := uuid.New().String()

	tests := []struct {
		name string
		data events.ExpeditionFundingRejected
	}{
		{
			name: "unsupported version",
			data: events.ExpeditionFundingRejected{
				Version: 2, ExpeditionID: validExpID, UserID: validUserID, MaterialsInvested: 10, Reason: events.ExpeditionFundingRejectReasonInsufficientMaterials,
			},
		},
		{
			name: "invalid expedition_id",
			data: events.ExpeditionFundingRejected{
				Version: 1, ExpeditionID: "bad-id", UserID: validUserID, MaterialsInvested: 10, Reason: events.ExpeditionFundingRejectReasonInsufficientMaterials,
			},
		},
		{
			name: "invalid user_id",
			data: events.ExpeditionFundingRejected{
				Version: 1, ExpeditionID: validExpID, UserID: "bad-id", MaterialsInvested: 10, Reason: events.ExpeditionFundingRejectReasonInsufficientMaterials,
			},
		},
		{
			name: "zero materials_invested",
			data: events.ExpeditionFundingRejected{
				Version: 1, ExpeditionID: validExpID, UserID: validUserID, MaterialsInvested: 0, Reason: events.ExpeditionFundingRejectReasonInsufficientMaterials,
			},
		},
		{
			name: "unsupported reason",
			data: events.ExpeditionFundingRejected{
				Version: 1, ExpeditionID: validExpID, UserID: validUserID, MaterialsInvested: 10, Reason: "OTHER",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := consumer.HandleExpeditionFundingRejected(t.Context(), &fakeTx{}, events.Envelope{}, tc.data)
			if err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
			if events.IsRetryable(err) {
				t.Fatalf("%s: expected non-retryable error, got retryable: %v", tc.name, err)
			}
		})
	}
}
