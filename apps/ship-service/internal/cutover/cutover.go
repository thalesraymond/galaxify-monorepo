// Package cutover implements the coordinated maintenance backfill, outbox drain,
// and projection convergence verification for Ship aggregate revisions (ADR-0015).
package cutover

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thalesraymond/galaxify-monorepo/apps/ship-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/ship-service/internal/ship"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

const (
	defaultBatchSize = 100
	defaultRequestID = "cutover-backfill"
)

// CacheSnapshot is the projected Ship state read from Expedition's user_ship_state_cache.
type CacheSnapshot struct {
	UserID           uuid.UUID
	HullHealth       int32
	MaterialsBalance int32
	Revision         int64
}

// ExpeditionReader reads Ship projection rows from expedition_db for preflight and verification.
type ExpeditionReader interface {
	ListShipCache(ctx context.Context) ([]CacheSnapshot, error)
}

// PgExpeditionReader reads user_ship_state_cache from an expedition_db *pgxpool.Pool.
type PgExpeditionReader struct {
	Pool *pgxpool.Pool
}

// ListShipCache returns all rows in user_ship_state_cache ordered by user_id.
func (r PgExpeditionReader) ListShipCache(ctx context.Context) ([]CacheSnapshot, error) {
	rows, err := r.Pool.Query(
		ctx,
		`SELECT user_id, hull_health, materials_balance, revision FROM user_ship_state_cache ORDER BY user_id`,
	)
	if err != nil {
		return nil, fmt.Errorf("query expedition ship cache: %w", err)
	}
	defer rows.Close()

	var out []CacheSnapshot
	for rows.Next() {
		var rawID pgtype.UUID
		var snap CacheSnapshot
		if err := rows.Scan(&rawID, &snap.HullHealth, &snap.MaterialsBalance, &snap.Revision); err != nil {
			return nil, fmt.Errorf("scan expedition ship cache: %w", err)
		}
		snap.UserID = uuid.UUID(rawID.Bytes)
		out = append(out, snap)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate expedition ship cache: %w", err)
	}
	return out, nil
}

// Options bounds backfill and outbox drain execution.
type Options struct {
	BatchSize  int32
	MaxBatches int // 0 means unlimited until all work completes or ctx is cancelled.
}

func (o Options) normalized() Options {
	if o.BatchSize <= 0 {
		o.BatchSize = defaultBatchSize
	}
	return o
}

// VerificationReport summarizes convergence between authoritative Ships and Expedition's cache.
type VerificationReport struct {
	TotalShips        int
	UnbackfilledShips []uuid.UUID
	MissingCache      []uuid.UUID
	MismatchedCache   []uuid.UUID
	OrphanCache       []uuid.UUID
}

// Converged returns true only when every authoritative Ship is backfilled,
// matches Expedition's cache in revision/hull/materials, and no orphan cache rows exist.
func (r VerificationReport) Converged() bool {
	return len(r.UnbackfilledShips) == 0 &&
		len(r.MissingCache) == 0 &&
		len(r.MismatchedCache) == 0 &&
		len(r.OrphanCache) == 0
}

// PreflightReport summarizes read-only preflight/dry-run inspection state.
type PreflightReport struct {
	ShipStats     database.CountShipRevisionStatsRow
	PendingOutbox int64
	Verification  *VerificationReport
}

// Runner executes preflight, resumable backfill, explicit outbox draining, and verification.
type Runner struct {
	shipPool   *pgxpool.Pool
	txStarter  events.TxStarter
	expedition ExpeditionReader
	logger     *slog.Logger
}

// NewRunner constructs a cutover Runner. expedition may be nil for backfill/drain-only operations.
func NewRunner(shipPool *pgxpool.Pool, expedition ExpeditionReader, logger *slog.Logger) *Runner {
	if logger == nil {
		logger = slog.Default()
	}
	return &Runner{
		shipPool:   shipPool,
		txStarter:  shipPool,
		expedition: expedition,
		logger:     logger,
	}
}

