-- name: InsertEmailVerificationToken :one
INSERT INTO email_verification_tokens (user_id, email, token_hash, expires_at)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetEmailVerificationTokenByHash :one
SELECT * FROM email_verification_tokens
WHERE token_hash = $1;

-- name: GetEmailVerificationTokenByHashForUpdate :one
SELECT * FROM email_verification_tokens
WHERE token_hash = $1
FOR UPDATE;

-- name: ConsumeEmailVerificationToken :exec
UPDATE email_verification_tokens
SET consumed_at = now()
WHERE id = $1;

-- name: RevokeActiveEmailVerificationTokensForUser :exec
UPDATE email_verification_tokens
SET revoked_at = now()
WHERE user_id = $1 AND consumed_at IS NULL AND revoked_at IS NULL;

-- name: DeleteEmailVerificationTokenByID :exec
DELETE FROM email_verification_tokens
WHERE id = $1;

-- name: ListRecentEmailVerificationTokenTimesForUser :many
SELECT created_at FROM email_verification_tokens
WHERE user_id = $1 AND created_at > $2
ORDER BY created_at DESC;
