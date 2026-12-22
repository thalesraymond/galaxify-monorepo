//go:build integration

package ship_test

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thalesraymond/galaxify-monorepo/apps/ship-service/internal/consumer"
	"github.com/thalesraymond/galaxify-monorepo/apps/ship-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/ship-service/internal/ship"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

const shipSchemaDir = "../../sql/schema"

type shipRow struct {
	HullHealth       int32
	MaterialsBalance int32
	Revision         int64
}

func readShipRow(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID) shipRow {
	t.Helper()
	var row shipRow
	if err := pool.QueryRow(
		context.Background(),
		`SELECT hull_health, materials_balance, revision FROM ships WHERE user_id = $1`,
		userID,
	).Scan(&row.HullHealth, &row.MaterialsBalance, &row.Revision); err != nil {
		t.Fatalf("read ship row: %v", err)
	}
	return row
}

func readOutboxSnapshots(t *testing.T, pool *pgxpool.Pool) []events.ShipStatusUpdated {
	t.Helper()
	rows, err := pool.Query(
		context.Background(),
		`SELECT payload FROM outbox WHERE event_type = 'ship.status_updated' ORDER BY id ASC`,
	)
	if err != nil {
		t.Fatalf("query outbox: %v", err)
	}
	defer rows.Close()

	var out []events.ShipStatusUpdated
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan outbox payload: %v", err)
		}
		var snap events.ShipStatusUpdated
		if err := json.Unmarshal(raw, &snap); err != nil {
			t.Fatalf("unmarshal snapshot: %v", err)
		}
		out = append(out, snap)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate outbox: %v", err)
	}
	return out
}

func marshalEnvelope(t *testing.T, eventID uuid.UUID, eventType string, payload any) []byte {
	t.Helper()
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	envBytes, err := json.Marshal(events.Envelope{
		EventId:    eventID.String(),
		EventType:  eventType,
		OccurredAt: time.Now().UTC(),
		Version:    1,
		Payload:    rawPayload,
	})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	return envBytes
}

