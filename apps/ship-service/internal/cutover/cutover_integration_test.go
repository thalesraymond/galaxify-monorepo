//go:build integration

package cutover_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thalesraymond/galaxify-monorepo/apps/ship-service/internal/cutover"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

const (
	shipSchemaDir       = "../../sql/schema"
	expeditionSchemaDir = "../../../expedition-service/sql/schema"
)

type publishedMsg struct {
	EventID   string
	EventType string
	Payload   events.ShipStatusUpdated
}

type fakePublisher struct {
	failNext int
	failErr  error
	msgs     []publishedMsg
}

func (p *fakePublisher) Publish(_ context.Context, eventType string, payload any, opts ...events.PublishOption) error {
	if p.failNext > 0 {
		p.failNext--
		return p.failErr
	}
	var raw []byte
	switch v := payload.(type) {
	case json.RawMessage:
		raw = v
	case []byte:
		raw = v
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		raw = b
	}
	var snap events.ShipStatusUpdated
	if err := json.Unmarshal(raw, &snap); err != nil {
		return err
	}
	p.msgs = append(p.msgs, publishedMsg{
		EventType: eventType,
		Payload:   snap,
	})
	return nil
}

func (p *fakePublisher) Close() error { return nil }

func seedAuthoritativeShip(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID, hull, materials int32, rev int64) {
	t.Helper()
	if _, err := pool.Exec(
		context.Background(),
		`INSERT INTO ships (user_id, hull_health, materials_balance, level, revision) VALUES ($1, $2, $3, 1, $4)`,
		userID, hull, materials, rev,
	); err != nil {
		t.Fatalf("seed ship: %v", err)
	}
}

func seedExpeditionCache(t *testing.T, pool *pgxpool.Pool, userID uuid.UUID, hull, materials int32, rev int64) {
	t.Helper()
	if _, err := pool.Exec(
		context.Background(),
		`INSERT INTO user_ship_state_cache (user_id, hull_health, materials_balance, revision) VALUES ($1, $2, $3, $4)`,
		userID, hull, materials, rev,
	); err != nil {
		t.Fatalf("seed expedition cache: %v", err)
	}
}

func applySnapshotToExpedition(t *testing.T, pool *pgxpool.Pool, snap events.ShipStatusUpdated) {
	t.Helper()
	uid, err := uuid.Parse(snap.UserID)
	if err != nil {
		t.Fatalf("parse user_id: %v", err)
	}
	if _, err := pool.Exec(
		context.Background(),
		`INSERT INTO user_ship_state_cache (user_id, hull_health, materials_balance, revision)
		 VALUES ($1, $2, $3, $4)
		 ON CONFLICT (user_id) DO UPDATE SET
		     hull_health = EXCLUDED.hull_health,
		     materials_balance = EXCLUDED.materials_balance,
		     revision = EXCLUDED.revision,
		     updated_at = now()
		 WHERE user_ship_state_cache.revision < EXCLUDED.revision`,
		uid, snap.HullHealth, snap.MaterialsBalance, snap.Revision,
	); err != nil {
		t.Fatalf("apply snapshot to expedition: %v", err)
	}
}

