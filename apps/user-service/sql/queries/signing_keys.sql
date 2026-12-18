-- name: GetActiveSigningKey :one
SELECT kid, private_key, public_key, created_at, status, verify_until, updated_at
FROM jwt_keys
WHERE status = 'ACTIVE'
LIMIT 1;

-- name: GetActiveSigningKeyForUpdate :one
SELECT kid, private_key, public_key, created_at, status, verify_until, updated_at
FROM jwt_keys
WHERE status = 'ACTIVE'
LIMIT 1
FOR UPDATE;

-- name: GetSigningKeyByKidForUpdate :one
SELECT kid, private_key, public_key, created_at, status, verify_until, updated_at
FROM jwt_keys
WHERE kid = $1
LIMIT 1
FOR UPDATE;

-- name: ListPublishableKeys :many
SELECT kid, private_key, public_key, created_at, status, verify_until, updated_at
FROM jwt_keys
WHERE status = 'ACTIVE'
   OR (status = 'VERIFY_ONLY' AND verify_until > now())
ORDER BY created_at DESC, kid DESC;

-- name: ListSigningKeyStatuses :many
SELECT kid, status, verify_until, created_at, updated_at
FROM jwt_keys
ORDER BY created_at DESC, kid DESC;

-- name: InsertActiveSigningKeyIfNone :one
INSERT INTO jwt_keys (kid, private_key, public_key, status)
VALUES ($1, $2, $3, 'ACTIVE')
ON CONFLICT (status) WHERE status = 'ACTIVE' DO NOTHING
RETURNING kid, private_key, public_key, created_at, status, verify_until, updated_at;

-- name: InsertActiveSigningKey :one
INSERT INTO jwt_keys (kid, private_key, public_key, status)
VALUES ($1, $2, $3, 'ACTIVE')
RETURNING kid, private_key, public_key, created_at, status, verify_until, updated_at;

-- name: SweepExpiredVerifyOnlyKeys :exec
UPDATE jwt_keys
SET status = 'RETIRED',
    private_key = NULL,
    updated_at = now()
WHERE status = 'VERIFY_ONLY'
  AND verify_until <= now();

-- name: DemoteActiveKeyToVerifyOnly :one
UPDATE jwt_keys
SET status = 'VERIFY_ONLY',
    private_key = NULL,
    verify_until = $1,
    updated_at = now()
WHERE status = 'ACTIVE'
RETURNING kid, private_key, public_key, created_at, status, verify_until, updated_at;

-- name: RevokeKeyByKid :one
UPDATE jwt_keys
SET status = 'REVOKED',
    private_key = NULL,
    verify_until = NULL,
    updated_at = now()
WHERE kid = $1
RETURNING kid, private_key, public_key, created_at, status, verify_until, updated_at;
