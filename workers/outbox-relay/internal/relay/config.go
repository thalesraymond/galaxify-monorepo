package relay

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/thalesraymond/galaxify-monorepo/pkg/env"
)

const (
	DefaultRabbitMQURL            = "amqp://guest:guest@localhost:5672/"
	DefaultBatchSize              = int32(50)
	DefaultMaxBatches             = 20
	DefaultExecutionBudget        = 45 * time.Second
	DefaultMaxConsecutiveFailures = 3
	DefaultBaseBackoff            = 1 * time.Second
	DefaultMaxBackoff             = 2 * time.Second
)

// Config defines the per-database relay execution settings (ADR-0016).
type Config struct {
	ServiceName            string
	DatabaseURL            string
	RabbitMQURL            string
	BatchSize              int32
	MaxBatches             int
	ExecutionBudget        time.Duration
	MaxConsecutiveFailures int
	BaseBackoff            time.Duration
	MaxBackoff             time.Duration
}

// DefaultConfig returns ADR-0016 operational defaults.
func DefaultConfig() Config {
	return Config{
		BatchSize:              DefaultBatchSize,
		MaxBatches:             DefaultMaxBatches,
		ExecutionBudget:        DefaultExecutionBudget,
		MaxConsecutiveFailures: DefaultMaxConsecutiveFailures,
		BaseBackoff:            DefaultBaseBackoff,
		MaxBackoff:             DefaultMaxBackoff,
	}
}

// LoadConfigFromEnv loads database-scoped relay configuration from environment variables.
// DATABASE_URL is required so each scheduled job holds credentials for only its own database.
func LoadConfigFromEnv() (Config, error) {
	cfg := DefaultConfig()
	cfg.ServiceName = env.Or("SERVICE_NAME", "outbox-relay")
	cfg.DatabaseURL = os.Getenv("DATABASE_URL")
	if cfg.DatabaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}
	cfg.RabbitMQURL = env.Or("RABBITMQ_URL", DefaultRabbitMQURL)

	batchSize, err := intEnvOr("OUTBOX_BATCH_SIZE", int(DefaultBatchSize))
	if err != nil {
		return Config{}, err
	}
	if batchSize <= 0 {
		return Config{}, fmt.Errorf("OUTBOX_BATCH_SIZE must be positive, got %d", batchSize)
	}
	cfg.BatchSize = int32(batchSize)

	maxBatches, err := intEnvOr("OUTBOX_MAX_BATCHES", DefaultMaxBatches)
	if err != nil {
		return Config{}, err
	}
	if maxBatches <= 0 {
		return Config{}, fmt.Errorf("OUTBOX_MAX_BATCHES must be positive, got %d", maxBatches)
	}
	cfg.MaxBatches = maxBatches

	cfg.ExecutionBudget = env.DurationOr("OUTBOX_EXECUTION_BUDGET", DefaultExecutionBudget)
	if cfg.ExecutionBudget <= 0 {
		return Config{}, fmt.Errorf("OUTBOX_EXECUTION_BUDGET must be positive, got %s", cfg.ExecutionBudget)
	}

	maxFailures, err := intEnvOr("OUTBOX_MAX_CONSECUTIVE_FAILURES", DefaultMaxConsecutiveFailures)
	if err != nil {
		return Config{}, err
	}
	if maxFailures <= 0 {
		return Config{}, fmt.Errorf("OUTBOX_MAX_CONSECUTIVE_FAILURES must be positive, got %d", maxFailures)
	}
	cfg.MaxConsecutiveFailures = maxFailures

	return cfg, nil
}

func intEnvOr(key string, fallback int) (int, error) {
	val := os.Getenv(key)
	if val == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(val)
	if err != nil {
		return 0, fmt.Errorf("parse %s=%q: %w", key, val, err)
	}
	return parsed, nil
}
