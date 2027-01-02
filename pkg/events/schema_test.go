package events

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func TestSchemaValidator_ValidFixtures(t *testing.T) {
	v := DefaultSchemaValidator()

	entries, err := os.ReadDir(filepath.Join("testdata", "fixtures", "valid"))
	if err != nil {
		t.Fatalf("read valid fixtures: %v", err)
	}
	if len(entries) != 11 {
		t.Fatalf("expected 11 valid fixtures, got %d", len(entries))
	}

	for _, entry := range entries {
		t.Run(entry.Name(), func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", "fixtures", "valid", entry.Name()))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}

			var env Envelope
			if err := json.Unmarshal(raw, &env); err != nil {
				t.Fatalf("unmarshal envelope: %v", err)
			}
			if !strings.HasPrefix(entry.Name(), env.EventType+".v") {
				t.Fatalf("fixture %s event_type %q mismatch", entry.Name(), env.EventType)
			}

			if err := v.ValidateEnvelope(env.EventType, raw); err != nil {
				t.Fatalf("ValidateEnvelope(%q) failed: %v", env.EventType, err)
			}
			if err := v.ValidatePayload(env.EventType, env.Payload); err != nil {
				t.Fatalf("ValidatePayload(%q) failed: %v", env.EventType, err)
			}
		})
	}
}

func TestSchemaValidator_InvalidFixtures(t *testing.T) {
	v := DefaultSchemaValidator()

	cases := []struct {
		file       string
		routingKey string
	}{
		{"unsupported_envelope_version.json", "user.created"},
		{"unsupported_payload_version.json", "user.created"},
		{"mismatched_event_type.json", "user.created"},
		{"additional_property.json", "daily.completed"},
		{"ship_status_updated_v2_missing_revision.json", "ship.status_updated"},
	}

	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", "fixtures", "invalid", tc.file))
			if err != nil {
				t.Fatalf("read fixture: %v", err)
			}
			if err := v.ValidateEnvelope(tc.routingKey, raw); err == nil {
				t.Fatalf("%s: expected validation error, got nil", tc.file)
			}
		})
	}
}

