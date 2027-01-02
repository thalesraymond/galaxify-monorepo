//go:build integration

package consumer_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/consumer"
	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

const expeditionSchemaDir = "../../sql/schema"

type cacheRow struct {
	HullHealth       int32
	MaterialsBalance int32
	Revision         int64
	UpdatedAt        time.Time
}

func readCacheRow(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID) (cacheRow, bool) {
	t.Helper()
	var row cacheRow
	err := pool.QueryRow(
		context.Background(),
		`SELECT hull_health, materials_balance, revision, updated_at FROM user_ship_state_cache WHERE user_id = $1`,
		userID,
	).Scan(&row.HullHealth, &row.MaterialsBalance, &row.Revision, &row.UpdatedAt)
	if err == pgx.ErrNoRows {
		return cacheRow{}, false
	}
	if err != nil {
		t.Fatalf("read cache row: %v", err)
	}
	return row, true
}

func countProcessedEvent(t *testing.T, pool *pgxpool.Pool, eventID uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM processed_events WHERE event_id = $1`, eventID).Scan(&n); err != nil {
		t.Fatalf("count processed_events: %v", err)
	}
	return n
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

func TestShipStatusUpdatedIntegration_NewerThenOlderAndEqualRevision(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	storeFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	handler := consumer.NewShipStatusUpdatedHandler(
		pool,
		storeFactory,
		events.WithSchemaValidation(events.DefaultSchemaValidator()),
	)

	userID := uuid.New()

	// 1. Newer revision (rev 2: hull 90, materials 50) arrives first.
	ev2 := uuid.New()
	if err := handler(t.Context(), "ship.status_updated", marshalEnvelope(t, ev2, "ship.status_updated", events.ShipStatusUpdated{
		Version:          events.ShipStatusUpdatedVersion2,
		UserID:           userID.String(),
		HullHealth:       90,
		MaterialsBalance: 50,
		Revision:         2,
	})); err != nil {
		t.Fatalf("apply rev 2: %v", err)
	}

	afterRev2, ok := readCacheRow(t, pool, userID)
	if !ok {
		t.Fatal("expected cache row after rev 2")
	}
	if afterRev2.HullHealth != 90 || afterRev2.MaterialsBalance != 50 || afterRev2.Revision != 2 {
		t.Fatalf("after rev 2 = %+v, want hull=90 materials=50 rev=2", afterRev2)
	}

	// 2. Older revision (rev 1: hull 70, materials 20) arrives later -> must be a no-op.
	ev1 := uuid.New()
	if err := handler(t.Context(), "ship.status_updated", marshalEnvelope(t, ev1, "ship.status_updated", events.ShipStatusUpdated{
		Version:          events.ShipStatusUpdatedVersion2,
		UserID:           userID.String(),
		HullHealth:       70,
		MaterialsBalance: 20,
		Revision:         1,
	})); err != nil {
		t.Fatalf("stale rev 1 should return nil, got: %v", err)
	}

	afterRev1, ok := readCacheRow(t, pool, userID)
	if !ok {
		t.Fatal("expected cache row after rev 1")
	}
	if afterRev1.HullHealth != 90 || afterRev1.MaterialsBalance != 50 || afterRev1.Revision != 2 {
		t.Fatalf("stale rev 1 overwrote cache: got %+v, want hull=90 materials=50 rev=2", afterRev1)
	}
	if !afterRev1.UpdatedAt.Equal(afterRev2.UpdatedAt) {
		t.Fatalf("stale rev 1 changed updated_at: got %v, want %v", afterRev1.UpdatedAt, afterRev2.UpdatedAt)
	}
	if got := countProcessedEvent(t, pool, ev1); got != 1 {
		t.Fatalf("stale rev 1 processed_events count = %d, want 1", got)
	}

	// 3. Equal revision (rev 2 with different values) -> must be a no-op, updated_at unchanged.
	ev2Dup := uuid.New()
	if err := handler(t.Context(), "ship.status_updated", marshalEnvelope(t, ev2Dup, "ship.status_updated", events.ShipStatusUpdated{
		Version:          events.ShipStatusUpdatedVersion2,
		UserID:           userID.String(),
		HullHealth:       10,
		MaterialsBalance: 5,
		Revision:         2,
	})); err != nil {
		t.Fatalf("equal rev 2 should return nil, got: %v", err)
	}

	afterEqual, _ := readCacheRow(t, pool, userID)
	if afterEqual.HullHealth != 90 || afterEqual.MaterialsBalance != 50 || afterEqual.Revision != 2 {
		t.Fatalf("equal rev 2 overwrote cache: got %+v, want hull=90 materials=50 rev=2", afterEqual)
	}
	if !afterEqual.UpdatedAt.Equal(afterRev2.UpdatedAt) {
		t.Fatalf("equal rev 2 changed updated_at: got %v, want %v", afterEqual.UpdatedAt, afterRev2.UpdatedAt)
	}
	if got := countProcessedEvent(t, pool, ev2Dup); got != 1 {
		t.Fatalf("equal rev 2 processed_events count = %d, want 1", got)
	}

	// 4. Duplicate event ID -> skipped cleanly without changing cache or updated_at.
	if err := handler(t.Context(), "ship.status_updated", marshalEnvelope(t, ev2, "ship.status_updated", events.ShipStatusUpdated{
		Version:          events.ShipStatusUpdatedVersion2,
		UserID:           userID.String(),
		HullHealth:       1,
		MaterialsBalance: 1,
		Revision:         99,
	})); err != nil {
		t.Fatalf("duplicate event_id should return nil, got: %v", err)
	}
	afterDup, _ := readCacheRow(t, pool, userID)
	if afterDup.HullHealth != 90 || afterDup.MaterialsBalance != 50 || afterDup.Revision != 2 || !afterDup.UpdatedAt.Equal(afterRev2.UpdatedAt) {
		t.Fatalf("duplicate event_id mutated cache: %+v", afterDup)
	}
}

func TestShipStatusUpdatedIntegration_ConcurrentDeliveries(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	storeFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }

	userID := uuid.New()
	validator := events.DefaultSchemaValidator()
	// Seed row first so both concurrent transactions contend on the existing row lock.
	seedHandler := consumer.NewUserCreatedHandler(pool, storeFactory, events.WithSchemaValidation(validator))
	if err := seedHandler(t.Context(), "user.created", marshalEnvelope(t, uuid.New(), "user.created", events.UserCreated{
		Version:  1,
		UserID:   userID.String(),
		Email:    "pilot@galaxify.io",
		Username: "pilot",
	})); err != nil {
		t.Fatalf("seed user: %v", err)
	}

	gate := pgtest.NewCommitGate(pool, 1)
	gatedHandler := consumer.NewShipStatusUpdatedHandler(gate, storeFactory, events.WithSchemaValidation(validator))

	var wg sync.WaitGroup
	errs := make(chan error, 2)

	// Goroutine 1: rev 5 (held at commit gate after executing UpsertShipCache)
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- gatedHandler(t.Context(), "ship.status_updated", marshalEnvelope(t, uuid.New(), "ship.status_updated", events.ShipStatusUpdated{
			Version:          events.ShipStatusUpdatedVersion2,
			UserID:           userID.String(),
			HullHealth:       80,
			MaterialsBalance: 40,
			Revision:         5,
		}))
	}()

	<-gate.Reached()

	// Goroutine 2: rev 3 (blocks on row lock until rev 5 commits, then sees rev 5 >= 3 and skips)
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- gatedHandler(t.Context(), "ship.status_updated", marshalEnvelope(t, uuid.New(), "ship.status_updated", events.ShipStatusUpdated{
			Version:          events.ShipStatusUpdatedVersion2,
			UserID:           userID.String(),
			HullHealth:       20,
			MaterialsBalance: 10,
			Revision:         3,
		}))
	}()

	time.Sleep(50 * time.Millisecond)
	gate.Release()
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent handler error: %v", err)
		}
	}

	row, ok := readCacheRow(t, pool, userID)
	if !ok {
		t.Fatal("expected cache row")
	}
	if row.HullHealth != 80 || row.MaterialsBalance != 40 || row.Revision != 5 {
		t.Fatalf("concurrent result = %+v, want hull=80 materials=40 rev=5", row)
	}
}

func TestShipStatusUpdatedIntegration_LegacyAndValidationAndBootstrapOrder(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	storeFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	validator := events.DefaultSchemaValidator()
	shipHandler := consumer.NewShipStatusUpdatedHandler(pool, storeFactory, events.WithSchemaValidation(validator))
	userHandler := consumer.NewUserCreatedHandler(pool, storeFactory, events.WithSchemaValidation(validator))

	// Legacy v1 on uninitialized user: acknowledged, no cache row created, processed_events recorded.
	v1User := uuid.New()
	v1Event := uuid.New()
	if err := shipHandler(t.Context(), "ship.status_updated", marshalEnvelope(t, v1Event, "ship.status_updated", events.ShipStatusUpdated{
		Version:          1,
		UserID:           v1User.String(),
		HullHealth:       55,
		MaterialsBalance: 99,
	})); err != nil {
		t.Fatalf("legacy v1 should be acknowledged: %v", err)
	}
	if _, ok := readCacheRow(t, pool, v1User); ok {
		t.Fatal("legacy v1 must not create cache row")
	}
	if countProcessedEvent(t, pool, v1Event) != 1 {
		t.Fatal("legacy v1 must record processed_events")
	}

	// Snapshot before user.created: rev 1 arrives first, then delayed user.created does not overwrite it.
	outOfOrderUser := uuid.New()
	if err := shipHandler(t.Context(), "ship.status_updated", marshalEnvelope(t, uuid.New(), "ship.status_updated", events.ShipStatusUpdated{
		Version:          events.ShipStatusUpdatedVersion2,
		UserID:           outOfOrderUser.String(),
		HullHealth:       85,
		MaterialsBalance: 12,
		Revision:         1,
	})); err != nil {
		t.Fatalf("snapshot before user.created: %v", err)
	}
	if err := userHandler(t.Context(), "user.created", marshalEnvelope(t, uuid.New(), "user.created", events.UserCreated{
		Version:  1,
		UserID:   outOfOrderUser.String(),
		Email:    "delayed@galaxify.io",
		Username: "delayed",
	})); err != nil {
		t.Fatalf("delayed user.created: %v", err)
	}
	row, ok := readCacheRow(t, pool, outOfOrderUser)
	if !ok {
		t.Fatal("expected cache row")
	}
	if row.HullHealth != 85 || row.MaterialsBalance != 12 || row.Revision != 1 {
		t.Fatalf("delayed user.created overwrote snapshot: %+v", row)
	}

	// Invalid v2 payloads must fail closed (NonRetryable) without mutating cache or committing processed_events.
	invalidCases := []struct {
		name       string
		routingKey string
		envVersion int
		envType    string
		payload    string
	}{
		{"missing_revision", "ship.status_updated", 1, "ship.status_updated", fmt.Sprintf(`{"version":2,"user_id":%q,"hull_health":80,"materials_balance":10}`, v1User)},
		{"zero_revision", "ship.status_updated", 1, "ship.status_updated", fmt.Sprintf(`{"version":2,"user_id":%q,"hull_health":80,"materials_balance":10,"revision":0}`, v1User)},
		{"negative_revision", "ship.status_updated", 1, "ship.status_updated", fmt.Sprintf(`{"version":2,"user_id":%q,"hull_health":80,"materials_balance":10,"revision":-3}`, v1User)},
		{"fractional_revision", "ship.status_updated", 1, "ship.status_updated", fmt.Sprintf(`{"version":2,"user_id":%q,"hull_health":80,"materials_balance":10,"revision":1.5}`, v1User)},
		{"overflow_revision", "ship.status_updated", 1, "ship.status_updated", fmt.Sprintf(`{"version":2,"user_id":%q,"hull_health":80,"materials_balance":10,"revision":9223372036854775808}`, v1User)},
		{"unsupported_version_3", "ship.status_updated", 1, "ship.status_updated", fmt.Sprintf(`{"version":3,"user_id":%q,"hull_health":80,"materials_balance":10,"revision":1}`, v1User)},
		{"unsupported_envelope_version_2", "ship.status_updated", 2, "ship.status_updated", fmt.Sprintf(`{"version":2,"user_id":%q,"hull_health":80,"materials_balance":10,"revision":1}`, v1User)},
		{"mismatched_event_type", "ship.status_updated", 1, "user.deleted", fmt.Sprintf(`{"version":2,"user_id":%q,"hull_health":80,"materials_balance":10,"revision":1}`, v1User)},
		{"unexpected_field", "ship.status_updated", 1, "ship.status_updated", fmt.Sprintf(`{"version":2,"user_id":%q,"hull_health":80,"materials_balance":10,"revision":1,"extra":true}`, v1User)},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			evID := uuid.New()
			envBytes, _ := json.Marshal(events.Envelope{
				EventId:    evID.String(),
				EventType:  tc.envType,
				OccurredAt: time.Now().UTC(),
				Version:    tc.envVersion,
				Payload:    json.RawMessage(tc.payload),
			})
			err := shipHandler(t.Context(), tc.routingKey, envBytes)
			if err == nil {
				t.Fatalf("%s: expected error, got nil", tc.name)
			}
			if events.IsRetryable(err) {
				t.Fatalf("%s: expected NonRetryable error, got retryable: %v", tc.name, err)
			}
			if _, ok := readCacheRow(t, pool, v1User); ok {
				t.Fatalf("%s: must not mutate cache", tc.name)
			}
			if countProcessedEvent(t, pool, evID) != 0 {
				t.Fatalf("%s: must not commit processed_events", tc.name)
			}
		})
	}
}
