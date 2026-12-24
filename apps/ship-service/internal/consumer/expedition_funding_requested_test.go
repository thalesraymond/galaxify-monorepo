package consumer_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/ship-service/internal/consumer"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

type ledgerRowState struct {
	expeditionID      pgtype.UUID
	userID            pgtype.UUID
	materialsInvested int32
	status            string
	hullHealth        int32
	materialsBalance  int32
	createdAt         pgtype.Timestamptz
}

type fakeLedgerRow struct {
	ledger  *ledgerRowState
	scanErr error
}

func (r fakeLedgerRow) Scan(dest ...any) error {
	if r.scanErr != nil {
		return r.scanErr
	}
	if r.ledger == nil {
		return pgx.ErrNoRows
	}
	*(dest[0].(*pgtype.UUID)) = r.ledger.expeditionID
	*(dest[1].(*pgtype.UUID)) = r.ledger.userID
	*(dest[2].(*int32)) = r.ledger.materialsInvested
	*(dest[3].(*string)) = r.ledger.status
	*(dest[4].(*int32)) = r.ledger.hullHealth
	*(dest[5].(*int32)) = r.ledger.materialsBalance
	*(dest[6].(*pgtype.Timestamptz)) = r.ledger.createdAt
	return nil
}

type fundingFakeTx struct {
	fullFakeTx
	queryCalls        []execCall
	ledger            *ledgerRowState
	ledgerErr         error
	postLockLedger    *ledgerRowState
	postLockLedgerErr error
	ledgerLookups     int
	ship              fakeShipState
	lockErr           error
	deductErr         error
	deducted          fakeShipState
}

func (f *fundingFakeTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	f.queryCalls = append(f.queryCalls, execCall{sql: sql, args: args})
	switch {
	case strings.Contains(sql, "FROM expedition_funding_ledger"):
		f.ledgerLookups++
		if f.ledgerLookups > 1 && (f.postLockLedger != nil || f.postLockLedgerErr != nil) {
			return fakeLedgerRow{ledger: f.postLockLedger, scanErr: f.postLockLedgerErr}
		}
		return fakeLedgerRow{ledger: f.ledger, scanErr: f.ledgerErr}
	case strings.Contains(sql, "FOR UPDATE"):
		return fakeRow{ship: f.ship, scanErr: f.lockErr}
	case strings.Contains(sql, "materials_balance >= $2"):
		if f.deductErr != nil {
			return fakeRow{scanErr: f.deductErr}
		}
		return fakeRow{ship: f.deducted}
	default:
		return fakeRow{scanErr: errors.New("unexpected QueryRow sql: " + sql)}
	}
}

