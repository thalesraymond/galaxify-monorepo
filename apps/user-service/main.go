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

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/joho/godotenv"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/handler"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/mail"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/outbox"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/ratelimit"
	usersession "github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/session"
	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/verification"
	"github.com/thalesraymond/galaxify-monorepo/pkg/auth"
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

	// Long-lived context for the event subscriber. The startup ctx above has a
	// 15s timeout and must NOT be reused for handlers — it expires shortly
	// after boot, so every handler would fail with "context deadline exceeded".
	_, subCancel := context.WithCancel(context.Background())
	defer subCancel()

	pool, err := pgxpool.New(timeoutCtx, dbURL)
	if err != nil {
		return fmt.Errorf("connect to postgres: %w", err)
	}
	defer pool.Close()

	if err := pool.Ping(timeoutCtx); err != nil {
		return fmt.Errorf("ping postgres: %w", err)
	}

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

	logger.Info("Generating or Checking Existance of Signing Keys")

	mux := http.NewServeMux()
	db := database.New(pool)
	jwtKey, err := getKeyPair(db)
	if err != nil {
		return fmt.Errorf("failed to get JWT key: %w", err)
	}
	priv, _, err := auth.LoadPrivatePublicKeyPair(jwtKey.PrivateKey)
	if err != nil {
		return fmt.Errorf("failed to load JWT key pair: %w", err)
	}

	healthHandler := handler.NewUserHealthHandler(serviceName)
	healthHandler.RegisterHealthRoutes(mux)

	tokenIssuer := handler.NewTokenIssuer(priv, jwtKey.Kid, db)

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
	signupLimiter := ratelimit.NewIPLimiter(10, 10, 10_000)
	confirmLimiter := ratelimit.NewIPLimiter(10, 10, 10_000)

	registrationHandler := handler.NewRegistrationHandler(
		pool,
		func(tx pgx.Tx) handler.RegistrationStore { return database.New(tx) },
		tokenIssuer,
		logger,
	)
	registrationHandler.SetVerifier(verificationSvc)
	registrationHandler.SetRateLimiter(signupLimiter)
	registrationHandler.RegisterRoutes(mux)

	sessionManager := usersession.NewManager(pool, func(tx pgx.Tx) usersession.Store { return database.New(tx) })
	sessionHandler := handler.NewSessionHandler(sessionManager, tokenIssuer, logger)
	sessionHandler.RegisterRoutes(mux)

	jwksHandler := handler.NewJWKSHandler(priv, jwtKey.Kid, logger)
	jwksHandler.RegisterRoutes(mux)

	// Auth handshake for protected routes. User-service owns the signing key,
	// so we use a static cache pre-populated with the active public key
	// instead of fetching from the JWKS endpoint (which isn't running yet).
	staticCache := auth.NewStaticJWKSCache(jwtKey.Kid, priv.Public())
	authHandshake := sharedhttp.NewAuthHandshake(staticCache)

	meHandler := handler.NewMeHandler(
		db,
		pool,
		func(tx pgx.Tx) handler.MeStore { return database.New(tx) },
		sessionManager,
		authHandshake,
		logger,
	)
	meHandler.RegisterMeRoutes(mux)

	verificationHandler := handler.NewVerificationHandler(verificationSvc, authHandshake, confirmLimiter, logger)
	verificationHandler.RegisterRoutes(mux)

	outboxDrainer := events.NewOutboxDrainer(func(ctx context.Context) (events.OutboxBatch, error) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		return outbox.NewOutboxBatch(tx), nil
	}, publisher, logger)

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

func getKeyPair(querier database.Querier) (database.JwtKey, error) {
	existingKey, err := querier.GetLatestSigningKey(context.Background())
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return database.JwtKey{}, fmt.Errorf("failed to get latest signing key: %w", err)
	}

	if existingKey.Kid != "" {
		return existingKey, nil // Key already exists, no need to generate a new one
	}

	privatePEM, publicPEM, err := auth.GeneratePrivatePublicKeyPair()
	if err != nil {
		return database.JwtKey{}, fmt.Errorf("failed to generate key pair: %w", err)
	}

	createdKey, err := querier.InsertSigningKey(context.Background(), database.InsertSigningKeyParams{
		Kid:        uuid.New().String(),
		PublicKey:  publicPEM,
		PrivateKey: privatePEM,
	})

	if err != nil {
		return database.JwtKey{}, fmt.Errorf("failed to insert signing key into database: %w", err)
	}

	return createdKey, nil
}