func TestShipIntegration_MutationsRevisionsAndNoOps(t *testing.T) {
	pool := pgtest.New(t, shipSchemaDir)
	idempFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	shipFactory := func(tx pgx.Tx) ship.Store { return database.New(tx) }

	userCreated := consumer.NewUserCreatedHandler(pool, idempFactory)
	dailyCompleted := consumer.NewDailyCompletedHandler(pool, idempFactory)
	dailyMissed := consumer.NewDailyMissedHandler(pool, idempFactory)
	expLaunched := consumer.NewExpeditionLaunchedHandler(pool, idempFactory)
	expCompleted := consumer.NewExpeditionCompletedHandler(pool, idempFactory)
	mgr := ship.NewManager(database.New(pool), pool, shipFactory)

	userID := uuid.New()

	// 1. user.created provisions at revision 0 and emits no snapshot.
	if err := userCreated(t.Context(), "user.created", marshalEnvelope(t, uuid.New(), "user.created", events.UserCreated{
		Version: 1,
		UserID:  userID.String(),
	})); err != nil {
		t.Fatalf("user.created: %v", err)
	}
	if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 100, MaterialsBalance: 0, Revision: 0}) {
		t.Fatalf("after user.created = %+v", got)
	}
	if snaps := readOutboxSnapshots(t, pool); len(snaps) != 0 {
		t.Fatalf("expected 0 snapshots after user.created, got %d", len(snaps))
	}

	// 2. daily.completed -> revision 1.
	dcEvent := uuid.New()
	if err := dailyCompleted(t.Context(), "daily.completed", marshalEnvelope(t, dcEvent, "daily.completed", events.DailyCompleted{
		Version: 1, UserID: userID.String(), DailyID: uuid.New().String(), Difficulty: "EASY", RewardMaterials: 10,
	})); err != nil {
		t.Fatalf("daily.completed: %v", err)
	}
	if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 100, MaterialsBalance: 10, Revision: 1}) {
		t.Fatalf("after daily.completed = %+v", got)
	}

	// Duplicate daily.completed -> no revision advance, no extra snapshot.
	if err := dailyCompleted(t.Context(), "daily.completed", marshalEnvelope(t, dcEvent, "daily.completed", events.DailyCompleted{
		Version: 1, UserID: userID.String(), DailyID: uuid.New().String(), Difficulty: "EASY", RewardMaterials: 10,
	})); err != nil {
		t.Fatalf("duplicate daily.completed: %v", err)
	}
	if got := readShipRow(t, pool, userID); got.Revision != 1 {
		t.Fatalf("duplicate daily.completed advanced revision to %d", got.Revision)
	}

	// 3. daily.missed -> revision 2.
	if err := dailyMissed(t.Context(), "daily.missed", marshalEnvelope(t, uuid.New(), "daily.missed", events.DailyMissed{
		Version: 1, UserID: userID.String(), DailyID: uuid.New().String(), DamageAmount: 30,
	})); err != nil {
		t.Fatalf("daily.missed: %v", err)
	}
	if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 70, MaterialsBalance: 10, Revision: 2}) {
		t.Fatalf("after daily.missed = %+v", got)
	}

	// 4. expedition.launched -> revision 3.
	if err := expLaunched(t.Context(), "expedition.launched", marshalEnvelope(t, uuid.New(), "expedition.launched", events.ExpeditionLaunched{
		Version: 1, UserID: userID.String(), ExpeditionID: uuid.New().String(), MaterialsInvested: 4,
	})); err != nil {
		t.Fatalf("expedition.launched: %v", err)
	}
	if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 70, MaterialsBalance: 6, Revision: 3}) {
		t.Fatalf("after expedition.launched = %+v", got)
	}

	// 5. expedition.completed FAILURE -> no-update path, revision stays 3, no snapshot.
	if err := expCompleted(t.Context(), "expedition.completed", marshalEnvelope(t, uuid.New(), "expedition.completed", events.ExpeditionCompleted{
		Version: 1, UserID: userID.String(), ExpeditionID: uuid.New().String(), Outcome: "FAILURE", MaterialsReward: 0,
	})); err != nil {
		t.Fatalf("expedition.completed FAILURE: %v", err)
	}
	if got := readShipRow(t, pool, userID); got.Revision != 3 {
		t.Fatalf("FAILURE advanced revision to %d", got.Revision)
	}

	// 6. expedition.completed SUCCESS -> revision 4.
	if err := expCompleted(t.Context(), "expedition.completed", marshalEnvelope(t, uuid.New(), "expedition.completed", events.ExpeditionCompleted{
		Version: 1, UserID: userID.String(), ExpeditionID: uuid.New().String(), Outcome: "SUCCESS", MaterialsReward: 5,
	})); err != nil {
		t.Fatalf("expedition.completed SUCCESS: %v", err)
	}
	if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 70, MaterialsBalance: 11, Revision: 4}) {
		t.Fatalf("after expedition.completed SUCCESS = %+v", got)
	}

	// 7. Repair -> revision 5.
	repaired, err := mgr.Repair(t.Context(), userID)
	if err != nil {
		t.Fatalf("Repair: %v", err)
	}
	gotAfterRepair := readShipRow(t, pool, userID)
	if gotAfterRepair.Revision != 5 || gotAfterRepair.HullHealth != repaired.HullHealth || gotAfterRepair.MaterialsBalance != repaired.MaterialsBalance {
		t.Fatalf("after Repair = %+v (state=%+v)", gotAfterRepair, repaired)
	}

	// 8. Rejected Repair (hull full) -> revision stays 5, no snapshot.
	if gotAfterRepair.HullHealth == 100 {
		if _, err := mgr.Repair(t.Context(), userID); !errors.Is(err, ship.ErrHullFull) {
			t.Fatalf("expected ErrHullFull, got %v", err)
		}
		if got := readShipRow(t, pool, userID); got.Revision != 5 {
			t.Fatalf("rejected Repair advanced revision to %d", got.Revision)
		}
	}

	// 9. Successful unchanged-value write (AddMaterials 0) -> revision 6 + snapshot.
	if err := dailyCompleted(t.Context(), "daily.completed", marshalEnvelope(t, uuid.New(), "daily.completed", events.DailyCompleted{
		Version: 1, UserID: userID.String(), DailyID: uuid.New().String(), Difficulty: "EASY", RewardMaterials: 0,
	})); err != nil {
		t.Fatalf("daily.completed 0: %v", err)
	}
	if got := readShipRow(t, pool, userID); got.Revision != 6 {
		t.Fatalf("unchanged-value write revision = %d, want 6", got.Revision)
	}

	// Verify all 6 staged snapshots match revisions 1..6 and version 2.
	snaps := readOutboxSnapshots(t, pool)
	if len(snaps) != 6 {
		t.Fatalf("snapshots len = %d, want 6", len(snaps))
	}
	for i, s := range snaps {
		if s.Version != events.ShipStatusUpdatedVersion2 || s.Revision != int64(i+1) {
			t.Fatalf("snapshot[%d] = %+v, want version=2 revision=%d", i, s, i+1)
		}
	}
}

