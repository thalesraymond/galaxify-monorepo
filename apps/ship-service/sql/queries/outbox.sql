-- name: InsertOutbox :exec
INSERT INTO outbox (event_id, event_type, payload, request_id, traceparent, tracestate)
VALUES ($1, $2, $3, $4, $5, $6);

-- name: ListPendingOutbox :many
SELECT * FROM outbox
WHERE status = 'PENDING'
ORDER BY created_at ASC
LIMIT $1
FOR UPDATE SKIP LOCKED;

-- name: MarkOutboxPublished :exec
UPDATE outbox
SET status = 'PUBLISHED', published_at = now()
WHERE id = $1;

-- name: CountPendingOutbox :one
SELECT COUNT(*)::bigint FROM outbox WHERE status = 'PENDING';

-- name: CountAndOldestPendingOutbox :one
SELECT COUNT(*)::bigint AS pending_count,
       COALESCE(EXTRACT(EPOCH FROM (now() - MIN(created_at))), 0)::double precision AS oldest_pending_age_seconds
FROM outbox
WHERE status = 'PENDING';