// WithTxStarter overrides the transaction starter used for backfill batches (for testing rollback/commit failures).
func (r *Runner) WithTxStarter(starter events.TxStarter) *Runner {
	r.txStarter = starter
	return r
}

// Preflight inspects ship_db (and expedition_db if configured) without mutating any data.
func (r *Runner) Preflight(ctx context.Context) (PreflightReport, error) {
	q := database.New(r.shipPool)
	stats, err := q.CountShipRevisionStats(ctx)
	if err != nil {
		return PreflightReport{}, fmt.Errorf("count ship revision stats: %w", err)
	}
	pending, err := q.CountPendingOutbox(ctx)
	if err != nil {
		return PreflightReport{}, fmt.Errorf("count pending outbox: %w", err)
	}

	report := PreflightReport{
		ShipStats:     stats,
		PendingOutbox: pending,
	}
	if r.expedition != nil {
		ver, err := r.inspectConvergence(ctx)
		if err != nil {
			return PreflightReport{}, err
		}
		report.Verification = &ver
	}
	return report, nil
}

// BackfillResult reports how many Ships were backfilled in a Backfill run.
type BackfillResult struct {
	BatchesRun      int
	ShipsBackfilled int
	Incomplete      bool
}

// Backfill atomically sets revision = 1 on unbackfilled Ships (revision = 0) and stages
// matching version 2 ShipStatusUpdated baseline snapshots in the outbox.
func (r *Runner) Backfill(ctx context.Context, opts Options) (BackfillResult, error) {
	opts = opts.normalized()
	var res BackfillResult

	reqID := sharedhttp.RequestIDFromContext(ctx)
	if reqID == "" {
		reqID = defaultRequestID
	}

	for {
		if err := ctx.Err(); err != nil {
			res.Incomplete = true
			return res, fmt.Errorf("backfill cancelled: %w", err)
		}
		if opts.MaxBatches > 0 && res.BatchesRun >= opts.MaxBatches {
			stats, err := database.New(r.shipPool).CountShipRevisionStats(ctx)
			if err != nil {
				return res, fmt.Errorf("check remaining ships: %w", err)
			}
			res.Incomplete = stats.UnbackfilledShips > 0
			return res, nil
		}

		updatedCount, err := r.backfillBatch(ctx, opts.BatchSize, reqID)
		if err != nil {
			return res, err
		}
		if updatedCount == 0 {
			return res, nil
		}
		res.BatchesRun++
		res.ShipsBackfilled += updatedCount
	}
}