func TestShipIntegration_ConcurrencyRollbackAndExhaustion(t *testing.T) {
	pool := pgtest.New(t, shipSchemaDir)
	idempFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }

	userID := uuid.New()
	userCreated := consumer.NewUserCreatedHandler(pool, idempFactory)
	if err := userCreated(t.Context(), "user.created", marshalEnvelope(t, uuid.New(), "user.created", events.UserCreated{
		Version: 1, UserID: userID.String(),
	})); err != nil {
		t.Fatalf("user.created: %v", err)
	}

	// 1. Rollback / commit failure persists neither revision nor outbox.
	failStarter := pgtest.NewCommitFailure(pool, errors.New("simulated commit failure"))
	failHandler := consumer.NewDailyCompletedHandler(failStarter, idempFactory)
	if err := failHandler(t.Context(), "daily.completed", marshalEnvelope(t, uuid.New(), "daily.completed", events.DailyCompleted{
		Version: 1, UserID: userID.String(), DailyID: uuid.New().String(), RewardMaterials: 20,
	})); err == nil {
		t.Fatal("expected commit failure error")
	}
	if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 100, MaterialsBalance: 0, Revision: 0}) {
		t.Fatalf("commit failure mutated ship: %+v", got)
	}
	if snaps := readOutboxSnapshots(t, pool); len(snaps) != 0 {
		t.Fatalf("commit failure staged %d outbox rows", len(snaps))
	}

	// 2. Deterministic concurrent updates receive distinct increasing revisions paired with resulting state.
	gate := pgtest.NewCommitGate(pool, 1)
	gatedHandler := consumer.NewDailyCompletedHandler(gate, idempFactory)

	var wg sync.WaitGroup
	errs := make(chan error, 2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- gatedHandler(t.Context(), "daily.completed", marshalEnvelope(t, uuid.New(), "daily.completed", events.DailyCompleted{
			Version: 1, UserID: userID.String(), DailyID: uuid.New().String(), RewardMaterials: 10,
		}))
	}()
	<-gate.Reached()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- gatedHandler(t.Context(), "daily.completed", marshalEnvelope(t, uuid.New(), "daily.completed", events.DailyCompleted{
			Version: 1, UserID: userID.String(), DailyID: uuid.New().String(), RewardMaterials: 5,
		}))
	}()

	time.Sleep(50 * time.Millisecond)
	gate.Release()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent update error: %v", err)
		}
	}

	if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 100, MaterialsBalance: 15, Revision: 2}) {
		t.Fatalf("after concurrent updates = %+v, want materials=15 rev=2", got)
	}
	snaps := readOutboxSnapshots(t, pool)
	if len(snaps) != 2 {
		t.Fatalf("snapshots len = %d, want 2", len(snaps))
	}
	if snaps[0].Revision != 1 || snaps[0].MaterialsBalance != 10 || snaps[1].Revision != 2 || snaps[1].MaterialsBalance != 15 {
		t.Fatalf("concurrent snapshots mismatch: %+v", snaps)
	}

	// 3. Revision exhaustion (math.MaxInt64) fails rather than wrapping and stages no snapshot.
	if _, err := pool.Exec(context.Background(), `UPDATE ships SET revision = $1 WHERE user_id = $2`, int64(math.MaxInt64), userID); err != nil {
		t.Fatalf("set max revision: %v", err)
	}
	normalHandler := consumer.NewDailyCompletedHandler(pool, idempFactory)
	if err := normalHandler(t.Context(), "daily.completed", marshalEnvelope(t, uuid.New(), "daily.completed", events.DailyCompleted{
		Version: 1, UserID: userID.String(), DailyID: uuid.New().String(), RewardMaterials: 1,
	})); err == nil {
		t.Fatal("expected revision exhaustion error, got nil")
	}
	if got := readShipRow(t, pool, userID); got.Revision != math.MaxInt64 || got.MaterialsBalance != 15 {
		t.Fatalf("revision exhaustion mutated ship: %+v", got)
	}
	if snapsAfter := readOutboxSnapshots(t, pool); len(snapsAfter) != 2 {
		t.Fatalf("revision exhaustion staged snapshot: got %d, want 2", len(snapsAfter))
	}
}

