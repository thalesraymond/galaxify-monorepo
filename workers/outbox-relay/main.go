package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"

	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/rabbitmq"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
	"github.com/thalesraymond/galaxify-monorepo/workers/outbox-relay/internal/relay"
)

func main() {
	logger := slog.New(sharedhttp.NewSlogHandler(slog.NewTextHandler(os.Stderr, nil)))

	if err := run(logger); err != nil {
		logger.Error("outbox-relay failed", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	_ = godotenv.Load()

	cfg, err := relay.LoadConfigFromEnv()
	if err != nil {
		return err
	}

	budgetCtx, budgetCancel := context.WithTimeout(context.Background(), cfg.ExecutionBudget)
	defer budgetCancel()

	shutdownTelemetry, err := telemetry.Setup(budgetCtx, "outbox-relay", telemetry.WithLogger(logger))
	if err != nil {
		return fmt.Errorf("setup telemetry: %w", err)
	}
	defer func() {
		flushCtx, flushCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer flushCancel()
		if err := shutdownTelemetry(flushCtx); err != nil {
			logger.Warn("shutdown telemetry", "error", err)
		}
	}()

	// On SIGTERM, loopCtx cancels immediately so no new batches are claimed,
	// while in-flight work remains bounded by budgetCtx.
	loopCtx, stopSignals := signal.NotifyContext(budgetCtx, os.Interrupt, syscall.SIGTERM)
	defer stopSignals()

	pool, err := pgxpool.New(budgetCtx, cfg.DatabaseURL)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	defer pool.Close()

	if err := pool.Ping(budgetCtx); err != nil {
		return fmt.Errorf("ping postgres: %w", err)
	}

	conn, err := rabbitmq.Connect(cfg.RabbitMQURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("create channel: %w", err)
	}
	defer ch.Close()

	publisher, err := events.NewPublisher(ch, events.WithLogger(logger))
	if err != nil {
		return fmt.Errorf("create publisher: %w", err)
	}

	drainer := events.NewOutboxDrainer(func(ctx context.Context) (events.OutboxBatch, error) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		return relay.NewPgBatch(tx), nil
	}, publisher, logger, events.WithDrainerServiceName(cfg.ServiceName))

	runner := relay.NewRunner(drainer, relay.WithConfig(cfg), relay.WithLogger(logger))
	_, err = runner.Run(loopCtx, budgetCtx)
	return err
}