func TestSchemaValidator_EnvelopeAndPayloadEdgeCases(t *testing.T) {
	v := DefaultSchemaValidator()
	validUserID := "22222222-2222-4222-8222-222222222201"
	validItemID := "33333333-3333-4333-8333-333333333301"

	wrap := func(eventType string, envVersion any, payload string) []byte {
		b, err := json.Marshal(map[string]any{
			"event_id":    "11111111-1111-4111-8111-111111111101",
			"event_type":  eventType,
			"occurred_at": "2026-12-20T12:00:00Z",
			"version":     envVersion,
			"payload":     json.RawMessage(payload),
		})
		if err != nil {
			t.Fatalf("marshal envelope: %v", err)
		}
		return b
	}

	t.Run("rejects malformed and edge-case envelopes", func(t *testing.T) {
		validPayload := `{"version":1,"user_id":"` + validUserID + `"}`
		cases := []struct {
			name       string
			routingKey string
			raw        []byte
		}{
			{"invalid json", "user.deleted", []byte(`{bad`)},
			{"trailing json data", "user.deleted", append(wrap("user.deleted", 1, validPayload), []byte(` {}`)...)},
			{"envelope version 0", "user.deleted", wrap("user.deleted", 0, validPayload)},
			{"envelope version 2", "user.deleted", wrap("user.deleted", 2, validPayload)},
			{"envelope version string", "user.deleted", wrap("user.deleted", "1", validPayload)},
			{"envelope additional property", "user.deleted", []byte(`{"event_id":"11111111-1111-4111-8111-111111111101","event_type":"user.deleted","occurred_at":"2026-12-20T12:00:00Z","version":1,"extra":true,"payload":` + validPayload + `}`)},
			{"envelope missing occurred_at", "user.deleted", []byte(`{"event_id":"11111111-1111-4111-8111-111111111101","event_type":"user.deleted","version":1,"payload":` + validPayload + `}`)},
			{"envelope invalid occurred_at", "user.deleted", []byte(`{"event_id":"11111111-1111-4111-8111-111111111101","event_type":"user.deleted","occurred_at":"not-a-timestamp","version":1,"payload":` + validPayload + `}`)},
			{"envelope invalid event_id", "user.deleted", []byte(`{"event_id":"not-uuid","event_type":"user.deleted","occurred_at":"2026-12-20T12:00:00Z","version":1,"payload":` + validPayload + `}`)},
			{"envelope payload not object", "user.deleted", []byte(`{"event_id":"11111111-1111-4111-8111-111111111101","event_type":"user.deleted","occurred_at":"2026-12-20T12:00:00Z","version":1,"payload":[]}`)},
			{"routing key mismatch", "user.created", wrap("user.deleted", 1, validPayload)},
			{"unknown event type", "unknown.event", wrap("unknown.event", 1, `{"version":1}`)},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := v.ValidateEnvelope(tc.routingKey, tc.raw); err == nil {
					t.Errorf("%s: expected error, got nil", tc.name)
				}
			})
		}
	})

	t.Run("rejects invalid payloads across event types", func(t *testing.T) {
		cases := []struct {
			name      string
			eventType string
			payload   string
		}{
			{"missing version", "user.deleted", `{"user_id":"` + validUserID + `"}`},
			{"float version 1.0", "user.deleted", `{"version":1.0,"user_id":"` + validUserID + `"}`},
			{"string version", "user.deleted", `{"version":"1","user_id":"` + validUserID + `"}`},
			{"unsupported version 99", "daily.missed", `{"version":99,"user_id":"` + validUserID + `","daily_id":"` + validItemID + `","damage_amount":5}`},
			{"camelCase typo userId", "user.deleted", `{"version":1,"userId":"` + validUserID + `"}`},
			{"invalid email", "user.created", `{"version":1,"user_id":"` + validUserID + `","email":"not-an-email","username":"pilot"}`},
			{"empty username", "user.created", `{"version":1,"user_id":"` + validUserID + `","email":"a@b.co","username":""}`},
			{"invalid difficulty enum", "daily.completed", `{"version":1,"user_id":"` + validUserID + `","daily_id":"` + validItemID + `","difficulty":"EXTREME","reward_materials":10}`},
			{"negative reward_materials", "daily.completed", `{"version":1,"user_id":"` + validUserID + `","daily_id":"` + validItemID + `","difficulty":"EASY","reward_materials":-1}`},
			{"overflow reward_materials", "daily.completed", `{"version":1,"user_id":"` + validUserID + `","daily_id":"` + validItemID + `","difficulty":"EASY","reward_materials":2147483648}`},
			{"zero materials_invested", "expedition.launched", `{"version":1,"user_id":"` + validUserID + `","expedition_id":"` + validItemID + `","materials_invested":0,"success_chance":0.5,"resolve_at":"2026-12-20T16:00:00Z"}`},
			{"success_chance > 1", "expedition.launched", `{"version":1,"user_id":"` + validUserID + `","expedition_id":"` + validItemID + `","materials_invested":10,"success_chance":1.1,"resolve_at":"2026-12-20T16:00:00Z"}`},
			{"invalid resolve_at", "expedition.launched", `{"version":1,"user_id":"` + validUserID + `","expedition_id":"` + validItemID + `","materials_invested":10,"success_chance":0.5,"resolve_at":"tomorrow"}`},
			{"invalid outcome enum", "expedition.completed", `{"version":1,"user_id":"` + validUserID + `","expedition_id":"` + validItemID + `","outcome":"DRAW","materials_reward":0}`},
			{"ship v1 forbids revision", "ship.status_updated", `{"version":1,"user_id":"` + validUserID + `","hull_health":90,"materials_balance":10,"revision":1}`},
			{"ship v2 missing revision", "ship.status_updated", `{"version":2,"user_id":"` + validUserID + `","hull_health":90,"materials_balance":10}`},
			{"ship v2 zero revision", "ship.status_updated", `{"version":2,"user_id":"` + validUserID + `","hull_health":90,"materials_balance":10,"revision":0}`},
			{"ship v2 negative revision", "ship.status_updated", `{"version":2,"user_id":"` + validUserID + `","hull_health":90,"materials_balance":10,"revision":-1}`},
			{"ship v2 fractional revision", "ship.status_updated", `{"version":2,"user_id":"` + validUserID + `","hull_health":90,"materials_balance":10,"revision":1.5}`},
			{"ship v2 overflow int64 revision", "ship.status_updated", `{"version":2,"user_id":"` + validUserID + `","hull_health":90,"materials_balance":10,"revision":9223372036854775808}`},
			{"ship v2 hull over 100", "ship.status_updated", `{"version":2,"user_id":"` + validUserID + `","hull_health":101,"materials_balance":10,"revision":1}`},
			{"ship v3 unsupported", "ship.status_updated", `{"version":3,"user_id":"` + validUserID + `","hull_health":90,"materials_balance":10,"revision":1}`},
			{"funding_requested zero materials", "expedition.funding_requested", `{"version":1,"expedition_id":"` + validItemID + `","user_id":"` + validUserID + `","materials_invested":0}`},
			{"funding_confirmed negative balance", "expedition.funding_confirmed", `{"version":1,"expedition_id":"` + validItemID + `","user_id":"` + validUserID + `","materials_invested":5,"hull_health":90,"materials_balance":-1}`},
			{"funding_rejected unknown reason", "expedition.funding_rejected", `{"version":1,"expedition_id":"` + validItemID + `","user_id":"` + validUserID + `","materials_invested":5,"reason":"OTHER"}`},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if err := v.ValidatePayload(tc.eventType, []byte(tc.payload)); err == nil {
					t.Errorf("%s: expected error, got nil", tc.name)
				}
			})
		}
	})

	t.Run("accepts max int64 revision for ship.status_updated v2", func(t *testing.T) {
		payload, err := json.Marshal(ShipStatusUpdated{
			Version:          ShipStatusUpdatedVersion2,
			UserID:           validUserID,
			HullHealth:       100,
			MaterialsBalance: math.MaxInt32,
			Revision:         math.MaxInt64,
		})
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		if err := v.ValidatePayload("ship.status_updated", payload); err != nil {
			t.Fatalf("expected max int64 revision to pass, got: %v", err)
		}
	})
}