type ledgerRow struct {
	ExpeditionID      uuid.UUID
	UserID            uuid.UUID
	MaterialsInvested int32
	Status            string
	HullHealth        int32
	MaterialsBalance  int32
}

func readLedgerRows(t *testing.T, pool *pgxpool.Pool, expID uuid.UUID) []ledgerRow {
	t.Helper()
	rows, err := pool.Query(
		context.Background(),
		`SELECT expedition_id, user_id, materials_invested, status, hull_health, materials_balance FROM expedition_funding_ledger WHERE expedition_id = $1`,
		expID,
	)
	if err != nil {
		t.Fatalf("query ledger: %v", err)
	}
	defer rows.Close()

	var out []ledgerRow
	for rows.Next() {
		var r ledgerRow
		if err := rows.Scan(&r.ExpeditionID, &r.UserID, &r.MaterialsInvested, &r.Status, &r.HullHealth, &r.MaterialsBalance); err != nil {
			t.Fatalf("scan ledger row: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate ledger: %v", err)
	}
	return out
}

func countOutboxByType(t *testing.T, pool *pgxpool.Pool, eventType string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM outbox WHERE event_type = $1`, eventType).Scan(&n); err != nil {
		t.Fatalf("count outbox %s: %v", eventType, err)
	}
	return n
}

func readConfirmedEvents(t *testing.T, pool *pgxpool.Pool) []events.ExpeditionFundingConfirmed {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT payload FROM outbox WHERE event_type = $1 ORDER BY id ASC`, events.ExpeditionFundingConfirmedEventType)
	if err != nil {
		t.Fatalf("query confirmed outbox: %v", err)
	}
	defer rows.Close()
	var out []events.ExpeditionFundingConfirmed
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan confirmed payload: %v", err)
		}
		var ev events.ExpeditionFundingConfirmed
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatalf("unmarshal confirmed payload: %v", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate confirmed outbox: %v", err)
	}
	return out
}

func readRejectedEvents(t *testing.T, pool *pgxpool.Pool) []events.ExpeditionFundingRejected {
	t.Helper()
	rows, err := pool.Query(context.Background(), `SELECT payload FROM outbox WHERE event_type = $1 ORDER BY id ASC`, events.ExpeditionFundingRejectedEventType)
	if err != nil {
		t.Fatalf("query rejected outbox: %v", err)
	}
	defer rows.Close()
	var out []events.ExpeditionFundingRejected
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan rejected payload: %v", err)
		}
		var ev events.ExpeditionFundingRejected
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatalf("unmarshal rejected payload: %v", err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate rejected outbox: %v", err)
	}
	return out
}

func provisionShip(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID, hull, materials int32, rev int64) {
	t.Helper()
	if _, err := pool.Exec(
		context.Background(),
		`INSERT INTO ships (user_id, hull_health, materials_balance, level, revision) VALUES ($1, $2, $3, 1, $4)`,
		userID, hull, materials, rev,
	); err != nil {
		t.Fatalf("provision ship: %v", err)
	}
}