func TestHandleExpeditionFundingRequested(t *testing.T) {
	expIDStr := uuid.New().String()
	userIDStr := uuid.New().String()
	expUUID, _ := sharedhttp.ParseUUID(expIDStr)
	userUUID, _ := sharedhttp.ParseUUID(userIDStr)

	t.Run("confirms funding, inserts ledger, stages confirmed and ship status v2", func(t *testing.T) {
		tx := &fundingFakeTx{
			ship:     fakeShipState{userID: userUUID, hullHealth: 76, materialsBalance: 20, level: 2, revision: 4},
			deducted: fakeShipState{userID: userUUID, hullHealth: 76, materialsBalance: 8, level: 2, revision: 5},
		}
		ctx := sharedhttp.WithRequestID(t.Context(), "req-fund-1")

		err := consumer.HandleExpeditionFundingRequested(ctx, tx, newTestConsumerEnvelope(events.ExpeditionFundingRequestedEventType), events.ExpeditionFundingRequested{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      strings.ToUpper(expIDStr),
			UserID:            strings.ToUpper(userIDStr),
			MaterialsInvested: 12,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		// Verify ledger check -> FOR UPDATE -> ledger re-check -> conditional deduct.
		if len(tx.queryCalls) != 4 {
			t.Fatalf("queryCalls = %d, want 4", len(tx.queryCalls))
		}
		if !strings.Contains(tx.queryCalls[0].sql, "FROM expedition_funding_ledger") ||
			!strings.Contains(tx.queryCalls[1].sql, "FOR UPDATE") ||
			!strings.Contains(tx.queryCalls[2].sql, "FROM expedition_funding_ledger") ||
			!strings.Contains(tx.queryCalls[3].sql, "materials_balance >= $2") {
			t.Fatalf("unexpected query order: %+v", tx.queryCalls)
		}

		if len(tx.execCalls) != 3 {
			t.Fatalf("execCalls = %d, want 3 (ledger + confirmed + ship status)", len(tx.execCalls))
		}
		if !strings.Contains(tx.execCalls[0].sql, "INSERT INTO expedition_funding_ledger") {
			t.Fatalf("execCalls[0] sql = %q", tx.execCalls[0].sql)
		}
		if tx.execCalls[0].args[3] != "CONFIRMED" || tx.execCalls[0].args[4] != int32(76) || tx.execCalls[0].args[5] != int32(8) {
			t.Fatalf("ledger args = %+v", tx.execCalls[0].args)
		}

		if eventType := tx.execCalls[1].args[1].(string); eventType != events.ExpeditionFundingConfirmedEventType {
			t.Fatalf("event[1] type = %q, want %q", eventType, events.ExpeditionFundingConfirmedEventType)
		}
		var confirmed events.ExpeditionFundingConfirmed
		if err := json.Unmarshal(tx.execCalls[1].args[2].([]byte), &confirmed); err != nil {
			t.Fatalf("unmarshal confirmed: %v", err)
		}
		wantConfirmed := events.ExpeditionFundingConfirmed{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expIDStr,
			UserID:            userIDStr,
			MaterialsInvested: 12,
			HullHealth:        76,
			MaterialsBalance:  8,
		}
		if confirmed != wantConfirmed {
			t.Fatalf("confirmed = %+v, want %+v", confirmed, wantConfirmed)
		}
		if reqID := tx.execCalls[1].args[3].(pgtype.Text); !reqID.Valid || reqID.String != "req-fund-1" {
			t.Fatalf("confirmed request_id = %#v, want req-fund-1", reqID)
		}

		if eventType := tx.execCalls[2].args[1].(string); eventType != "ship.status_updated" {
			t.Fatalf("event[2] type = %q, want ship.status_updated", eventType)
		}
		var snap events.ShipStatusUpdated
		if err := json.Unmarshal(tx.execCalls[2].args[2].([]byte), &snap); err != nil {
			t.Fatalf("unmarshal ship status: %v", err)
		}
		wantSnap := events.ShipStatusUpdated{
			Version:          events.ShipStatusUpdatedVersion2,
			UserID:           userIDStr,
			HullHealth:       76,
			MaterialsBalance: 8,
			Revision:         5,
		}
		if snap != wantSnap {
			t.Fatalf("ship status = %+v, want %+v", snap, wantSnap)
		}
	})

	t.Run("rejects insufficient materials without mutating ship or emitting ship status", func(t *testing.T) {
		tx := &fundingFakeTx{
			ship: fakeShipState{userID: userUUID, hullHealth: 55, materialsBalance: 5, level: 1, revision: 3},
		}

		err := consumer.HandleExpeditionFundingRequested(t.Context(), tx, newTestConsumerEnvelope(events.ExpeditionFundingRequestedEventType), events.ExpeditionFundingRequested{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expIDStr,
			UserID:            userIDStr,
			MaterialsInvested: 6,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(tx.queryCalls) != 3 {
			t.Fatalf("queryCalls = %d, want 3 (no DeductMaterialsIfSufficient)", len(tx.queryCalls))
		}
		if len(tx.execCalls) != 2 {
			t.Fatalf("execCalls = %d, want 2 (ledger + rejected only)", len(tx.execCalls))
		}
		if tx.execCalls[0].args[3] != "REJECTED" || tx.execCalls[0].args[4] != int32(55) || tx.execCalls[0].args[5] != int32(5) {
			t.Fatalf("ledger args = %+v", tx.execCalls[0].args)
		}
		if eventType := tx.execCalls[1].args[1].(string); eventType != events.ExpeditionFundingRejectedEventType {
			t.Fatalf("event type = %q, want %q", eventType, events.ExpeditionFundingRejectedEventType)
		}
		var rejected events.ExpeditionFundingRejected
		if err := json.Unmarshal(tx.execCalls[1].args[2].([]byte), &rejected); err != nil {
			t.Fatalf("unmarshal rejected: %v", err)
		}
		wantRejected := events.ExpeditionFundingRejected{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expIDStr,
			UserID:            userIDStr,
			MaterialsInvested: 6,
			Reason:            events.ExpeditionFundingRejectReasonInsufficientMaterials,
		}
		if rejected != wantRejected {
			t.Fatalf("rejected = %+v, want %+v", rejected, wantRejected)
		}
	})

	t.Run("matching ledger entry is an idempotent no-op without locking ship", func(t *testing.T) {
		tx := &fundingFakeTx{
			ledger: &ledgerRowState{
				expeditionID:      expUUID,
				userID:            userUUID,
				materialsInvested: 12,
				status:            "CONFIRMED",
			},
		}

		err := consumer.HandleExpeditionFundingRequested(t.Context(), tx, newTestConsumerEnvelope(events.ExpeditionFundingRequestedEventType), events.ExpeditionFundingRequested{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expIDStr,
			UserID:            userIDStr,
			MaterialsInvested: 12,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(tx.queryCalls) != 1 {
			t.Fatalf("queryCalls = %d, want 1 (fast-path ledger lookup only)", len(tx.queryCalls))
		}
		if len(tx.execCalls) != 0 {
			t.Fatalf("execCalls = %d, want 0", len(tx.execCalls))
		}
	})

	t.Run("post-lock ledger re-check handles concurrent settlement cleanly", func(t *testing.T) {
		t.Run("matching row acks as idempotent no-op without debiting", func(t *testing.T) {
			tx := &fundingFakeTx{
				ship: fakeShipState{userID: userUUID, hullHealth: 80, materialsBalance: 20, level: 1, revision: 2},
				postLockLedger: &ledgerRowState{
					expeditionID:      expUUID,
					userID:            userUUID,
					materialsInvested: 12,
					status:            "CONFIRMED",
				},
			}
			err := consumer.HandleExpeditionFundingRequested(t.Context(), tx, newTestConsumerEnvelope(events.ExpeditionFundingRequestedEventType), events.ExpeditionFundingRequested{
				Version:           events.ExpeditionFundingVersion1,
				ExpeditionID:      expIDStr,
				UserID:            userIDStr,
				MaterialsInvested: 12,
			})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(tx.queryCalls) != 3 {
				t.Fatalf("queryCalls = %d, want 3 (ledger -> FOR UPDATE -> ledger re-check)", len(tx.queryCalls))
			}
			if len(tx.execCalls) != 0 {
				t.Fatalf("execCalls = %d, want 0", len(tx.execCalls))
			}
		})

		t.Run("mismatched row fails non-retryably without debiting", func(t *testing.T) {
			tx := &fundingFakeTx{
				ship: fakeShipState{userID: userUUID, hullHealth: 80, materialsBalance: 20, level: 1, revision: 2},
				postLockLedger: &ledgerRowState{
					expeditionID:      expUUID,
					userID:            userUUID,
					materialsInvested: 7,
					status:            "CONFIRMED",
				},
			}
			err := consumer.HandleExpeditionFundingRequested(t.Context(), tx, newTestConsumerEnvelope(events.ExpeditionFundingRequestedEventType), events.ExpeditionFundingRequested{
				Version:           events.ExpeditionFundingVersion1,
				ExpeditionID:      expIDStr,
				UserID:            userIDStr,
				MaterialsInvested: 12,
			})
			if err == nil || events.IsRetryable(err) {
				t.Fatalf("err = %v, want non-retryable error", err)
			}
			if len(tx.queryCalls) != 3 {
				t.Fatalf("queryCalls = %d, want 3", len(tx.queryCalls))
			}
			if len(tx.execCalls) != 0 {
				t.Fatalf("execCalls = %d, want 0", len(tx.execCalls))
			}
		})
	})

	t.Run("conflicting ledger entry fails non-retryably without mutations", func(t *testing.T) {
		otherUserUUID, _ := sharedhttp.ParseUUID(uuid.New().String())
		cases := []struct {
			name   string
			ledger ledgerRowState
		}{
			{
				name: "mismatched materials_invested",
				ledger: ledgerRowState{
					expeditionID:      expUUID,
					userID:            userUUID,
					materialsInvested: 99,
					status:            "CONFIRMED",
				},
			},
			{
				name: "mismatched user_id",
				ledger: ledgerRowState{
					expeditionID:      expUUID,
					userID:            otherUserUUID,
					materialsInvested: 12,
					status:            "CONFIRMED",
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tx := &fundingFakeTx{ledger: &tc.ledger}
				err := consumer.HandleExpeditionFundingRequested(t.Context(), tx, newTestConsumerEnvelope(events.ExpeditionFundingRequestedEventType), events.ExpeditionFundingRequested{
					Version:           events.ExpeditionFundingVersion1,
					ExpeditionID:      expIDStr,
					UserID:            userIDStr,
					MaterialsInvested: 12,
				})
				if err == nil || events.IsRetryable(err) {
					t.Fatalf("err = %v, want non-retryable error", err)
				}
				if len(tx.execCalls) != 0 {
					t.Fatalf("execCalls = %d, want 0", len(tx.execCalls))
				}
			})
		}
	})

	t.Run("invalid payloads fail non-retryably before querying database", func(t *testing.T) {
		cases := []struct {
			name string
			data events.ExpeditionFundingRequested
		}{
			{
				name: "wrong version",
				data: events.ExpeditionFundingRequested{Version: 2, ExpeditionID: expIDStr, UserID: userIDStr, MaterialsInvested: 5},
			},
			{
				name: "invalid expedition_id",
				data: events.ExpeditionFundingRequested{Version: 1, ExpeditionID: "bad", UserID: userIDStr, MaterialsInvested: 5},
			},
			{
				name: "invalid user_id",
				data: events.ExpeditionFundingRequested{Version: 1, ExpeditionID: expIDStr, UserID: "bad", MaterialsInvested: 5},
			},
			{
				name: "zero materials_invested",
				data: events.ExpeditionFundingRequested{Version: 1, ExpeditionID: expIDStr, UserID: userIDStr, MaterialsInvested: 0},
			},
			{
				name: "negative materials_invested",
				data: events.ExpeditionFundingRequested{Version: 1, ExpeditionID: expIDStr, UserID: userIDStr, MaterialsInvested: -3},
			},
			{
				name: "overflow materials_invested",
				data: events.ExpeditionFundingRequested{Version: 1, ExpeditionID: expIDStr, UserID: userIDStr, MaterialsInvested: math.MaxInt32 + 1},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tx := &fundingFakeTx{}
				err := consumer.HandleExpeditionFundingRequested(t.Context(), tx, newTestConsumerEnvelope(events.ExpeditionFundingRequestedEventType), tc.data)
				if err == nil || events.IsRetryable(err) {
					t.Fatalf("err = %v, want non-retryable error", err)
				}
				if len(tx.queryCalls) != 0 || len(tx.execCalls) != 0 {
					t.Fatalf("unexpected db calls: queries=%d execs=%d", len(tx.queryCalls), len(tx.execCalls))
				}
			})
		}
	})

	t.Run("missing ship returns retryable error", func(t *testing.T) {
		tx := &fundingFakeTx{lockErr: pgx.ErrNoRows}
		err := consumer.HandleExpeditionFundingRequested(t.Context(), tx, newTestConsumerEnvelope(events.ExpeditionFundingRequestedEventType), events.ExpeditionFundingRequested{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expIDStr,
			UserID:            userIDStr,
			MaterialsInvested: 5,
		})
		if !events.IsRetryable(err) {
			t.Fatalf("err = %v, want retryable error", err)
		}
		if len(tx.execCalls) != 0 {
			t.Fatalf("execCalls = %d, want 0", len(tx.execCalls))
		}
	})

	t.Run("handler wrapper commits processed_events and outbox atomically", func(t *testing.T) {
		tx := &fundingFakeTx{
			ship:     fakeShipState{userID: userUUID, hullHealth: 90, materialsBalance: 10, level: 1, revision: 1},
			deducted: fakeShipState{userID: userUUID, hullHealth: 90, materialsBalance: 4, level: 1, revision: 2},
		}
		store := &fakeIdempotencyStore{rowsAffected: 1}
		h := consumer.NewExpeditionFundingRequestedHandler(&fakeTxStarter{tx: tx}, func(pgx.Tx) events.IdempotencyStore { return store })

		err := h(t.Context(), events.ExpeditionFundingRequestedEventType, newRawEnvelopeBytes(t, uuid.New().String(), events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expIDStr,
			UserID:            userIDStr,
			MaterialsInvested: 6,
		}))
		if err != nil {
			t.Fatalf("handler error: %v", err)
		}
		if !tx.committed {
			t.Fatal("transaction was not committed")
		}
		if len(store.insertedIDs) != 1 {
			t.Fatalf("processed_events inserts = %d, want 1", len(store.insertedIDs))
		}
	})
}