func TestPublisher_SchemaContractParity(t *testing.T) {
	ch := &fakePublisherChannel{}
	pub, err := NewPublisher(ch)
	if err != nil {
		t.Fatalf("new publisher: %v", err)
	}
	validator := DefaultSchemaValidator()

	userID := uuid.New().String()
	itemID := uuid.New().String()
	resolveAt := time.Now().UTC().Add(time.Hour).Format(time.RFC3339Nano)

	cases := []struct {
		name      string
		eventType string
		payload   any
	}{
		{"user.created v1", "user.created", UserCreated{Version: 1, UserID: userID, Email: "pilot@galaxify.io", Username: "pilot"}},
		{"user.deleted v1", "user.deleted", UserDeleted{Version: 1, UserID: userID}},
		{"daily.completed v1", "daily.completed", DailyCompleted{Version: 1, UserID: userID, DailyID: itemID, Difficulty: "HARD", RewardMaterials: 15}},
		{"daily.missed v1", "daily.missed", DailyMissed{Version: 1, UserID: userID, DailyID: itemID, DamageAmount: 5}},
		{"expedition.launched v1", "expedition.launched", ExpeditionLaunched{Version: 1, UserID: userID, ExpeditionID: itemID, MaterialsInvested: 20, SuccessChance: 0.75, ResolveAt: resolveAt}},
		{"expedition.completed v1", "expedition.completed", ExpeditionCompleted{Version: 1, UserID: userID, ExpeditionID: itemID, Outcome: "SUCCESS", MaterialsReward: 35}},
		{"ship.status_updated v1", "ship.status_updated", ShipStatusUpdated{Version: ShipStatusUpdatedVersion1, UserID: userID, HullHealth: 90, MaterialsBalance: 40}},
		{"ship.status_updated v2", "ship.status_updated", ShipStatusUpdated{Version: ShipStatusUpdatedVersion2, UserID: userID, HullHealth: 90, MaterialsBalance: 40, Revision: 7}},
		{"expedition.funding_requested v1", ExpeditionFundingRequestedEventType, ExpeditionFundingRequested{Version: ExpeditionFundingVersion1, ExpeditionID: itemID, UserID: userID, MaterialsInvested: 10}},
		{"expedition.funding_confirmed v1", ExpeditionFundingConfirmedEventType, ExpeditionFundingConfirmed{Version: ExpeditionFundingVersion1, ExpeditionID: itemID, UserID: userID, MaterialsInvested: 10, HullHealth: 90, MaterialsBalance: 30}},
		{"expedition.funding_rejected v1", ExpeditionFundingRejectedEventType, ExpeditionFundingRejected{Version: ExpeditionFundingVersion1, ExpeditionID: itemID, UserID: userID, MaterialsInvested: 10, Reason: ExpeditionFundingRejectReasonInsufficientMaterials}},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := pub.Publish(context.Background(), tc.eventType, tc.payload); err != nil {
				t.Fatalf("publish %s: %v", tc.name, err)
			}
			routingKey := ch.routingKeys[i]
			published := ch.published[i]
			if routingKey != tc.eventType {
				t.Fatalf("routing key = %q, want %q", routingKey, tc.eventType)
			}
			if err := validator.ValidateEnvelope(routingKey, published.Body); err != nil {
				t.Fatalf("published %s failed schema validation: %v", tc.name, err)
			}
		})
	}
}

