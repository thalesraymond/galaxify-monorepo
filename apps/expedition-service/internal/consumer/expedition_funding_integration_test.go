//go:build integration

package consumer_test

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/consumer"
	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/expedition"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

type expeditionRow struct {
	Status        string
	SuccessChance float64
	ResolveAt     *time.Time
	ResolvedAt    *time.Time
}

func readExpeditionRow(t *testing.T, pool *pgxpool.Pool, id uuid.UUID) expeditionRow {
	t.Helper()
	var row expeditionRow
	if err := pool.QueryRow(t.Context(),
		`SELECT status, success_chance, resolve_at, resolved_at FROM expeditions WHERE id = $1`, id).
		Scan(&row.Status, &row.SuccessChance, &row.ResolveAt, &row.ResolvedAt); err != nil {
		t.Fatalf("read expedition %s: %v", id, err)
	}
	return row
}

func seedFundingPending(t *testing.T, pool *pgxpool.Pool, id, userID uuid.UUID, materials int32, provisionalChance float64) {
	t.Helper()
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO expeditions (id, user_id, materials_invested, success_chance, resolve_at, status)
		 VALUES ($1, $2, $3, $4, NULL, 'FUNDING_PENDING')`,
		id, userID, materials, provisionalChance); err != nil {
		t.Fatalf("seed FUNDING_PENDING: %v", err)
	}
}

func TestFundingConfirmedIntegration_TransitionsAndCacheBoundary(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	storeFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }

	userID := uuid.New()
	expID := uuid.New()
	confirmedAt := time.Date(2026, 9, 15, 14, 0, 0, 0, time.UTC)
	jitter := 2 * time.Hour

	// Seed ship cache at revision 10 (hull 100, balance 99) so we can verify
	// funding_confirmed (hull 50, balance 20) does NOT touch user_ship_state_cache.
	if _, err := pool.Exec(t.Context(),
		`INSERT INTO user_ship_state_cache (user_id, hull_health, materials_balance, revision)
		 VALUES ($1, 100, 99, 10)`, userID); err != nil {
		t.Fatalf("seed ship cache: %v", err)
	}
	beforeCache, _ := readCacheRow(t, pool, userID)
	seedFundingPending(t, pool, expID, userID, 10, 0.5)

	// Confirm funding with authoritative hull_health = 50 -> success_chance = 0.5 * 0.5 = 0.25.
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	err = consumer.HandleExpeditionFundingConfirmed(
		t.Context(),
		tx,
		events.Envelope{EventId: uuid.New().String(), EventType: events.ExpeditionFundingConfirmedEventType, OccurredAt: confirmedAt.Add(-24 * time.Hour)},
		events.ExpeditionFundingConfirmed{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expID.String(),
			UserID:            userID.String(),
			MaterialsInvested: 10,
			HullHealth:        50,
			MaterialsBalance:  20,
		},
		consumer.WithFundingClock(func() time.Time { return confirmedAt }),
		consumer.WithFundingJitter(func() time.Duration { return jitter }),
	)
	if err != nil {
		t.Fatalf("HandleExpeditionFundingConfirmed error = %v", err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatalf("commit tx: %v", err)
	}

	got := readExpeditionRow(t, pool, expID)
	wantResolveAt := confirmedAt.Add(7*24*time.Hour + jitter)
	if got.Status != expedition.StatusInFlight {
		t.Fatalf("status = %s, want IN_FLIGHT", got.Status)
	}
	if got.SuccessChance != 0.25 {
		t.Fatalf("success_chance = %v, want 0.25", got.SuccessChance)
	}
	if got.ResolveAt == nil || !got.ResolveAt.Equal(wantResolveAt) {
		t.Fatalf("resolve_at = %v, want %s (anchored at confirmation clock, not stale OccurredAt)", got.ResolveAt, wantResolveAt)
	}

	// user_ship_state_cache must be completely untouched.
	afterCache, _ := readCacheRow(t, pool, userID)
	if afterCache != beforeCache {
		t.Fatalf("user_ship_state_cache mutated by funding_confirmed: got %+v, want %+v", afterCache, beforeCache)
	}

	// Duplicate/late confirmation with a different event_id and different hull_health
	// must ack as an idempotent no-op without mutating the expedition.
	handler := consumer.NewExpeditionFundingConfirmedHandler(pool, storeFactory)
	dupEventID := uuid.New()
	if err := handler(t.Context(), events.ExpeditionFundingConfirmedEventType, marshalEnvelope(t, dupEventID, events.ExpeditionFundingConfirmedEventType, events.ExpeditionFundingConfirmed{
		Version:           events.ExpeditionFundingVersion1,
		ExpeditionID:      expID.String(),
		UserID:            userID.String(),
		MaterialsInvested: 10,
		HullHealth:        0,
		MaterialsBalance:  1,
	})); err != nil {
		t.Fatalf("duplicate funding_confirmed should ack cleanly: %v", err)
	}
	if countProcessedEvent(t, pool, dupEventID) != 1 {
		t.Fatalf("expected duplicate event_id to be recorded in processed_events")
	}
	afterDup := readExpeditionRow(t, pool, expID)
	if afterDup.Status != expedition.StatusInFlight || afterDup.SuccessChance != 0.25 || !afterDup.ResolveAt.Equal(wantResolveAt) {
		t.Fatalf("duplicate funding_confirmed mutated row: %+v", afterDup)
	}

	// Conflicting funding_rejected on IN_FLIGHT must be non-retryable and leave row untouched.
	rejectHandler := consumer.NewExpeditionFundingRejectedHandler(pool, storeFactory)
	conflictEventID := uuid.New()
	err = rejectHandler(t.Context(), events.ExpeditionFundingRejectedEventType, marshalEnvelope(t, conflictEventID, events.ExpeditionFundingRejectedEventType, events.ExpeditionFundingRejected{
		Version:           events.ExpeditionFundingVersion1,
		ExpeditionID:      expID.String(),
		UserID:            userID.String(),
		MaterialsInvested: 10,
		Reason:            events.ExpeditionFundingRejectReasonInsufficientMaterials,
	}))
	if err == nil || events.IsRetryable(err) {
		t.Fatalf("expected non-retryable conflict error, got: %v", err)
	}
	if countProcessedEvent(t, pool, conflictEventID) != 0 {
		t.Fatalf("conflicting event must not commit processed_events")
	}
}

func TestFundingConfirmedIntegration_ZeroHullSucceeds(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	storeFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	handler := consumer.NewExpeditionFundingConfirmedHandler(pool, storeFactory)

	userID := uuid.New()
	expID := uuid.New()
	seedFundingPending(t, pool, expID, userID, 10, 0.4)

	if err := handler(t.Context(), events.ExpeditionFundingConfirmedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingConfirmedEventType, events.ExpeditionFundingConfirmed{
		Version:           events.ExpeditionFundingVersion1,
		ExpeditionID:      expID.String(),
		UserID:            userID.String(),
		MaterialsInvested: 10,
		HullHealth:        0,
		MaterialsBalance:  5,
	})); err != nil {
		t.Fatalf("funding_confirmed with hull_health=0 error = %v", err)
	}
	got := readExpeditionRow(t, pool, expID)
	if got.Status != expedition.StatusInFlight || got.SuccessChance != 0 || got.ResolveAt == nil {
		t.Fatalf("got %+v, want IN_FLIGHT with success_chance=0 and non-null resolve_at", got)
	}
}

func TestFundingRejectedIntegration_TransitionDuplicateAndConflicts(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	storeFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	confirmHandler := consumer.NewExpeditionFundingConfirmedHandler(pool, storeFactory)
	rejectHandler := consumer.NewExpeditionFundingRejectedHandler(pool, storeFactory)

	userID := uuid.New()
	expID := uuid.New()
	seedFundingPending(t, pool, expID, userID, 10, 0.45)

	// 1. Reject FUNDING_PENDING -> FUNDING_REJECTED.
	ev1 := uuid.New()
	if err := rejectHandler(t.Context(), events.ExpeditionFundingRejectedEventType, marshalEnvelope(t, ev1, events.ExpeditionFundingRejectedEventType, events.ExpeditionFundingRejected{
		Version:           events.ExpeditionFundingVersion1,
		ExpeditionID:      expID.String(),
		UserID:            userID.String(),
		MaterialsInvested: 10,
		Reason:            events.ExpeditionFundingRejectReasonInsufficientMaterials,
	})); err != nil {
		t.Fatalf("funding_rejected error = %v", err)
	}
	got := readExpeditionRow(t, pool, expID)
	if got.Status != expedition.StatusFundingRejected || got.ResolveAt != nil || got.ResolvedAt != nil || got.SuccessChance != 0.45 {
		t.Fatalf("after rejection = %+v", got)
	}

	// 2. Duplicate rejection with new event_id is idempotent no-op.
	ev2 := uuid.New()
	if err := rejectHandler(t.Context(), events.ExpeditionFundingRejectedEventType, marshalEnvelope(t, ev2, events.ExpeditionFundingRejectedEventType, events.ExpeditionFundingRejected{
		Version:           events.ExpeditionFundingVersion1,
		ExpeditionID:      expID.String(),
		UserID:            userID.String(),
		MaterialsInvested: 10,
		Reason:            events.ExpeditionFundingRejectReasonInsufficientMaterials,
	})); err != nil {
		t.Fatalf("duplicate funding_rejected error = %v", err)
	}
	if countProcessedEvent(t, pool, ev2) != 1 {
		t.Fatalf("expected duplicate rejection to commit processed_events")
	}

	// 3. Conflicting funding_confirmed on FUNDING_REJECTED -> non-retryable error.
	ev3 := uuid.New()
	err := confirmHandler(t.Context(), events.ExpeditionFundingConfirmedEventType, marshalEnvelope(t, ev3, events.ExpeditionFundingConfirmedEventType, events.ExpeditionFundingConfirmed{
		Version:           events.ExpeditionFundingVersion1,
		ExpeditionID:      expID.String(),
		UserID:            userID.String(),
		MaterialsInvested: 10,
		HullHealth:        80,
		MaterialsBalance:  20,
	}))
	if err == nil || events.IsRetryable(err) {
		t.Fatalf("expected non-retryable conflict error, got: %v", err)
	}
	if countProcessedEvent(t, pool, ev3) != 0 {
		t.Fatalf("conflicting confirmation must not commit processed_events")
	}

	// 4. Unknown expedition_id, mismatched user_id, and mismatched materials_invested -> non-retryable.
	badCases := []struct {
		name string
		msg  events.ExpeditionFundingConfirmed
	}{
		{"unknown expedition", events.ExpeditionFundingConfirmed{Version: 1, ExpeditionID: uuid.New().String(), UserID: userID.String(), MaterialsInvested: 10, HullHealth: 80, MaterialsBalance: 20}},
		{"mismatched user", events.ExpeditionFundingConfirmed{Version: 1, ExpeditionID: expID.String(), UserID: uuid.New().String(), MaterialsInvested: 10, HullHealth: 80, MaterialsBalance: 20}},
		{"mismatched materials", events.ExpeditionFundingConfirmed{Version: 1, ExpeditionID: expID.String(), UserID: userID.String(), MaterialsInvested: 99, HullHealth: 80, MaterialsBalance: 20}},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			evID := uuid.New()
			err := confirmHandler(t.Context(), events.ExpeditionFundingConfirmedEventType, marshalEnvelope(t, evID, events.ExpeditionFundingConfirmedEventType, tc.msg))
			if err == nil || events.IsRetryable(err) {
				t.Fatalf("%s: expected non-retryable error, got: %v", tc.name, err)
			}
			if countProcessedEvent(t, pool, evID) != 0 {
				t.Fatalf("%s: must not commit processed_events", tc.name)
			}
		})
	}
}

func TestFundingIntegration_ConcurrentConfirmations(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	storeFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }

	userID := uuid.New()
	expID := uuid.New()
	seedFundingPending(t, pool, expID, userID, 10, 0.5)

	gate := pgtest.NewCommitGate(pool, 1)
	gatedHandler := consumer.NewExpeditionFundingConfirmedHandler(gate, storeFactory)

	var wg sync.WaitGroup
	errs := make(chan error, 2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- gatedHandler(t.Context(), events.ExpeditionFundingConfirmedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingConfirmedEventType, events.ExpeditionFundingConfirmed{
			Version: 1, ExpeditionID: expID.String(), UserID: userID.String(), MaterialsInvested: 10, HullHealth: 80, MaterialsBalance: 20,
		}))
	}()

	<-gate.Reached()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- gatedHandler(t.Context(), events.ExpeditionFundingConfirmedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingConfirmedEventType, events.ExpeditionFundingConfirmed{
			Version: 1, ExpeditionID: expID.String(), UserID: userID.String(), MaterialsInvested: 10, HullHealth: 20, MaterialsBalance: 5,
		}))
	}()

	time.Sleep(50 * time.Millisecond)
	gate.Release()
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent confirmation error = %v", err)
		}
	}

	got := readExpeditionRow(t, pool, expID)
	if got.Status != expedition.StatusInFlight || got.ResolveAt == nil {
		t.Fatalf("concurrent result = %+v, want IN_FLIGHT with non-null resolve_at", got)
	}
	if got.SuccessChance != 0.4 {
		t.Fatalf("success_chance = %v, want 0.4 (first winner preserved, second acked as no-op)", got.SuccessChance)
	}
}

func TestFundingIntegration_TerminalStatusesAckLateConfirmation(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	storeFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	confirmHandler := consumer.NewExpeditionFundingConfirmedHandler(pool, storeFactory)
	rejectHandler := consumer.NewExpeditionFundingRejectedHandler(pool, storeFactory)

	resolveAt := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)
	for _, status := range []string{expedition.StatusResolved, expedition.StatusFailed} {
		t.Run(status, func(t *testing.T) {
			userID := uuid.New()
			expID := uuid.New()
			if _, err := pool.Exec(t.Context(),
				`INSERT INTO expeditions (id, user_id, materials_invested, success_chance, resolve_at, status, resolved_at)
				 VALUES ($1, $2, 10, 0.4, $3, $4, $3)`,
				expID, userID, resolveAt, status); err != nil {
				t.Fatalf("seed %s: %v", status, err)
			}

			// Late confirmation -> idempotent no-op ack.
			confirmEventID := uuid.New()
			if err := confirmHandler(t.Context(), events.ExpeditionFundingConfirmedEventType, marshalEnvelope(t, confirmEventID, events.ExpeditionFundingConfirmedEventType, events.ExpeditionFundingConfirmed{
				Version: 1, ExpeditionID: expID.String(), UserID: userID.String(), MaterialsInvested: 10, HullHealth: 100, MaterialsBalance: 50,
			})); err != nil {
				t.Fatalf("late funding_confirmed on %s error = %v", status, err)
			}
			if countProcessedEvent(t, pool, confirmEventID) != 1 {
				t.Fatalf("late funding_confirmed on %s must commit processed_events", status)
			}
			after := readExpeditionRow(t, pool, expID)
			if after.Status != status || after.SuccessChance != 0.4 || !after.ResolveAt.Equal(resolveAt) {
				t.Fatalf("late funding_confirmed mutated %s row: %+v", status, after)
			}

			// Late rejection -> non-retryable conflict.
			rejectEventID := uuid.New()
			err := rejectHandler(t.Context(), events.ExpeditionFundingRejectedEventType, marshalEnvelope(t, rejectEventID, events.ExpeditionFundingRejectedEventType, events.ExpeditionFundingRejected{
				Version: 1, ExpeditionID: expID.String(), UserID: userID.String(), MaterialsInvested: 10, Reason: events.ExpeditionFundingRejectReasonInsufficientMaterials,
			}))
			if err == nil || events.IsRetryable(err) {
				t.Fatalf("late funding_rejected on %s expected non-retryable conflict, got %v", status, err)
			}
			if countProcessedEvent(t, pool, rejectEventID) != 0 {
				t.Fatalf("conflicting rejection on %s must not commit processed_events", status)
			}
		})
	}
}
