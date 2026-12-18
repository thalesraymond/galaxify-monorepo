//go:build integration

package daily

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/daily-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

func TestOutboxTraceContext_PostgresRoundTrip(t *testing.T) {
	pool := pgtest.New(t, "../../sql/schema")

	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()

	const wantTP = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	const wantTS = "vendor=galaxify"

	q := database.New(tx)
	if err := q.InsertOutbox(t.Context(), database.InsertOutboxParams{
		EventID:     pgtype.UUID{Bytes: uuid.New(), Valid: true},
		EventType:   "daily.completed",
		Payload:     []byte(`{"version":1}`),
		RequestID:   pgtype.Text{String: "req-pg-1", Valid: true},
		Traceparent: pgtype.Text{String: wantTP, Valid: true},
		Tracestate:  pgtype.Text{String: wantTS, Valid: true},
	}); err != nil {
		t.Fatalf("InsertOutbox: %v", err)
	}

	batch := NewOutboxBatch(tx)
	records, err := batch.ListPending(t.Context(), 10)
	if err != nil {
		t.Fatalf("ListPending: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}
	if records[0].Traceparent != wantTP {
		t.Errorf("Traceparent = %q, want %q", records[0].Traceparent, wantTP)
	}
	if records[0].Tracestate != wantTS {
		t.Errorf("Tracestate = %q, want %q", records[0].Tracestate, wantTS)
	}
	if records[0].RequestID != "req-pg-1" {
		t.Errorf("RequestID = %q, want req-pg-1", records[0].RequestID)
	}
}
