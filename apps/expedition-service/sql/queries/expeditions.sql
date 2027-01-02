-- name: InsertExpedition :one
INSERT INTO expeditions (
    user_id, materials_invested, success_chance, resolve_at, status
) VALUES (
    $1, $2, $3, $4, $5
)
RETURNING *;

-- name: GetByID :one
SELECT * FROM expeditions
WHERE id = $1;

-- name: GetByIDAndUser :one
SELECT * FROM expeditions
WHERE id = $1 AND user_id = $2;

-- name: GetResultByExpedition :one
SELECT * FROM expedition_results
WHERE expedition_id = $1;

-- name: GetForUpdateByID :one
SELECT * FROM expeditions
WHERE id = $1
FOR UPDATE;

-- name: ConfirmFunding :one
UPDATE expeditions
SET status = 'IN_FLIGHT',
    success_chance = $2,
    resolve_at = $3
WHERE id = $1 AND status = 'FUNDING_PENDING'
RETURNING *;

-- name: RejectFunding :one
UPDATE expeditions
SET status = 'FUNDING_REJECTED'
WHERE id = $1 AND status = 'FUNDING_PENDING'
RETURNING *;

-- name: GetCurrentByUser :one
SELECT * FROM expeditions
WHERE user_id = $1 AND status IN ('FUNDING_PENDING', 'IN_FLIGHT')
ORDER BY created_at DESC
LIMIT 1;

-- name: ListByUser :many
SELECT * FROM expeditions
WHERE user_id = $1
ORDER BY created_at DESC
LIMIT $2 OFFSET $3;

-- name: GetLastResolveAt :one
SELECT resolve_at FROM expeditions
WHERE user_id = $1 AND status IN ('RESOLVED', 'FAILED')
ORDER BY resolve_at DESC NULLS LAST
LIMIT 1;

-- name: InsertExpeditionResult :one
INSERT INTO expedition_results (
    expedition_id, outcome, materials_reward
) VALUES (
    $1, $2, $3
)
RETURNING *;
