package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/account"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/emailchange"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/handler"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/keys"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/mail"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/outbox"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/ratelimit"
	usersession "github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/session"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/verification"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/rabbitmq"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

const serviceName = "user-service"

// Defaults match docker-compose.yml so the service runs against local
// infrastructure even without a .env file. .env overrides them.
const (
	defaultDatabaseURL = "postgres://postgres:password@localhost:5431/user_db"
	defaultRabbitMQURL = "amqp://guest:guest@localhost:5672/"
	defaultHTTPAddr    = ":8081"
)

func main() {
	logger := slog.New(sharedhttp.NewSlogHandler(slog.NewTextHandler(os.Stderr, nil)))

	if len(os.Args) > 1 {
		args := os.Args[1:]
		if args[0] == "keys" {
			args = args[1:]
		} else if args[0] != "rotate" && args[0] != "revoke" && args[0] != "status" {
			fmt.Fprintf(os.Stderr, "unknown command %q; expected keys <rotate|revoke|status>\n", args[0])
			os.Exit(1)
		}
		if err := runKeysCLI(args, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if err := run(logger); err != nil {
		logger.Error(serviceName+" failed", "error", err)
		os.Exit(1)
	}
	logger.Info(serviceName + " stopped")
}

// run wires the service together and serves HTTP until it receives a
// SIGINT/SIGTERM, then shuts down gracefully.
func run(logger *slog.Logger) error {
	_ = godotenv.Load()

	dbURL := envOr("DATABASE_URL", defaultDatabaseURL)
	amqpURL := envOr("RABBITMQ_URL", defaultRabbitMQURL)
	httpAddr := envOr("HTTP_ADDR", defaultHTTPAddr)

	timeoutCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	shutdownTelemetry, err := telemetry.Setup(timeoutCtx, serviceName, telemetry.WithLogger(logger))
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

	// Long-lived context for background loops. The startup ctx above has a
	// 15s timeout and must NOT be reused for handlers or reloaders.
	reloadCtx, reloadCancel := context.WithCancel(context.Background())
	defer reloadCancel()

	pool, err := pgxpool.New(timeoutCtx, dbURL)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	defer pool.Close()

	if err := pool.Ping(timeoutCtx); err != nil {
		return fmt.Errorf("ping postgres: %w", err)
	}

	db := database.New(pool)
	outboxMetricsReg, err := events.RegisterOutboxMetrics(serviceName, func(ctx context.Context) (events.OutboxBacklogSnapshot, error) {
		row, err := db.CountAndOldestPendingOutbox(ctx)
		if err != nil {
			return events.OutboxBacklogSnapshot{}, err
		}
		return events.OutboxBacklogSnapshot{
			PendingCount:            row.PendingCount,
			OldestPendingAgeSeconds: row.OldestPendingAgeSeconds,
		}, nil
	}, logger)
	if err != nil {
		return fmt.Errorf("register outbox metrics: %w", err)
	}
	defer func() {
		if err := outboxMetricsReg.Unregister(); err != nil {
			logger.Warn("unregister outbox metrics", "error", err)
		}
	}()

	conn, err := rabbitmq.Connect(amqpURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("create channel: %w", err)
	}

	publisher, err := events.NewPublisher(ch) // Initialize the publisher
	if err != nil {
		return fmt.Errorf("create publisher: %w", err)
	}
	defer publisher.Close()

	logger.Info(serviceName + ": connected to PostgreSQL and RabbitMQ")

	logger.Info("Bootstrapping and loading signing keyring")

	mux := http.NewServeMux()
	if _, err := keys.BootstrapActiveKey(timeoutCtx, db); err != nil {
		return fmt.Errorf("failed to bootstrap active signing key: %w", err)
	}

	keyring := keys.NewKeyring(db, logger)
	if err := keyring.Reload(timeoutCtx); err != nil {
		return fmt.Errorf("failed to load signing keyring: %w", err)
	}
	go keyring.StartPeriodicReload(reloadCtx)

	healthHandler := handler.NewUserHealthHandler(serviceName)
	healthHandler.RegisterHealthRoutes(mux)
	telemetry.RegisterMetricsRoute(mux)

	tokenIssuer := handler.NewTokenIssuer(keyring, db)

	mailSender, err := mail.NewSenderFromEnv()
	if err != nil {
		return fmt.Errorf("configure mail sender: %w", err)
	}
	appBaseURL := envOr("APP_BASE_URL", "http://localhost:5173")
	verificationSvc := verification.NewService(
		pool,
		func(tx pgx.Tx) verification.Store { return database.New(tx) },
		db,
		mailSender,
		appBaseURL,
		logger,
	)
	emailChangeSvc := emailchange.NewService(
		pool,
		func(tx pgx.Tx) emailchange.Store { return database.New(tx) },
		db,
		mailSender,
		appBaseURL,
		logger,
	)
	signupLimiter := ratelimit.NewIPLimiter(10, 10, 10_000)
	confirmLimiter := ratelimit.NewIPLimiter(10, 10, 10_000)
	emailChangeConfirmLimiter := ratelimit.NewIPLimiter(10, 10, 10_000)

	accountManager := account.NewManager(db, pool, func(tx pgx.Tx) account.Store { return database.New(tx) })

	registrationHandler := handler.NewRegistrationHandler(accountManager, tokenIssuer, logger)
	registrationHandler.SetVerifier(verificationSvc)
	registrationHandler.SetRateLimiter(signupLimiter)
	registrationHandler.RegisterRoutes(mux)

	sessionManager := usersession.NewManager(pool, func(tx pgx.Tx) usersession.Store { return database.New(tx) })
	sessionHandler := handler.NewSessionHandler(sessionManager, tokenIssuer, logger)
	sessionHandler.RegisterRoutes(mux)

	jwksHandler := handler.NewJWKSHandler(keyring, logger)
	jwksHandler.RegisterRoutes(mux)

	authHandshake := sharedhttp.NewAuthHandshake(keyring)

	meHandler := handler.NewMeHandler(accountManager, sessionManager, authHandshake, logger)
	meHandler.RegisterMeRoutes(mux)

	verificationHandler := handler.NewVerificationHandler(verificationSvc, authHandshake, confirmLimiter, logger)
	verificationHandler.RegisterRoutes(mux)

	emailChangeHandler := handler.NewEmailChangeHandler(emailChangeSvc, authHandshake, emailChangeConfirmLimiter, logger)
	emailChangeHandler.RegisterRoutes(mux)

	outboxDrainer := events.NewOutboxDrainer(func(ctx context.Context) (events.OutboxBatch, error) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		return outbox.NewOutboxBatch(tx), nil
	}, publisher, logger, events.WithDrainerServiceName(serviceName))

	srv := &http.Server{
		Addr:    httpAddr,
		Handler: sharedhttp.RequestIDMiddleware(sharedhttp.TracingMiddleware(outboxDrainer.DrainAfterRequest(mux, 50))),
	}

	serveErr := make(chan error, 1)
	go func() {
		logger.Info(serviceName+": serving HTTP", "addr", httpAddr)
		serveErr <- srv.ListenAndServe()
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)

	select {
	case err := <-serveErr:
		if !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("http server: %w", err)
		}
		return nil
	case s := <-sig:
		logger.Info(serviceName+": shutting down", "signal", s.String())
		reloadCancel()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("graceful shutdown: %w", err)
		}
		return nil
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
