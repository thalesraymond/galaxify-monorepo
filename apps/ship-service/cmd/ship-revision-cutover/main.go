package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"

	"github.com/thalesraymond/galaxify-monorepo/apps/ship-service/internal/cutover"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/rabbitmq"
)

type config struct {
	step          string
	dryRun        bool
	batchSize     int
	maxBatches    int
	verifyTimeout time.Duration
	shipDBURL     string
	expDBURL      string
	amqpURL       string
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	if err := run(os.Args[1:], logger); err != nil {
		logger.Error("ship-revision-cutover failed", "error", err)
		os.Exit(1)
	}
}

func run(args []string, logger *slog.Logger) error {
	_ = godotenv.Load()

	var cfg config
	fs := flag.NewFlagSet("ship-revision-cutover", flag.ContinueOnError)
	fs.StringVar(&cfg.step, "step", "all", "step to run: all, backfill, drain, verify")
	fs.BoolVar(&cfg.dryRun, "dry-run", false, "run read-only preflight inspection without mutating data")
	fs.IntVar(&cfg.batchSize, "batch-size", 100, "number of ships/outbox rows per batch")
	fs.IntVar(&cfg.maxBatches, "max-batches", 0, "maximum batches per step (0 = unlimited)")
	fs.DurationVar(&cfg.verifyTimeout, "verify-timeout", 0, "optional wait for Expedition consumer convergence during verify")
	fs.StringVar(&cfg.shipDBURL, "ship-db-url", firstEnv("SHIP_DATABASE_URL", "DATABASE_URL", "postgres://postgres:password@localhost:5433/ship_db"), "ship-service PostgreSQL URL")
	fs.StringVar(&cfg.expDBURL, "expedition-db-url", envOr("EXPEDITION_DATABASE_URL", ""), "expedition-service PostgreSQL URL (required for verify and full preflight)")
	fs.StringVar(&cfg.amqpURL, "rabbitmq-url", envOr("RABBITMQ_URL", "amqp://guest:guest@localhost:5672/"), "RabbitMQ AMQP URL")
	if err := fs.Parse(args); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	connectCtx, connectCancel := context.WithTimeout(ctx, 15*time.Second)
	defer connectCancel()

	shipPool, err := pgxpool.New(connectCtx, cfg.shipDBURL)
	if err != nil {
		return fmt.Errorf("connect to ship_db: %w", err)
	}
	defer shipPool.Close()
	if err := shipPool.Ping(connectCtx); err != nil {
		return fmt.Errorf("ping ship_db: %w", err)
	}

	var expReader cutover.ExpeditionReader
	if cfg.expDBURL != "" {
		expPool, err := pgxpool.New(connectCtx, cfg.expDBURL)
		if err != nil {
			return fmt.Errorf("connect to expedition_db: %w", err)
		}
		defer expPool.Close()
		if err := expPool.Ping(connectCtx); err != nil {
			return fmt.Errorf("ping expedition_db: %w", err)
		}
		expReader = cutover.PgExpeditionReader{Pool: expPool}
	}

	runner := cutover.NewRunner(shipPool, expReader, logger)
	opts := cutover.Options{
		BatchSize:  int32(cfg.batchSize),
		MaxBatches: cfg.maxBatches,
	}

	if cfg.dryRun {
		report, err := runner.Preflight(ctx)
		if err != nil {
			return err
		}
		logger.Info("preflight report (dry-run, no writes performed)",
			"total_ships", report.ShipStats.TotalShips,
			"unbackfilled_ships", report.ShipStats.UnbackfilledShips,
			"backfilled_ships", report.ShipStats.BackfilledShips,
			"pending_outbox", report.PendingOutbox,
		)
		if report.Verification != nil {
			logger.Info("preflight convergence snapshot",
				"converged", report.Verification.Converged(),
				"missing_cache", len(report.Verification.MissingCache),
				"mismatched_cache", len(report.Verification.MismatchedCache),
				"orphan_cache", len(report.Verification.OrphanCache),
			)
		}
		return nil
	}

	switch cfg.step {
	case "all":
		if expReader == nil {
			return errors.New("--expedition-db-url (or EXPEDITION_DATABASE_URL) is required for --step=all")
		}
		if err := runBackfill(ctx, runner, opts, logger); err != nil {
			return err
		}
		if err := runDrain(ctx, runner, cfg.amqpURL, opts, logger); err != nil {
			return err
		}
		return runVerify(ctx, runner, cfg.verifyTimeout, logger)
	case "backfill":
		return runBackfill(ctx, runner, opts, logger)
	case "drain":
		return runDrain(ctx, runner, cfg.amqpURL, opts, logger)
	case "verify":
		if expReader == nil {
			return errors.New("--expedition-db-url (or EXPEDITION_DATABASE_URL) is required for --step=verify")
		}
		return runVerify(ctx, runner, cfg.verifyTimeout, logger)
	default:
		return fmt.Errorf("unknown --step %q (want all, backfill, drain, verify)", cfg.step)
	}
}

func runBackfill(ctx context.Context, runner *cutover.Runner, opts cutover.Options, logger *slog.Logger) error {
	res, err := runner.Backfill(ctx, opts)
	if err != nil {
		return err
	}
	logger.Info("backfill completed", "batches", res.BatchesRun, "ships_backfilled", res.ShipsBackfilled, "incomplete", res.Incomplete)
	if res.Incomplete {
		return errors.New("backfill incomplete (max-batches reached with unbackfilled ships remaining)")
	}
	return nil
}

func runDrain(ctx context.Context, runner *cutover.Runner, amqpURL string, opts cutover.Options, logger *slog.Logger) error {
	conn, err := rabbitmq.Connect(amqpURL)
	if err != nil {
		return fmt.Errorf("connect to rabbitmq: %w", err)
	}
	defer conn.Close()

	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("open rabbitmq channel: %w", err)
	}
	publisher, err := events.NewPublisher(ch, events.WithLogger(logger))
	if err != nil {
		return fmt.Errorf("create event publisher: %w", err)
	}
	defer func() {
		if err := publisher.Close(); err != nil {
			logger.Warn("close event publisher", "error", err)
		}
	}()

	res, err := runner.Drain(ctx, publisher, opts)
	if err != nil {
		return err
	}
	logger.Info("outbox drain completed", "batches", res.BatchesRun, "remaining_pending", res.RemainingPending)
	return nil
}

func runVerify(ctx context.Context, runner *cutover.Runner, timeout time.Duration, logger *slog.Logger) error {
	deadline := time.Now().Add(timeout)
	for {
		report, err := runner.Verify(ctx)
		if err == nil {
			logger.Info("projection verification passed", "total_ships", report.TotalShips)
			return nil
		}
		if timeout <= 0 || time.Now().After(deadline) || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("verify cancelled: %w", ctx.Err())
		case <-time.After(250 * time.Millisecond):
		}
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func firstEnv(keysAndFallback ...string) string {
	for i := 0; i < len(keysAndFallback)-1; i++ {
		if v := os.Getenv(keysAndFallback[i]); v != "" {
			return v
		}
	}
	return keysAndFallback[len(keysAndFallback)-1]
}
