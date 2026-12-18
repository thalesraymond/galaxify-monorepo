package expedition

import (
	"github.com/jackc/pgx/v5"

	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/workers/expedition-worker/internal/database"
)

// NewOutboxBatch adapts an expedition database transaction to the shared outbox drainer.
func NewOutboxBatch(tx pgx.Tx) events.OutboxBatch {
	return events.NewOutboxBatch(tx, database.New(tx), func(row database.Outbox) events.OutboxRecord {
		return events.NewOutboxRecord(row.ID, row.EventID, row.EventType, row.Payload, row.RequestID.String, row.CreatedAt.Time).
			WithTrace(row.Traceparent.String, row.Tracestate.String)
	})
}