func (r *Runner) backfillBatch(ctx context.Context, batchSize int32, reqID string) (int, error) {
	tx, err := r.txStarter.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin backfill transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	q := database.New(tx)
	ships, err := q.BackfillShipRevisions(ctx, batchSize)
	if err != nil {
		return 0, fmt.Errorf("backfill ship revisions: %w", err)
	}
	if len(ships) == 0 {
		return 0, nil
	}

	for _, s := range ships {
		userID := uuid.UUID(s.UserID.Bytes)
		payload, err := json.Marshal(events.ShipStatusUpdated{
			Version:          events.ShipStatusUpdatedVersion2,
			UserID:           userID.String(),
			HullHealth:       int(s.HullHealth),
			MaterialsBalance: int(s.MaterialsBalance),
			Revision:         s.Revision,
		})
		if err != nil {
			return 0, fmt.Errorf("marshal baseline snapshot for %s: %w", userID, err)
		}
		if err := q.InsertOutbox(ctx, database.InsertOutboxParams{
			EventID:   pgtype.UUID{Bytes: uuid.New(), Valid: true},
			EventType: "ship.status_updated",
			Payload:   payload,
			RequestID: pgtype.Text{String: reqID, Valid: true},
		}); err != nil {
			return 0, fmt.Errorf("stage baseline snapshot for %s: %w", userID, err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit backfill transaction: %w", err)
	}
	return len(ships), nil
}

// DrainResult reports the outcome of draining ship_db's outbox via the shared OutboxDrainer.
type DrainResult struct {
	BatchesRun       int
	RemainingPending int64
}

// Drain explicitly drains ship_db's outbox using the shared events.OutboxDrainer.
// If any pending events remain (e.g. broker failure, cancellation, or batch limit), it returns an error.
func (r *Runner) Drain(ctx context.Context, publisher events.EventPublisher, opts Options) (DrainResult, error) {
	opts = opts.normalized()
	drainer := events.NewOutboxDrainer(func(ctx context.Context) (events.OutboxBatch, error) {
		tx, err := r.shipPool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		return ship.NewOutboxBatch(tx), nil
	}, publisher, r.logger, events.WithDrainerServiceName("ship-service"))

	q := database.New(r.shipPool)
	var res DrainResult

	for {
		pendingBefore, err := q.CountPendingOutbox(ctx)
		if err != nil {
			return res, fmt.Errorf("count pending outbox: %w", err)
		}
		res.RemainingPending = pendingBefore
		if pendingBefore == 0 {
			return res, nil
		}
		if err := ctx.Err(); err != nil {
			return res, fmt.Errorf("drain cancelled with %d pending outbox rows: %w", pendingBefore, err)
		}
		if opts.MaxBatches > 0 && res.BatchesRun >= opts.MaxBatches {
			return res, fmt.Errorf("drain reached max batches (%d) with %d pending outbox rows", opts.MaxBatches, pendingBefore)
		}

		drainer.Drain(ctx, opts.BatchSize)
		res.BatchesRun++

		pendingAfter, err := q.CountPendingOutbox(ctx)
		if err != nil {
			return res, fmt.Errorf("count pending outbox after drain: %w", err)
		}
		res.RemainingPending = pendingAfter
		if pendingAfter == 0 {
			return res, nil
		}
		if pendingAfter >= pendingBefore {
			return res, fmt.Errorf("outbox drain made no progress (%d pending rows remain)", pendingAfter)
		}
	}
}

// Verify checks that every authoritative Ship has revision >= 1 and a matching
// projection in Expedition, and that no orphan cache rows exist.
func (r *Runner) Verify(ctx context.Context) (VerificationReport, error) {
	if r.expedition == nil {
		return VerificationReport{}, errors.New("expedition reader is required for verification")
	}
	report, err := r.inspectConvergence(ctx)
	if err != nil {
		return VerificationReport{}, err
	}
	if !report.Converged() {
		return report, fmt.Errorf(
			"projection verification failed: unbackfilled=%d missing=%d mismatched=%d orphan=%d",
			len(report.UnbackfilledShips),
			len(report.MissingCache),
			len(report.MismatchedCache),
			len(report.OrphanCache),
		)
	}
	return report, nil
}

func (r *Runner) inspectConvergence(ctx context.Context) (VerificationReport, error) {
	ships, err := database.New(r.shipPool).ListAllShips(ctx)
	if err != nil {
		return VerificationReport{}, fmt.Errorf("list authoritative ships: %w", err)
	}
	cacheRows, err := r.expedition.ListShipCache(ctx)
	if err != nil {
		return VerificationReport{}, err
	}

	cacheByUser := make(map[uuid.UUID]CacheSnapshot, len(cacheRows))
	for _, c := range cacheRows {
		cacheByUser[c.UserID] = c
	}

	shipSeen := make(map[uuid.UUID]struct{}, len(ships))
	report := VerificationReport{TotalShips: len(ships)}

	for _, s := range ships {
		uid := uuid.UUID(s.UserID.Bytes)
		shipSeen[uid] = struct{}{}
		if s.Revision < 1 {
			report.UnbackfilledShips = append(report.UnbackfilledShips, uid)
		}
		cached, ok := cacheByUser[uid]
		if !ok {
			report.MissingCache = append(report.MissingCache, uid)
			continue
		}
		if cached.Revision != s.Revision || cached.HullHealth != s.HullHealth || cached.MaterialsBalance != s.MaterialsBalance {
			report.MismatchedCache = append(report.MismatchedCache, uid)
		}
	}

	for _, c := range cacheRows {
		if _, ok := shipSeen[c.UserID]; !ok {
			report.OrphanCache = append(report.OrphanCache, c.UserID)
		}
	}

	return report, nil
}
