//go:build integration

package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

type recordedPublish struct {
	eventType string
	payload   string
	requestID string
}

type integrationPublisher struct {
	failSecondCall bool
	calls          int
	published      []recordedPublish
}

func (p *integrationPublisher) Publish(ctx context.Context, eventType string, payload any, _ ...events.PublishOption) error {
	p.calls++
	if p.failSecondCall && p.calls == 2 {
		return errors.New("transient broker error")
	}
	raw, _ := payload.(json.RawMessage)
	p.published = append(p.published, recordedPublish{
		eventType: eventType,
		payload:   string(raw),
		requestID: sharedhttp.RequestIDFromContext(ctx),
	})
	return nil
}

func TestPgBatchIntegrationMultiBatchAndRetryPreservesMetadata(t *testing.T) {
	schemaDir := filepath.Join("..", "..", "..", "..", "apps", "user-service", "sql", "schema")
	pool := pgtest.New(t, schemaDir)
	ctx := t.Context()

	id1 := uuid.MustParse("11111111-1111-1111-1111-111111111111")
	id2 := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	id3 := uuid.MustParse("33333333-3333-3333-3333-333333333333")
	t1 := time.Date(2026, 11, 16, 10, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 11, 16, 10, 1, 0, 0, time.UTC)
	t3 := time.Date(2026, 11, 16, 10, 2, 0, 0, time.UTC)

	_, err := pool.Exec(ctx, `
		INSERT INTO outbox (event_id, event_type, payload, request_id, status, created_at)
		VALUES
			($1, 'user.created', '{"version":1,"seq":1}'::jsonb, 'req-1', 'PENDING', $4),
			($2, 'user.created', '{"version":1,"seq":2}'::jsonb, NULL,    'PENDING', $5),
			($3, 'user.deleted', '{"version":1,"seq":3}'::jsonb, 'req-3', 'PENDING', $6)
	`, id1, id2, id3, t1, t2, t3)
	if err != nil {
		t.Fatalf("insert outbox rows: %v", err)
	}

	// Verify NewPgBatch maps all metadata faithfully before draining.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("begin inspect tx: %v", err)
	}
	records, err := NewPgBatch(tx).ListPending(ctx, 10)
	if err != nil {
		t.Fatalf("ListPending() error = %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("len(records) = %d, want 3", len(records))
	}
	if records[0].EventID != id1.String() || records[0].RequestID != "req-1" || !records[0].OccurredAt.Equal(t1) {
		t.Errorf("record[0] = %+v", records[0])
	}
	if records[1].EventID != id2.String() || records[1].RequestID != "" || !records[1].OccurredAt.Equal(t2) {
		t.Errorf("record[1] = %+v", records[1])
	}
	_ = tx.Rollback(ctx)

	pub := &integrationPublisher{failSecondCall: true}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	drainer := events.NewOutboxDrainer(func(ctx context.Context) (events.OutboxBatch, error) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		return NewPgBatch(tx), nil
	}, pub, logger)

	cfg := DefaultConfig()
	cfg.BatchSize = 2
	runner := NewRunner(
		drainer,
		WithConfig(cfg),
		WithLogger(logger),
		WithSleep(func(context.Context, time.Duration) error { return nil }),
	)

	summary, err := runner.Run(ctx, ctx)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	if summary.StopReason != StopReasonEmpty {
		t.Errorf("StopReason = %q, want %q", summary.StopReason, StopReasonEmpty)
	}
	// Batch 1 (id1 ok, id2 fail) -> Batch 2 (id2 ok, id3 ok) -> Batch 3 (empty).
	if summary.AttemptedBatches != 3 || summary.PublishedEvents != 3 || summary.FailedEvents != 1 {
		t.Errorf("summary = %+v, want AttemptedBatches=3 PublishedEvents=3 FailedEvents=1", summary)
	}

	var pendingCount int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE status = 'PENDING'`).Scan(&pendingCount); err != nil {
		t.Fatalf("count pending: %v", err)
	}
	if pendingCount != 0 {
		t.Errorf("pendingCount = %d, want 0", pendingCount)
	}
}