func TestNewIdempotentHandler_WithSchemaValidation(t *testing.T) {
	ctx := context.Background()
	validator := DefaultSchemaValidator()

	t.Run("accepts valid ship.status_updated v1 legacy payload so handler can ack-noop", func(t *testing.T) {
		tx := &fakeTx{}
		txStarter := &fakeTxStarter{tx: tx}
		store := &fakeIdempotencyStore{rowsAffected: 1}
		var gotVersion int

		handler := NewIdempotentHandler(
			txStarter,
			func(tx pgx.Tx) IdempotencyStore { return store },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data ShipStatusUpdated) error {
				gotVersion = data.Version
				return nil
			},
			WithSchemaValidation(validator),
		)

		raw, err := os.ReadFile(filepath.Join("testdata", "fixtures", "valid", "ship.status_updated.v1.json"))
		if err != nil {
			t.Fatalf("read fixture: %v", err)
		}
		if err := handler(ctx, "ship.status_updated", raw); err != nil {
			t.Fatalf("expected nil error for valid v1 snapshot, got: %v", err)
		}
		if gotVersion != 1 || !tx.committed {
			t.Fatalf("expected handler version=1 and tx committed, got version=%d committed=%v", gotVersion, tx.committed)
		}
	})

	t.Run("rejects schema violations as NonRetryable without opening tx", func(t *testing.T) {
		txStarter := &fakeTxStarter{tx: &fakeTx{}}
		store := &fakeIdempotencyStore{rowsAffected: 1}
		called := false

		handler := NewIdempotentHandler(
			txStarter,
			func(tx pgx.Tx) IdempotencyStore { return store },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data UserCreated) error {
				called = true
				return nil
			},
			WithSchemaValidation(validator),
		)

		cases := []struct {
			file       string
			routingKey string
		}{
			{"unsupported_envelope_version.json", "user.created"},
			{"unsupported_payload_version.json", "user.created"},
			{"mismatched_event_type.json", "user.created"},
			{"additional_property.json", "daily.completed"},
			{"ship_status_updated_v2_missing_revision.json", "ship.status_updated"},
		}
		for _, tc := range cases {
			raw, err := os.ReadFile(filepath.Join("testdata", "fixtures", "invalid", tc.file))
			if err != nil {
				t.Fatalf("read %s: %v", tc.file, err)
			}
			err = handler(ctx, tc.routingKey, raw)
			if err == nil {
				t.Fatalf("%s: expected error, got nil", tc.file)
			}
			if IsRetryable(err) {
				t.Errorf("%s: expected NonRetryable error, got retryable: %v", tc.file, err)
			}
		}
		if txStarter.beginCalls != 0 || called {
			t.Fatalf("expected no tx Begin or handler calls, got beginCalls=%d called=%v", txStarter.beginCalls, called)
		}
	})
}
