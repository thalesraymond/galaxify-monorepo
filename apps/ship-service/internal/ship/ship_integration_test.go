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

func countOutboxByField(t *testing.T, pool *pgxpool.Pool, eventType, field, value string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(
		context.Background(),
		`SELECT COUNT(*) FROM outbox WHERE event_type = $1 AND payload->>$2 = $3`,
		eventType, field, value,
	).Scan(&n); err != nil {
		t.Fatalf("count outbox %s where %s=%s: %v", eventType, field, value, err)
	}
	return n
}

func countProcessedEvent(t *testing.T, pool *pgxpool.Pool, eventID uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM processed_events WHERE event_id = $1`, eventID).Scan(&n); err != nil {
		t.Fatalf("count processed_events %s: %v", eventID, err)
	}
	return n
}

func readOutboxEvents[T any](t *testing.T, pool *pgxpool.Pool, eventType, field, value string) []T {
	t.Helper()
	rows, err := pool.Query(
		context.Background(),
		`SELECT payload FROM outbox WHERE event_type = $1 AND payload->>$2 = $3 ORDER BY id ASC`,
		eventType, field, value,
	)
	if err != nil {
		t.Fatalf("query outbox %s: %v", eventType, err)
	}
	defer rows.Close()
	var out []T
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan %s payload: %v", eventType, err)
		}
		var ev T
		if err := json.Unmarshal(raw, &ev); err != nil {
			t.Fatalf("unmarshal %s payload: %v", eventType, err)
		}
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate %s outbox: %v", eventType, err)
	}
	return out
}

func waitForBlockedTx(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var blocked int
		if err := pool.QueryRow(
			context.Background(),
			`SELECT COUNT(*) FROM pg_stat_activity WHERE datname = current_database() AND state = 'active' AND wait_event_type = 'Lock'`,
		).Scan(&blocked); err != nil {
			t.Fatalf("query pg_stat_activity: %v", err)
		}
		if blocked > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for contending transaction to block on PostgreSQL row lock")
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

	cases := []struct {
		name          string
		startHull     int32
		startMaterial int32
		wantHull      int32
		wantSecondErr error
	}{
		{
			name:          "second_repair_sees_full_hull",
			startHull:     90,
			startMaterial: 10,
			wantHull:      100, // min roll sum for 10 materials is 30 > deficit 10
			wantSecondErr: ship.ErrHullFull,
		},
		{
			name:          "second_repair_sees_insufficient_materials",
			startHull:     50,
			startMaterial: 5,
			wantHull:      -1, // max roll sum for 5 materials is 40 < deficit 50; hull stays < 100
			wantSecondErr: ship.ErrInsufficientMaterials,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			userID := uuid.New()
			provisionShip(t, pool, userID, tc.startHull, tc.startMaterial, 1)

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

			waitForBlockedTx(t, pool)
			gate.Release()
			wg.Wait()
			close(results)

			var successes, expectedRejects int
			for err := range results {
				switch {
				case err == nil:
					successes++
				case errors.Is(err, tc.wantSecondErr):
					expectedRejects++
				default:
					t.Fatalf("unexpected concurrent repair error: %v (want nil or %v)", err, tc.wantSecondErr)
				}
			}
			if successes != 1 || expectedRejects != 1 {
				t.Fatalf("successes=%d expectedRejects=%d, want 1 and 1", successes, expectedRejects)
			}

			got := readShipRow(t, pool, userID)
			if got.MaterialsBalance != 0 || got.Revision != 2 {
				t.Fatalf("after concurrent repairs = %+v, want materials=0 rev=2", got)
			}
			if tc.wantHull >= 0 && got.HullHealth != tc.wantHull {
				t.Fatalf("hull_health = %d, want %d", got.HullHealth, tc.wantHull)
			}
			if tc.wantHull < 0 && got.HullHealth >= 100 {
				t.Fatalf("hull_health = %d, want < 100", got.HullHealth)
			}
			snaps := readOutboxEvents[events.ShipStatusUpdated](t, pool, "ship.status_updated", "user_id", userID.String())
			if len(snaps) != 1 || snaps[0].Revision != 2 || snaps[0].MaterialsBalance != 0 || snaps[0].HullHealth != int(got.HullHealth) {
				t.Fatalf("unexpected snapshots after concurrent repairs: %+v", snaps)
			}
		})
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

		fundingEnv := marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expID.String(),
			UserID:            userID.String(),
			MaterialsInvested: 6,
		})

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
			fundingErr = fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, fundingEnv)
		}()

		waitForBlockedTx(t, pool)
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
		rejected := readOutboxEvents[events.ExpeditionFundingRejected](t, pool, events.ExpeditionFundingRejectedEventType, "expedition_id", expID.String())
		wantRejected := events.ExpeditionFundingRejected{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expID.String(),
			UserID:            userID.String(),
			MaterialsInvested: 6,
			Reason:            events.ExpeditionFundingRejectReasonInsufficientMaterials,
		}
		if len(rejected) != 1 || rejected[0] != wantRejected {
			t.Fatalf("rejected events = %+v, want [%+v]", rejected, wantRejected)
		}
		if gotCount := countOutboxByField(t, pool, events.ExpeditionFundingConfirmedEventType, "expedition_id", expID.String()); gotCount != 0 {
			t.Fatalf("funding_confirmed count = %d, want 0", gotCount)
		}
		if snaps := readOutboxEvents[events.ShipStatusUpdated](t, pool, "ship.status_updated", "user_id", userID.String()); len(snaps) != 1 || snaps[0].Revision != 2 {
			t.Fatalf("ship snapshots = %+v, want single rev=2 from repair only", snaps)
		}
	})

	t.Run("funding_wins_lock_prevents_repair_overspend", func(t *testing.T) {
		pool := pgtest.New(t, shipSchemaDir)
		userID := uuid.New()
		expID := uuid.New()
		// Deficit 10, balance 6: funding spends all 6, repair sees 0 balance and returns ErrInsufficientMaterials.
		provisionShip(t, pool, userID, 90, 6, 1)

		fundingEnv := marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expID.String(),
			UserID:            userID.String(),
			MaterialsInvested: 6,
		})

		gate := pgtest.NewCommitGate(pool, 1)
		mgr := ship.NewManager(database.New(pool), pool, shipFactory)
		fundingHandler := consumer.NewExpeditionFundingRequestedHandler(gate, idempFactory)

		var wg sync.WaitGroup
		var repairErr, fundingErr error

		wg.Add(1)
		go func() {
			defer wg.Done()
			fundingErr = fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, fundingEnv)
		}()
		<-gate.Reached()

		wg.Add(1)
		go func() {
			defer wg.Done()
			_, repairErr = mgr.Repair(t.Context(), userID)
		}()

		waitForBlockedTx(t, pool)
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
		confirmed := readOutboxEvents[events.ExpeditionFundingConfirmed](t, pool, events.ExpeditionFundingConfirmedEventType, "expedition_id", expID.String())
		wantConfirmed := events.ExpeditionFundingConfirmed{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expID.String(),
			UserID:            userID.String(),
			MaterialsInvested: 6,
			HullHealth:        90,
			MaterialsBalance:  0,
		}
		if len(confirmed) != 1 || confirmed[0] != wantConfirmed {
			t.Fatalf("confirmed events = %+v, want [%+v]", confirmed, wantConfirmed)
		}
		if gotCount := countOutboxByField(t, pool, events.ExpeditionFundingRejectedEventType, "expedition_id", expID.String()); gotCount != 0 {
			t.Fatalf("funding_rejected count = %d, want 0", gotCount)
		}
		if snaps := readOutboxEvents[events.ShipStatusUpdated](t, pool, "ship.status_updated", "user_id", userID.String()); len(snaps) != 1 || snaps[0].Revision != 2 || snaps[0].MaterialsBalance != 0 {
			t.Fatalf("ship snapshots = %+v, want single rev=2 from funding only", snaps)
		}
	})
}

func TestShipIntegration_FundingIdempotencyRejectionAndConflicts(t *testing.T) {
	pool := pgtest.New(t, shipSchemaDir)
	idempFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	fundingHandler := consumer.NewExpeditionFundingRequestedHandler(pool, idempFactory)

	t.Run("duplicate_same_event_id_new_event_id_and_post_prune_replay", func(t *testing.T) {
		userID := uuid.New()
		expID := uuid.New()
		eventID := uuid.New()
		provisionShip(t, pool, userID, 80, 10, 1)

		payload := events.ExpeditionFundingRequested{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expID.String(),
			UserID:            userID.String(),
			MaterialsInvested: 6,
		}

		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, eventID, events.ExpeditionFundingRequestedEventType, payload)); err != nil {
			t.Fatalf("initial funding: %v", err)
		}
		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, eventID, events.ExpeditionFundingRequestedEventType, payload)); err != nil {
			t.Fatalf("same event_id replay: %v", err)
		}
		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, payload)); err != nil {
			t.Fatalf("new event_id replay: %v", err)
		}
		// Simulate processed_events 30-day prune and replay original event_id (ledger catches it).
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
		if n := countOutboxByField(t, pool, events.ExpeditionFundingConfirmedEventType, "expedition_id", expID.String()); n != 1 {
			t.Fatalf("confirmed outbox count = %d, want 1", n)
		}
		if snaps := readOutboxEvents[events.ShipStatusUpdated](t, pool, "ship.status_updated", "user_id", userID.String()); len(snaps) != 1 || snaps[0].Revision != 2 {
			t.Fatalf("ship snapshots = %+v, want 1 snapshot at rev=2", snaps)
		}
	})

	t.Run("insufficient_materials_rejection_and_late_replay_after_topup", func(t *testing.T) {
		userID := uuid.New()
		expID := uuid.New()
		provisionShip(t, pool, userID, 80, 4, 1)

		payload := events.ExpeditionFundingRequested{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expID.String(),
			UserID:            userID.String(),
			MaterialsInvested: 5,
		}

		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, payload)); err != nil {
			t.Fatalf("rejected funding: %v", err)
		}
		if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 80, MaterialsBalance: 4, Revision: 1}) {
			t.Fatalf("rejection mutated ship: %+v", got)
		}
		ledgers := readLedgerRows(t, pool, expID)
		if len(ledgers) != 1 || ledgers[0].Status != "REJECTED" || ledgers[0].HullHealth != 80 || ledgers[0].MaterialsBalance != 4 {
			t.Fatalf("rejected ledger = %+v", ledgers)
		}
		rejected := readOutboxEvents[events.ExpeditionFundingRejected](t, pool, events.ExpeditionFundingRejectedEventType, "expedition_id", expID.String())
		if len(rejected) != 1 || rejected[0].Reason != events.ExpeditionFundingRejectReasonInsufficientMaterials {
			t.Fatalf("rejected events = %+v", rejected)
		}
		if snaps := readOutboxEvents[events.ShipStatusUpdated](t, pool, "ship.status_updated", "user_id", userID.String()); len(snaps) != 0 {
			t.Fatalf("rejection emitted ship.status_updated: got %d snapshots, want 0", len(snaps))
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
		if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 80, MaterialsBalance: 14, Revision: 2}) {
			t.Fatalf("late replay after rejection mutated ship: %+v", got)
		}
		if n := countOutboxByField(t, pool, events.ExpeditionFundingRejectedEventType, "expedition_id", expID.String()); n != 1 {
			t.Fatalf("rejected outbox count = %d, want 1", n)
		}
		if n := countOutboxByField(t, pool, events.ExpeditionFundingConfirmedEventType, "expedition_id", expID.String()); n != 0 {
			t.Fatalf("confirmed outbox count = %d, want 0", n)
		}
	})

	t.Run("conflicting_expedition_id_replays_fail_non_retryably", func(t *testing.T) {
		userID := uuid.New()
		otherUserID := uuid.New()
		provisionShip(t, pool, userID, 80, 10, 1)
		provisionShip(t, pool, otherUserID, 100, 10, 1)

		// Conflict against CONFIRMED ledger row.
		confirmedExpID := uuid.New()
		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: confirmedExpID.String(), UserID: userID.String(), MaterialsInvested: 2,
		})); err != nil {
			t.Fatalf("seed confirmed funding: %v", err)
		}

		// Conflict against REJECTED ledger row.
		rejectedExpID := uuid.New()
		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: rejectedExpID.String(), UserID: userID.String(), MaterialsInvested: 99,
		})); err != nil {
			t.Fatalf("seed rejected funding: %v", err)
		}

		beforeShip := readShipRow(t, pool, userID)
		beforeOther := readShipRow(t, pool, otherUserID)
		beforeConfirmed := countOutboxByField(t, pool, events.ExpeditionFundingConfirmedEventType, "expedition_id", confirmedExpID.String())
		beforeRejected := countOutboxByField(t, pool, events.ExpeditionFundingRejectedEventType, "expedition_id", rejectedExpID.String())
		beforeSnaps := len(readOutboxEvents[events.ShipStatusUpdated](t, pool, "ship.status_updated", "user_id", userID.String()))

		amtEventID := uuid.New()
		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, amtEventID, events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: confirmedExpID.String(), UserID: userID.String(), MaterialsInvested: 3,
		})); err == nil || events.IsRetryable(err) {
			t.Fatalf("mismatched amount err = %v, want non-retryable", err)
		}

		userEventID := uuid.New()
		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, userEventID, events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: confirmedExpID.String(), UserID: otherUserID.String(), MaterialsInvested: 2,
		})); err == nil || events.IsRetryable(err) {
			t.Fatalf("mismatched user err = %v, want non-retryable", err)
		}

		rejConflictEventID := uuid.New()
		if err := fundingHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, rejConflictEventID, events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: rejectedExpID.String(), UserID: userID.String(), MaterialsInvested: 1,
		})); err == nil || events.IsRetryable(err) {
			t.Fatalf("rejected ledger conflict err = %v, want non-retryable", err)
		}

		for _, evID := range []uuid.UUID{amtEventID, userEventID, rejConflictEventID} {
			if n := countProcessedEvent(t, pool, evID); n != 0 {
				t.Fatalf("conflicting event %s was recorded in processed_events (%d)", evID, n)
			}
		}
		if got := readShipRow(t, pool, userID); got != beforeShip {
			t.Fatalf("conflict mutated ship: got %+v, want %+v", got, beforeShip)
		}
		if got := readShipRow(t, pool, otherUserID); got != beforeOther {
			t.Fatalf("conflict mutated other ship: got %+v, want %+v", got, beforeOther)
		}
		if got := countOutboxByField(t, pool, events.ExpeditionFundingConfirmedEventType, "expedition_id", confirmedExpID.String()); got != beforeConfirmed {
			t.Fatalf("conflict added confirmed event: %d != %d", got, beforeConfirmed)
		}
		if got := countOutboxByField(t, pool, events.ExpeditionFundingRejectedEventType, "expedition_id", rejectedExpID.String()); got != beforeRejected {
			t.Fatalf("conflict added rejected event: %d != %d", got, beforeRejected)
		}
		if got := len(readOutboxEvents[events.ShipStatusUpdated](t, pool, "ship.status_updated", "user_id", userID.String())); got != beforeSnaps {
			t.Fatalf("conflict added ship snapshot: %d != %d", got, beforeSnaps)
		}
	})

	t.Run("concurrent_duplicate_expedition_id_same_user_acks_both_and_debits_once", func(t *testing.T) {
		userID := uuid.New()
		expID := uuid.New()
		provisionShip(t, pool, userID, 100, 10, 1)

		payload := events.ExpeditionFundingRequested{
			Version:           events.ExpeditionFundingVersion1,
			ExpeditionID:      expID.String(),
			UserID:            userID.String(),
			MaterialsInvested: 4,
		}
		env1 := marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, payload)
		env2 := marshalEnvelope(t, uuid.New(), events.ExpeditionFundingRequestedEventType, payload)

		gate := pgtest.NewCommitGate(pool, 1)
		gated := consumer.NewExpeditionFundingRequestedHandler(gate, idempFactory)

		var wg sync.WaitGroup
		errs := make(chan error, 2)

		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- gated(t.Context(), events.ExpeditionFundingRequestedEventType, env1)
		}()
		<-gate.Reached()

		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- gated(t.Context(), events.ExpeditionFundingRequestedEventType, env2)
		}()

		waitForBlockedTx(t, pool)
		gate.Release()
		wg.Wait()
		close(errs)

		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent duplicate funding error: %v", err)
			}
		}
		if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 100, MaterialsBalance: 6, Revision: 2}) {
			t.Fatalf("ship after concurrent duplicate = %+v, want hull=100 materials=6 rev=2", got)
		}
		if n := len(readLedgerRows(t, pool, expID)); n != 1 {
			t.Fatalf("ledger rows = %d, want 1", n)
		}
		if got := countOutboxByField(t, pool, events.ExpeditionFundingConfirmedEventType, "expedition_id", expID.String()); got != 1 {
			t.Fatalf("confirmed outbox count = %d, want 1", got)
		}
		if got := len(readOutboxEvents[events.ShipStatusUpdated](t, pool, "ship.status_updated", "user_id", userID.String())); got != 1 {
			t.Fatalf("ship snapshot outbox count = %d, want 1", got)
		}
	})

	t.Run("concurrent_duplicate_expedition_id_cross_user_conflicts_non_retryably", func(t *testing.T) {
		userA := uuid.New()
		userB := uuid.New()
		expID := uuid.New()
		eventA := uuid.New()
		eventB := uuid.New()
		provisionShip(t, pool, userA, 100, 10, 1)
		provisionShip(t, pool, userB, 100, 10, 1)

		envA := marshalEnvelope(t, eventA, events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: expID.String(), UserID: userA.String(), MaterialsInvested: 4,
		})
		envB := marshalEnvelope(t, eventB, events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: expID.String(), UserID: userB.String(), MaterialsInvested: 4,
		})

		gate := pgtest.NewCommitGate(pool, 1)
		gated := consumer.NewExpeditionFundingRequestedHandler(gate, idempFactory)

		var wg sync.WaitGroup
		var errA, errB error

		wg.Add(1)
		go func() {
			defer wg.Done()
			errA = gated(t.Context(), events.ExpeditionFundingRequestedEventType, envA)
		}()
		<-gate.Reached()

		wg.Add(1)
		go func() {
			defer wg.Done()
			errB = gated(t.Context(), events.ExpeditionFundingRequestedEventType, envB)
		}()

		waitForBlockedTx(t, pool)
		gate.Release()
		wg.Wait()

		if errA != nil {
			t.Fatalf("winner error = %v, want nil", errA)
		}
		if errB == nil || events.IsRetryable(errB) {
			t.Fatalf("loser error = %v, want non-retryable PK conflict", errB)
		}
		if got := readShipRow(t, pool, userA); got != (shipRow{HullHealth: 100, MaterialsBalance: 6, Revision: 2}) {
			t.Fatalf("winner ship = %+v, want hull=100 materials=6 rev=2", got)
		}
		if got := readShipRow(t, pool, userB); got != (shipRow{HullHealth: 100, MaterialsBalance: 10, Revision: 1}) {
			t.Fatalf("loser ship mutated: %+v", got)
		}
		if n := countProcessedEvent(t, pool, eventA); n != 1 {
			t.Fatalf("winner processed_events = %d, want 1", n)
		}
		if n := countProcessedEvent(t, pool, eventB); n != 0 {
			t.Fatalf("loser processed_events = %d, want 0", n)
		}
		if n := len(readLedgerRows(t, pool, expID)); n != 1 {
			t.Fatalf("ledger rows = %d, want 1", n)
		}
		if n := countOutboxByField(t, pool, events.ExpeditionFundingConfirmedEventType, "expedition_id", expID.String()); n != 1 {
			t.Fatalf("confirmed outbox count = %d, want 1", n)
		}
		if n := countOutboxByField(t, pool, "ship.status_updated", "user_id", userB.String()); n != 0 {
			t.Fatalf("loser ship emitted ship.status_updated (%d)", n)
		}
	})

	t.Run("commit_failure_rolls_back_ship_ledger_and_outbox", func(t *testing.T) {
		userID := uuid.New()
		expID := uuid.New()
		eventID := uuid.New()
		provisionShip(t, pool, userID, 100, 10, 1)

		failStarter := pgtest.NewCommitFailure(pool, errors.New("simulated commit failure"))
		failHandler := consumer.NewExpeditionFundingRequestedHandler(failStarter, idempFactory)
		if err := failHandler(t.Context(), events.ExpeditionFundingRequestedEventType, marshalEnvelope(t, eventID, events.ExpeditionFundingRequestedEventType, events.ExpeditionFundingRequested{
			Version: events.ExpeditionFundingVersion1, ExpeditionID: expID.String(), UserID: userID.String(), MaterialsInvested: 3,
		})); err == nil {
			t.Fatal("expected commit failure error")
		}

		if got := readShipRow(t, pool, userID); got != (shipRow{HullHealth: 100, MaterialsBalance: 10, Revision: 1}) {
			t.Fatalf("commit failure mutated ship: %+v", got)
		}
		if n := countProcessedEvent(t, pool, eventID); n != 0 {
			t.Fatalf("commit failure recorded processed_events (%d)", n)
		}
		if n := len(readLedgerRows(t, pool, expID)); n != 0 {
			t.Fatalf("commit failure wrote %d ledger rows", n)
		}
		if got := countOutboxByField(t, pool, events.ExpeditionFundingConfirmedEventType, "expedition_id", expID.String()); got != 0 {
			t.Fatalf("commit failure staged confirmed event: %d", got)
		}
		if got := countOutboxByField(t, pool, "ship.status_updated", "user_id", userID.String()); got != 0 {
			t.Fatalf("commit failure staged ship.status_updated: %d", got)
		}
	})
}
