package relay

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
)

const (
	listPendingOutboxSQL = `
SELECT id, event_id, event_type, payload, request_id, created_at, traceparent, tracestate
FROM outbox
WHERE status = 'PENDING'
ORDER BY created_at ASC
LIMIT $1
FOR UPDATE SKIP LOCKED`

	markOutboxPublishedSQL = `
UPDATE outbox
SET status = 'PUBLISHED', published_at = now()
WHERE id = $1`
)

type pgOutboxRow struct {
	ID          int64
	EventID     pgtype.UUID
	EventType   string
	Payload     []byte
	RequestID   pgtype.Text
	CreatedAt   pgtype.Timestamptz
	Traceparent pgtype.Text
	Tracestate  pgtype.Text
}

type pgOutboxQueries struct {
	tx pgx.Tx
}

func (q *pgOutboxQueries) ListPendingOutbox(ctx context.Context, limit int32) ([]pgOutboxRow, error) {
	rows, err := q.tx.Query(ctx, listPendingOutboxSQL, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var items []pgOutboxRow
	for rows.Next() {
		var row pgOutboxRow
		if err := rows.Scan(&row.ID, &row.EventID, &row.EventType, &row.Payload, &row.RequestID, &row.CreatedAt, &row.Traceparent, &row.Tracestate); err != nil {
			return nil, err
		}
		items = append(items, row)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func (q *pgOutboxQueries) MarkOutboxPublished(ctx context.Context, id int64) error {
	_, err := q.tx.Exec(ctx, markOutboxPublishedSQL, id)
	return err
}

// NewPgBatch adapts a service-database transaction to the shared events.OutboxBatch seam.
// Every publishing service database (User, Daily, Ship, Expedition) shares this outbox schema.
func NewPgBatch(tx pgx.Tx) events.OutboxBatch {
	return events.NewOutboxBatch(tx, &pgOutboxQueries{tx: tx}, func(row pgOutboxRow) events.OutboxRecord {
		return events.NewOutboxRecord(row.ID, row.EventID, row.EventType, row.Payload, row.RequestID.String, row.CreatedAt.Time).
			WithTrace(row.Traceparent.String, row.Tracestate.String)
	})
}
