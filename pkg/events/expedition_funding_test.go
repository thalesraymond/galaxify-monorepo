package events

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestExpeditionFundingContracts(t *testing.T) {
	if ExpeditionFundingRequestedEventType != "expedition.funding_requested" {
		t.Fatalf("requested event type = %q", ExpeditionFundingRequestedEventType)
	}
	if ExpeditionFundingConfirmedEventType != "expedition.funding_confirmed" {
		t.Fatalf("confirmed event type = %q", ExpeditionFundingConfirmedEventType)
	}
	if ExpeditionFundingRejectedEventType != "expedition.funding_rejected" {
		t.Fatalf("rejected event type = %q", ExpeditionFundingRejectedEventType)
	}
	if ExpeditionFundingVersion1 != 1 {
		t.Fatalf("version = %d, want 1", ExpeditionFundingVersion1)
	}
	if ExpeditionFundingRejectReasonInsufficientMaterials != "INSUFFICIENT_MATERIALS" {
		t.Fatalf("reject reason = %q", ExpeditionFundingRejectReasonInsufficientMaterials)
	}

	t.Run("requested round-trip and json keys", func(t *testing.T) {
		in := ExpeditionFundingRequested{
			Version:           ExpeditionFundingVersion1,
			ExpeditionID:      "11111111-1111-1111-1111-111111111111",
			UserID:            "22222222-2222-2222-2222-222222222222",
			MaterialsInvested: 12,
		}
		assertJSONRoundTrip(t, in, map[string]any{
			"version":            float64(1),
			"expedition_id":      in.ExpeditionID,
			"user_id":            in.UserID,
			"materials_invested": float64(12),
		})
	})

	t.Run("confirmed round-trip and json keys", func(t *testing.T) {
		in := ExpeditionFundingConfirmed{
			Version:           ExpeditionFundingVersion1,
			ExpeditionID:      "11111111-1111-1111-1111-111111111111",
			UserID:            "22222222-2222-2222-2222-222222222222",
			MaterialsInvested: 12,
			HullHealth:        84,
			MaterialsBalance:  3,
		}
		assertJSONRoundTrip(t, in, map[string]any{
			"version":            float64(1),
			"expedition_id":      in.ExpeditionID,
			"user_id":            in.UserID,
			"materials_invested": float64(12),
			"hull_health":        float64(84),
			"materials_balance":  float64(3),
		})
	})

	t.Run("rejected round-trip and json keys", func(t *testing.T) {
		in := ExpeditionFundingRejected{
			Version:           ExpeditionFundingVersion1,
			ExpeditionID:      "11111111-1111-1111-1111-111111111111",
			UserID:            "22222222-2222-2222-2222-222222222222",
			MaterialsInvested: 12,
			Reason:            ExpeditionFundingRejectReasonInsufficientMaterials,
		}
		assertJSONRoundTrip(t, in, map[string]any{
			"version":            float64(1),
			"expedition_id":      in.ExpeditionID,
			"user_id":            in.UserID,
			"materials_invested": float64(12),
			"reason":             ExpeditionFundingRejectReasonInsufficientMaterials,
		})
	})
}

func assertJSONRoundTrip[T any](t *testing.T, in T, wantFields map[string]any) {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var gotFields map[string]any
	if err := json.Unmarshal(raw, &gotFields); err != nil {
		t.Fatalf("unmarshal map: %v", err)
	}
	if !reflect.DeepEqual(gotFields, wantFields) {
		t.Fatalf("json fields = %#v, want %#v", gotFields, wantFields)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal struct: %v", err)
	}
	if !reflect.DeepEqual(out, in) {
		t.Fatalf("round-trip = %#v, want %#v", out, in)
	}
}