func TestShipIntegration_ConcurrentRepairs(t *testing.T) {
	pool := pgtest.New(t, shipSchemaDir)
	shipFactory := func(tx pgx.Tx) ship.Store { return database.New(tx) }

	userID := uuid.New()
	// Hull deficit is 10, materials balance is 10. Two concurrent repairs must serialize:
	// the first consumes all 10 materials, and the second observes either ErrHullFull or ErrInsufficientMaterials.
	provisionShip(t, pool, userID, 90, 10, 1)

	gate := pgtest.NewCommitGate(pool, 1)
	mgr := ship.NewManager(database.New(pool), gate, shipFactory)

	var wg sync.WaitGroup
	results := make(chan error, 2)

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := mgr.Repair(t.Context(), userID)
		results <- err
	}()
	<-gate.Reached()

	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := mgr.Repair(t.Context(), userID)
		results <- err
	}()

	time.Sleep(50 * time.Millisecond)
	gate.Release()
	wg.Wait()
	close(results)

	var successes, expectedRejects int
	for err := range results {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ship.ErrHullFull), errors.Is(err, ship.ErrInsufficientMaterials):
			expectedRejects++
		default:
			t.Fatalf("unexpected concurrent repair error: %v", err)
		}
	}
	if successes != 1 || expectedRejects != 1 {
		t.Fatalf("successes=%d expectedRejects=%d, want 1 and 1", successes, expectedRejects)
	}

	got := readShipRow(t, pool, userID)
	if got.MaterialsBalance != 0 || got.Revision != 2 {
		t.Fatalf("after concurrent repairs = %+v, want materials=0 rev=2", got)
	}
	snaps := readOutboxSnapshots(t, pool)
	if len(snaps) != 1 || snaps[0].Revision != 2 || snaps[0].MaterialsBalance != 0 || snaps[0].HullHealth != int(got.HullHealth) {
		t.Fatalf("unexpected snapshots after concurrent repairs: %+v", snaps)
	}
}

