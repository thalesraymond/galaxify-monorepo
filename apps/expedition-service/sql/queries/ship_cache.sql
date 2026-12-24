-- name: SeedShipCache :exec
INSERT INTO user_ship_state_cache (
    user_id, hull_health, materials_balance, revision
) VALUES (
    $1, $2, $3, 0
)
ON CONFLICT (user_id) DO NOTHING;

-- name: UpsertShipCache :execrows
INSERT INTO user_ship_state_cache (
    user_id, hull_health, materials_balance, revision
) VALUES (
    $1, $2, $3, $4
)
ON CONFLICT (user_id) DO UPDATE SET
    hull_health = EXCLUDED.hull_health,
    materials_balance = EXCLUDED.materials_balance,
    revision = EXCLUDED.revision,
    updated_at = now()
WHERE user_ship_state_cache.revision < EXCLUDED.revision;

-- name: GetShipCache :one
SELECT * FROM user_ship_state_cache
WHERE user_id = $1;

-- name: ListAllShipCache :many
SELECT * FROM user_ship_state_cache
ORDER BY user_id;

-- name: DeleteShipCache :exec
DELETE FROM user_ship_state_cache
WHERE user_id = $1;
