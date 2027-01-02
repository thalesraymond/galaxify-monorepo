-- name: InsertEmailChangeRequest :one
INSERT INTO email_change_requests (user_id, new_email, token_hash, expires_at)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetEmailChangeRequestByHash :one
SELECT * FROM email_change_requests
WHERE token_hash = $1;

-- name: GetEmailChangeRequestByHashForUpdate :one
SELECT * FROM email_change_requests
WHERE token_hash = $1
FOR UPDATE;

-- name: GetActiveEmailChangeRequestForUser :one
SELECT * FROM email_change_requests
WHERE user_id = $1
  AND consumed_at IS NULL
  AND revoked_at IS NULL
  AND expires_at > $2
ORDER BY created_at DESC, id DESC
LIMIT 1;

-- name: ConsumeEmailChangeRequest :exec
UPDATE email_change_requests
SET consumed_at = now()
WHERE id = $1;

-- name: RevokeActiveEmailChangeRequestsForUser :exec
UPDATE email_change_requests
SET revoked_at = now()
WHERE user_id = $1 AND consumed_at IS NULL AND revoked_at IS NULL;

-- name: RevokeOlderActiveEmailChangeRequestsForUser :exec
UPDATE email_change_requests
SET revoked_at = now()
WHERE user_id = $1 AND id < $2 AND consumed_at IS NULL AND revoked_at IS NULL;

-- name: RevokeOtherActiveEmailChangeRequestsForUser :exec
UPDATE email_change_requests
SET revoked_at = now()
WHERE user_id = $1 AND id <> $2 AND consumed_at IS NULL AND revoked_at IS NULL;

-- name: DeleteEmailChangeRequestByID :exec
DELETE FROM email_change_requests
WHERE id = $1;

-- name: ListRecentEmailChangeRequestTimesForUser :many
SELECT created_at FROM email_change_requests
WHERE user_id = $1 AND created_at > $2
ORDER BY created_at DESC;