func TestShipIntegration_RepairVsFundingRace(t *testing.T) {
	idempFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	shipFactory := func(tx pgx.Tx) ship.Store { return database.New(tx) }

	t.Run("repair_wins_lock_forces_funding_rejection", func(t *testing.T) {
		pool := pgtest.New(t, shipSchemaDir)
		userID := uuid.New()
		expID := uuid.New()
		// Deficit 10, balance 10: repair spends all 10, funding for 6 must reject without mutating ship.
		provisionShip(t, pool, userID, 90, 10, 1)

		gate := pgtest.NewCommitGate(pool, 1)
		mgr := ship.NewManager(database.New(pool), gate, shipFactory)
		fundingHandler := consumer.NewExpeditionFundingRequestedHandler(pool, idempFactory)

		var wg sync.WaitGroup
		var repairErr, fundingErr error

		wg.Add(1)
		go func() {
			defer wg.Done()
			_, repairErr = mgr.Repair(t.Context(), userID)
		}()
		<-gate.Reached()

		wg.Add(1)
		go func() {
			defer wg.Done()
			fundingErr = fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
				Version:           events.ExpeditionFundingVersion1,
				ExpeditionID:      expID.String(),
				UserID:            userID.String(),
				MaterialsInvested: 6,
			}))
		}()

		time.Sleep(50 * time.Millisecond)
		gate.Release()
		wg.Wait()

		if repairErr != nil {
			t.Fatalf("repair error: %v", repairErr)
		}
		if fundingErr != nil {
			t.Fatalf("funding error: %v", fundingErr)
		}

		got := readShipRow(t, pool, userID)
		if got.MaterialsBalance != 0 || got.Revision != 2 {
			t.Fatalf("after repair-first race = %+v, want materials=0 rev=2", got)
		}
		ledgers := readLedgerRows(t, pool, expID)
		if len(ledgers) != 1 || ledgers[0].Status != "REJECTED" || ledgers[0].MaterialsBalance != 0 || ledgers[0].HullHealth != got.HullHealth {
			t.Fatalf("ledger = %+v, want single REJECTED with post-repair snapshot", ledgers)
		}
		if gotCount := countOutboxByType(t, pool, events.ExpeditionFundingRejectedEventType); gotCount != 1 {
			t.Fatalf("funding_rejected count = %d, want 1", gotCount)
		}
		if gotCount := countOutboxByType(t, pool, events.ExpeditionFundingConfirmedEventType); gotCount != 0 {
			t.Fatalf("funding_confirmed count = %d, want 0", gotCount)
		}
		if snaps := readOutboxSnapshots(t, pool); len(snaps) != 1 || snaps[0].Revision != 2 {
			t.Fatalf("ship snapshots = %+v, want single rev=2 from repair only", snaps)
		}
	})

	t.Run("funding_wins_lock_prevents_repair_overspend", func(t *testing.T) {
		pool := pgtest.New(t, shipSchemaDir)
		userID := uuid.New()
		expID := uuid.New()
		// Deficit 10, balance 6: funding spends all 6, repair sees 0 balance and returns ErrInsufficientMaterials.
		provisionShip(t, pool, userID, 90, 6, 1)

		gate := pgtest.NewCommitGate(pool, 1)
		mgr := ship.NewManager(database.New(pool), pool, shipFactory)
		fundingHandler := consumer.NewExpeditionFundingRequestedHandler(gate, idempFactory)

		var wg sync.WaitGroup
		var repairErr, fundingErr error

		wg.Add(1)
		go func() {
			defer wg.Done()
			fundingErr = fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
				Version:           events.ExpeditionFundingVersion1,
				ExpeditionID:      expID.String(),
				UserID:            userID.String(),
				MaterialsInvested: 6,
			}))
		}()
		<-gate.Reached()

		wg.Add(1)
		go func() {
			defer wg.Done()
			_, repairErr = mgr.Repair(t.Context(), userID)
		}()

		time.Sleep(50 * time.Millisecond)
		gate.Release()
		wg.Wait()

		if fundingErr != nil {
			t.Fatalf("funding error: %v", fundingErr)
		}
		if !errors.Is(repairErr, ship.ErrInsufficientMaterials) {
			t.Fatalf("repair error = %v, want ErrInsufficientMaterials", repairErr)
		}

		got := readShipRow(t, pool, userID)
		if got != (shipRow{HullHealth: 90, MaterialsBalance: 0, Revision: 2}) {
			t.Fatalf("after funding-first race = %+v, want hull=90 materials=0 rev=2", got)
		}
		ledgers := readLedgerRows(t, pool, expID)
		if len(ledgers) != 1 || ledgers[0].Status != "CONFIRMED" || ledgers[0].MaterialsBalance != 0 {
			t.Fatalf("ledger = %+v, want single CONFIRMED", ledgers)
		}
		confirmed := readConfirmedEvents(t, pool)
		if len(confirmed) != 1 || confirmed[0].HullHealth != 90 || confirmed[0].MaterialsBalance != 0 {
			t.Fatalf("confirmed events = %+v", confirmed)
		}
		if snaps := readOutboxSnapshots(t, pool); len(snaps) != 1 || snaps[0].Revision != 2 || snaps[0].MaterialsBalance != 0 {
			t.Fatalf("ship snapshots = %+v, want single rev=2 from funding only", snaps)
		}
	})
}

