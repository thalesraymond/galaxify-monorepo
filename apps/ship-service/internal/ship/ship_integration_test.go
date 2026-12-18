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