func TestCutoverIntegration_PreflightBackfillResumeDrainAndVerify(t *testing.T) {
	shipPool := pgtest.New(t, shipSchemaDir)
	expPool := pgtest.New(t, expeditionSchemaDir)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	u1 := uuid.New() // has stale cache (hull 20, materials 5, rev 0)
	u2 := uuid.New() // missing cache row

	seedAuthoritativeShip(t, shipPool, u1, 80, 40, 0)
	seedAuthoritativeShip(t, shipPool, u2, 65, 15, 0)
	seedExpeditionCache(t, expPool, u1, 20, 5, 0)

	runner := cutover.NewRunner(shipPool, cutover.PgExpeditionReader{Pool: expPool}, logger)

	// 1. Preflight / dry-run performs zero writes.
	pre, err := runner.Preflight(t.Context())
	if err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if pre.ShipStats.TotalShips != 2 || pre.ShipStats.UnbackfilledShips != 2 || pre.PendingOutbox != 0 {
		t.Fatalf("unexpected preflight stats: %+v", pre)
	}
	if pre.Verification == nil || pre.Verification.Converged() {
		t.Fatalf("preflight should not report converged: %+v", pre.Verification)
	}
	var outboxCount int
	if err := shipPool.QueryRow(t.Context(), `SELECT COUNT(*) FROM outbox`).Scan(&outboxCount); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if outboxCount != 0 {
		t.Fatalf("dry-run preflight mutated outbox: count=%d", outboxCount)
	}

	// 2. Partial failure on commit rolls back revision and outbox together.
	runner.WithTxStarter(pgtest.NewCommitFailure(shipPool, errors.New("simulated commit failure")))
	if _, err := runner.Backfill(t.Context(), cutover.Options{BatchSize: 1}); err == nil {
		t.Fatal("expected commit failure error")
	}
	var revAfterFail int64
	if err := shipPool.QueryRow(t.Context(), `SELECT COALESCE(MAX(revision), 0) FROM ships`).Scan(&revAfterFail); err != nil {
		t.Fatalf("query max revision: %v", err)
	}
	if revAfterFail != 0 {
		t.Fatalf("failed backfill left revision=%d, want 0", revAfterFail)
	}
	if err := shipPool.QueryRow(t.Context(), `SELECT COUNT(*) FROM outbox`).Scan(&outboxCount); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if outboxCount != 0 {
		t.Fatalf("failed backfill left outbox=%d, want 0", outboxCount)
	}

	// 3. Bounded backfill: 1 batch of 1 ship -> Incomplete=true; then resume -> completes remaining ship, no duplicates.
	runner.WithTxStarter(shipPool)
	res1, err := runner.Backfill(t.Context(), cutover.Options{BatchSize: 1, MaxBatches: 1})
	if err != nil {
		t.Fatalf("bounded Backfill 1: %v", err)
	}
	if res1.ShipsBackfilled != 1 || !res1.Incomplete {
		t.Fatalf("res1 = %+v, want ShipsBackfilled=1 Incomplete=true", res1)
	}

	res2, err := runner.Backfill(t.Context(), cutover.Options{BatchSize: 1})
	if err != nil {
		t.Fatalf("resumed Backfill 2: %v", err)
	}
	if res2.ShipsBackfilled != 1 || res2.Incomplete {
		t.Fatalf("res2 = %+v, want ShipsBackfilled=1 Incomplete=false", res2)
	}

	// Rerunning backfill is a safe no-op: stages no duplicate baselines.
	res3, err := runner.Backfill(t.Context(), cutover.Options{BatchSize: 10})
	if err != nil {
		t.Fatalf("rerun Backfill 3: %v", err)
	}
	if res3.ShipsBackfilled != 0 || res3.BatchesRun != 0 {
		t.Fatalf("rerun Backfill should be no-op, got %+v", res3)
	}
	if err := shipPool.QueryRow(t.Context(), `SELECT COUNT(*) FROM outbox`).Scan(&outboxCount); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if outboxCount != 2 {
		t.Fatalf("outbox count = %d, want 2", outboxCount)
	}

	// Record staged event_ids before drain to verify identity preservation on failure/retry.
	rows, err := shipPool.Query(t.Context(), `SELECT event_id::text FROM outbox ORDER BY id ASC`)
	if err != nil {
		t.Fatalf("query outbox ids: %v", err)
	}
	var stagedIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("scan event_id: %v", err)
		}
		stagedIDs = append(stagedIDs, id)
	}
	rows.Close()

	// 4. Broker/publication failure leaves pending rows with preserved event_ids and returns error.
	pub := &fakePublisher{failNext: 2, failErr: errors.New("broker down")}
	if _, err := runner.Drain(t.Context(), pub, cutover.Options{BatchSize: 10}); err == nil {
		t.Fatal("expected Drain to fail when broker fails")
	}

	// Verify event_ids are still PENDING and unchanged.
	rows2, err := shipPool.Query(t.Context(), `SELECT event_id::text FROM outbox WHERE status = 'PENDING' ORDER BY id ASC`)
	if err != nil {
		t.Fatalf("query pending outbox ids: %v", err)
	}
	var pendingIDs []string
	for rows2.Next() {
		var id string
		if err := rows2.Scan(&id); err != nil {
			t.Fatalf("scan event_id: %v", err)
		}
		pendingIDs = append(pendingIDs, id)
	}
	rows2.Close()
	if len(pendingIDs) != 2 || pendingIDs[0] != stagedIDs[0] || pendingIDs[1] != stagedIDs[1] {
		t.Fatalf("pending event_ids = %v, want %v", pendingIDs, stagedIDs)
	}

	// 5. Retry Drain succeeds; Verify MUST still fail until Expedition applies the baselines (empty outbox != convergence).
	if _, err := runner.Drain(t.Context(), pub, cutover.Options{BatchSize: 10}); err != nil {
		t.Fatalf("retry Drain: %v", err)
	}
	if len(pub.msgs) != 2 {
		t.Fatalf("published msgs = %d, want 2", len(pub.msgs))
	}
	if _, err := runner.Verify(t.Context()); err == nil {
		t.Fatal("Verify must fail before Expedition applies baselines even though outbox is empty")
	}

	// 6. Apply baselines in Expedition -> repairs stale u1 cache and creates missing u2 cache.
	for _, msg := range pub.msgs {
		applySnapshotToExpedition(t, expPool, msg.Payload)
	}
	ver, err := runner.Verify(t.Context())
	if err != nil {
		t.Fatalf("Verify after applying baselines: %v", err)
	}
	if !ver.Converged() || ver.TotalShips != 2 {
		t.Fatalf("unexpected verification report: %+v", ver)
	}

	// 7. Orphan cache row blocks verification.
	orphanID := uuid.New()
	seedExpeditionCache(t, expPool, orphanID, 100, 0, 0)
	verOrphan, err := runner.Verify(t.Context())
	if err == nil {
		t.Fatal("Verify must fail when orphan cache row exists")
	}
	if len(verOrphan.OrphanCache) != 1 || verOrphan.OrphanCache[0] != orphanID {
		t.Fatalf("OrphanCache = %v, want [%s]", verOrphan.OrphanCache, orphanID)
	}

	// 8. Cancelled context aborts cleanly.
	cancelCtx, cancel := context.WithTimeout(t.Context(), time.Nanosecond)
	defer cancel()
	time.Sleep(time.Millisecond)
	if _, err := runner.Backfill(cancelCtx, cutover.Options{}); err == nil {
		t.Fatal("expected cancelled backfill error")
	}
}