func TestShipIntegration_FundingIdempotencyRejectionAndConflicts(t *testing.T) {
	pool := pgtest.New(t, shipSchemaDir)
	idempFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	fundingHandler := consumer.NewExpeditionFundingRequestedHandler(pool, idempFactory)

	userID := uuid.New()
	otherUserID := uuid.New()
	provisionShip(t, pool, userID, 80, 10, 1)
	provisionShip(t, pool, otherUserID, 100, 10, 1)

	t.Run("duplicate_same_event_id_new_event_id_and_post_prune_replay", func(t *testing.T) {
		expID := uuid.New()
		eventID := uuid.New()
		payload := events.ExpeditionFundingRequested{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expID.String(),
			UserID:            userID.String(),
			MaterialsInvested: 6,
		}

		// Initial debit.
		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, eventID, events.ExpeditionFundingRequestedEventType, payload)); err != nil {
			t.Fatalf("initial funding: %v", err)
		}
		// Same event_id replay (processed_events).
		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, eventID, events.ExpeditionFundingRequestedEventType, payload)); err != nil {
			t.Fatalf("same event_id replay: %v", err)
		}
		// Distinct event_id replay (ledger).
		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, payload)); err != nil {
			t.Fatalf("new event_id replay: %v", err)
		}
		// Simulate processed_events 30-day prune and replay original event_id (ledger).
		if _, err := pool.Exec(context.Background(), `DELETE FROM processed_events WHERE event_id = $1`, eventID); err != nil {
			t.Fatalf("prune processed_events: %v", err)
		}
		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, eventID, events.ExpeditionFundingRequestedEventType, payload)); err != nil {
			t.Fatalf("post-prune replay: %v", err)
		}

		if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 80, MaterialsBalance: 4, Revision: 2}) {
			t.Fatalf("ship after replays = %+v, want hull=80 materials=4 rev=2", got)
		}
		if n := len(readLedgerRows(t, pool, expID)); n != 1 {
			t.Fatalf("ledger count = %d, want 1", n)
		}
		if n := countOutboxByType(t, pool, events.ExpeditionFundingConfirmedEventType); n != 1 {
			t.Fatalf("confirmed outbox count = %d, want 1", n)
		}
		if snaps := readOutboxSnapshots(t, pool); len(snaps) != 1 || snaps[0].Revision != 2 {
			t.Fatalf("ship snapshots = %+v, want 1 snapshot at rev=2", snaps)
		}
	})

	t.Run("insufficient_materials_rejection_and_late_replay_after_topup", func(t *testing.T) {
		expID := uuid.New()
		payload := events.ExpeditionFundingRequested{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expID.String(),
			UserID:            userID.String(),
			MaterialsInvested: 5, // Balance is currently 4.
		}

		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, payload)); err != nil {
			t.Fatalf("rejected funding: %v", err)
		}
		if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 80, MaterialsBalance: 4, Revision: 2}) {
			t.Fatalf("rejection mutated ship: %+v", got)
		}
		ledgers := readLedgerRows(t, pool, expID)
		if len(ledgers) != 1 || ledgers[0].Status != "REJECTED" || ledgers[0].HullHealth != 80 || ledgers[0].MaterialsBalance != 4 {
			t.Fatalf("rejected ledger = %+v", ledgers)
		}
		rejected := readRejectedEvents(t, pool)
		if len(rejected) != 1 || rejected[0].Reason != events.ExpeditionFundingRejectReasonInsufficientMaterials {
			t.Fatalf("rejected events = %+v", rejected)
		}
		if snaps := readOutboxSnapshots(t, pool); len(snaps) != 1 {
			t.Fatalf("rejection emitted ship.status_updated: got %d snapshots, want 1", len(snaps))
		}

		// Top up balance and replay the already-rejected expedition_id with a new event_id.
		dailyCompleted := consumer.NewDailyCompletedHandler(pool, idempFactory)
		if err := dailyCompleted(t.Context(), "daily.completed", marshalEnvelope(t, uuid.New(), "daily.completed", events.DailyCompleted{
			Version: 1, UserID: userID.String(), DailyID: uuid.New().String(), RewardMaterials: 10,
		})); err != nil {
			t.Fatalf("top up daily.completed: %v", err)
		}
		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, payload)); err != nil {
			t.Fatalf("replay rejected funding after topup: %v", err)
		}
		if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 80, MaterialsBalance: 14, Revision: 3}) {
			t.Fatalf("late replay after rejection mutated ship: %+v", got)
		}
		if n := countOutboxByType(t, pool, events.ExpeditionFundingRejectedEventType); n != 1 {
			t.Fatalf("rejected outbox count = %d, want 1", n)
		}
		if n := countOutboxByType(t, pool, events.ExpeditionFundingConfirmedEventType); n != 1 {
			t.Fatalf("confirmed outbox count = %d, want 1", n)
		}
	})

	t.Run("conflicting_expedition_id_replays_fail_non_retryably", func(t *testing.T) {
		expID := uuid.New()
		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: expID.String(), UserID: userID.String(), MaterialsInvested: 2,
		})); err != nil {
			t.Fatalf("seed funding: %v", err)
		}
		beforeShip := readShipRow(t, pool, userID)
		beforeOther := readShipRow(t, pool, otherUserID)
		beforeConfirmed := countOutboxByType(t, pool, events.ExpeditionFundingConfirmedEventType)
		beforeSnaps := len(readOutboxSnapshots(t, pool))

		// Mismatched materials_invested.
		errAmt := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: expID.String(), UserID: userID.String(), MaterialsInvested: 3,
		}))
		if errAmt == nil || events.IsRetryable(errAmt) {
			t.Fatalf("mismatched amount err = %v, want non-retryable", errAmt)
		}

		// Mismatched user_id.
		errUser := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: expID.String(), UserID: otherUserID.String(), MaterialsInvested: 2,
		}))
		if errUser == nil || events.IsRetryable(errUser) {
			t.Fatalf("mismatched user err = %v, want non-retryable", errUser)
		}

		if got := readShipRow(t, pool, userID); got != beforeShip {
			t.Fatalf("conflict mutated ship: got %+v, want %+v", got, beforeShip)
		}
		if got := readShipRow(t, pool, otherUserID); got != beforeOther {
			t.Fatalf("conflict mutated other ship: got %+v, want %+v", got, beforeOther)
		}
		if got := countOutboxByType(t, pool, events.ExpeditionFundingConfirmedEventType); got != beforeConfirmed {
			t.Fatalf("conflict added confirmed event: %d != %d", got, beforeConfirmed)
		}
		if got := len(readOutboxSnapshots(t, pool)); got != beforeSnaps {
			t.Fatalf("conflict added ship snapshot: %d != %d", got, beforeSnaps)
		}
	})

	t.Run("concurrent_duplicate_expedition_id_same_user_acks_both_and_debits_once", func(t *testing.T) {
		expID := uuid.New()
		beforeConfirmed := countOutboxByType(t, pool, events.ExpeditionFundingConfirmedEventType)
		beforeSnaps := len(readOutboxSnapshots(t, pool))
		payload := events.ExpeditionFundingRequested{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expID.String(),
			UserID:            otherUserID.String(),
			MaterialsInvested: 4,
		}
		gate := pgtest.NewCommitGate(pool, 1)
		gated := consumer.NewExpeditionFundingRequestedHandler(gate, idempFactory)

		var wg sync.WaitGroup
		errs := make(chan error, 2)

		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- gated(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, payload))
		}()
		<-gate.Reached()

		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- gated(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, payload))
		}()

		time.Sleep(50 * time.Millisecond)
		gate.Release()
		wg.Wait()
		close(errs)

		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent duplicate funding error: %v", err)
			}
		}
		if got := readShipRow(t, pool, otherUserID); got != (shipRow{HullHealth: 100, MaterialsBalance: 6, Revision: 2}) {
			t.Fatalf("other ship after concurrent duplicate = %+v, want hull=100 materials=6 rev=2", got)
		}
		if n := len(readLedgerRows(t, pool, expID)); n != 1 {
			t.Fatalf("ledger rows = %d, want 1", n)
		}
		if got := countOutboxByType(t, pool, events.ExpeditionFundingConfirmedEventType); got != beforeConfirmed+1 {
			t.Fatalf("confirmed outbox count = %d, want %d", got, beforeConfirmed+1)
		}
		if got := len(readOutboxSnapshots(t, pool)); got != beforeSnaps+1 {
			t.Fatalf("ship snapshot outbox count = %d, want %d", got, beforeSnaps+1)
		}
	})

	t.Run("commit_failure_rolls_back_ship_ledger_and_outbox", func(t *testing.T) {
		expID := uuid.New()
		beforeShip := readShipRow(t, pool, otherUserID)
		beforeConfirmed := countOutboxByType(t, pool, events.ExpeditionFundingConfirmedEventType)
		eventID := uuid.New()

		failStarter := pgtest.NewCommitFailure(pool, errors.New("simulated commit failure"))
		failHandler := consumer.NewExpeditionFundingRequestedHandler(failStarter, idempFactory)
		if err := failHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, eventID, events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: expID.String(), UserID: otherUserID.String(), MaterialsInvested: 3,
		})); err == nil {
			t.Fatal("expected commit failure error")
		}

		if got := readShipRow(t, pool, otherUserID); got != beforeShip {
			t.Fatalf("commit failure mutated ship: %+v != %+v", got, beforeShip)
		}
		if n := len(readLedgerRows(t, pool, expID)); n != 0 {
			t.Fatalf("commit failure wrote %d ledger rows", n)
		}
		if got := countOutboxByType(t, pool, events.ExpeditionFundingConfirmedEventType); got != beforeConfirmed {
			t.Fatalf("commit failure staged confirmed event: %d != %d", got, beforeConfirmed)
		}
	})
}
