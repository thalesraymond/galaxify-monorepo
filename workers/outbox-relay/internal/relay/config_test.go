package relay

import (
	"testing"
	"time"
)

func TestLoadConfigFromEnvDefaultsAndValidation(t *testing.T) {
	t.Run("requires DATABASE_URL", func(t *testing.T) {
		t.Setenv("DATABASE_URL", "")
		if _, err := LoadConfigFromEnv(); err == nil {
			t.Fatal("LoadConfigFromEnv() error = nil, want error when DATABASE_URL is unset")
		}
	})

	t.Run("applies ADR-0016 defaults", func(t *testing.T) {
		t.Setenv("DATABASE_URL", "postgres://postgres:password@localhost:5431/user_db")
		t.Setenv("RABBITMQ_URL", "")
		t.Setenv("SERVICE_NAME", "")
		t.Setenv("OUTBOX_BATCH_SIZE", "")
		t.Setenv("OUTBOX_MAX_BATCHES", "")
		t.Setenv("OUTBOX_EXECUTION_BUDGET", "")
		t.Setenv("OUTBOX_MAX_CONSECUTIVE_FAILURES", "")

		cfg, err := LoadConfigFromEnv()
		if err != nil {
			t.Fatalf("LoadConfigFromEnv() error = %v", err)
		}
		if cfg.BatchSize != 50 {
			t.Errorf("BatchSize = %d, want 50", cfg.BatchSize)
		}
		if cfg.MaxBatches != 20 {
			t.Errorf("MaxBatches = %d, want 20", cfg.MaxBatches)
		}
		if cfg.ExecutionBudget != 45*time.Second {
			t.Errorf("ExecutionBudget = %s, want 45s", cfg.ExecutionBudget)
		}
		if cfg.MaxConsecutiveFailures != 3 {
			t.Errorf("MaxConsecutiveFailures = %d, want 3", cfg.MaxConsecutiveFailures)
		}
		if cfg.BaseBackoff != time.Second || cfg.MaxBackoff != 2*time.Second {
			t.Errorf("backoff = %s..%s, want 1s..2s", cfg.BaseBackoff, cfg.MaxBackoff)
		}
	})

	t.Run("rejects non-positive bounds", func(t *testing.T) {
		t.Setenv("DATABASE_URL", "postgres://postgres:password@localhost:5431/user_db")
		t.Setenv("OUTBOX_BATCH_SIZE", "0")
		if _, err := LoadConfigFromEnv(); err == nil {
			t.Fatal("LoadConfigFromEnv() error = nil, want error for OUTBOX_BATCH_SIZE=0")
		}
	})
}
