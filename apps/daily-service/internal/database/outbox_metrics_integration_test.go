//go:build integration

package database

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

func TestCountAndOldestPendingOutbox_Integration(t *testing.T) {
	schemaDir := filepath.Join("..", "..", "sql", "schema")
	pool := pgtest.New(t, schemaDir)
	ctx := t.Context()
	q := New(pool)

	// 1. Empty outbox returns 0 pending and 0 oldest age (never NULL or NaN).
	emptyRow, err := q.CountAndOldestPendingOutbox(ctx)
	if err != nil {
		t.Fatalf("CountAndOldestPendingOutbox (empty): %v", err)
	}
	if emptyRow.PendingCount != 0 || emptyRow.OldestPendingAgeSeconds != 0 {
		t.Fatalf("empty outbox = %+v, want {PendingCount:0 OldestPendingAgeSeconds:0}", emptyRow)
	}

	// 2. Insert two PENDING rows (oldest 90s ago, newer 10s ago) and one PUBLISHED row (300s ago).
	// Only PENDING rows should be counted and aged.
	now := time.Now().UTC()
	_, err = pool.Exec(ctx, `
		INSERT INTO outbox (event_id, event_type, payload, status, created_at)
		VALUES
			($1, 'daily.completed', '{"version":1}'::jsonb, 'PUBLISHED', $4),
			($2, 'daily.completed', '{"version":1}'::jsonb, 'PENDING',   $5),
			($3, 'daily.missed',    '{"version":1}'::jsonb, 'PENDING',   $6)
	`, uuid.New(), uuid.New(), uuid.New(),
		now.Add(-300*time.Second),
		now.Add(-90*time.Second),
		now.Add(-10*time.Second),
	)
	if err != nil {
		t.Fatalf("insert outbox rows: %v", err)
	}

	row, err := q.CountAndOldestPendingOutbox(ctx)
	if err != nil {
		t.Fatalf("CountAndOldestPendingOutbox (populated): %v", err)
	}
	if row.PendingCount != 2 {
		t.Errorf("PendingCount = %d, want 2", row.PendingCount)
	}
	if row.OldestPendingAgeSeconds < 85 || row.OldestPendingAgeSeconds > 150 {
		t.Errorf("OldestPendingAgeSeconds = %f, want ~90s (excluding 300s PUBLISHED row)", row.OldestPendingAgeSeconds)
	}

	// 3. Verify RegisterOutboxMetrics + Prometheus scrape reflects the real DB query.
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
	shutdown, err := telemetry.Setup(ctx, "daily-service")
	if err != nil {
		t.Fatalf("telemetry.Setup: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	reg, err := events.RegisterOutboxMetrics("daily-service", func(qCtx context.Context) (events.OutboxBacklogSnapshot, error) {
		r, err := q.CountAndOldestPendingOutbox(qCtx)
		if err != nil {
			return events.OutboxBacklogSnapshot{}, err
		}
		return events.OutboxBacklogSnapshot{
			PendingCount:            r.PendingCount,
			OldestPendingAgeSeconds: r.OldestPendingAgeSeconds,
		}, nil
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("RegisterOutboxMetrics: %v", err)
	}
	defer func() { _ = reg.Unregister() }()

	rec := httptest.NewRecorder()
	telemetry.PrometheusHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `galaxify_outbox_pending_count{service="daily-service"} 2`) {
		t.Errorf("GET /metrics missing pending_count=2:\n%s", body)
	}
	if !strings.Contains(body, `galaxify_outbox_oldest_pending_age_seconds{service="daily-service"} `) {
		t.Errorf("GET /metrics missing oldest_pending_age_seconds:\n%s", body)
	}
}
