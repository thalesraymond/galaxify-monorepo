-- name: GetByUser :one
SELECT * FROM ships WHERE user_id = $1;

-- name: GetByUserForUpdate :one
SELECT * FROM ships WHERE user_id = $1 FOR UPDATE;

-- name: AddMaterials :one
UPDATE ships SET materials_balance = materials_balance + $2, revision = revision + 1, updated_at = now() WHERE user_id = $1 RETURNING *;

-- name: DeductMaterials :one
UPDATE ships SET materials_balance = materials_balance - $1, revision = revision + 1, updated_at = now() WHERE user_id = $2 RETURNING *;

-- name: DeductMaterialsIfSufficient :one
UPDATE ships SET materials_balance = materials_balance - $2, revision = revision + 1, updated_at = now() WHERE user_id = $1 AND materials_balance >= $2 RETURNING *;

-- name: ApplyDamage :one
UPDATE ships SET hull_health = GREATEST(0, hull_health - $2), revision = revision + 1, updated_at = now() WHERE user_id = $1 RETURNING *;

-- name: Repair :one
UPDATE ships SET hull_health = LEAST(100, hull_health + $3), materials_balance = materials_balance - $2, revision = revision + 1, updated_at = now() WHERE user_id = $1 AND materials_balance >= $2 RETURNING *;

-- name: CreateShip :exec
INSERT INTO ships (user_id, hull_health, materials_balance, level)
VALUES ($1, $2, $3, $4)
ON CONFLICT (user_id) DO NOTHING;

-- name: BackfillShipRevisions :many
WITH batch AS (
    SELECT user_id
    FROM ships
    WHERE revision = 0
    ORDER BY user_id
    LIMIT $1
    FOR UPDATE SKIP LOCKED
)
UPDATE ships
SET revision = 1, updated_at = now()
FROM batch
WHERE ships.user_id = batch.user_id
RETURNING ships.*;

-- name: ListAllShips :many
SELECT * FROM ships ORDER BY user_id;

-- name: CountShipRevisionStats :one
SELECT
    COUNT(*)::bigint AS total_ships,
    COUNT(*) FILTER (WHERE revision = 0)::bigint AS unbackfilled_ships,
    COUNT(*) FILTER (WHERE revision >= 1)::bigint AS backfilled_ships
FROM ships;
