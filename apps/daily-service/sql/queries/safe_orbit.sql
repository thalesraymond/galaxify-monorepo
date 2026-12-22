-- name: LockUserCache :one
SELECT id FROM users_cache WHERE id = $1 FOR UPDATE;

-- name: GetActiveSafeOrbit :one
SELECT * FROM safe_orbit_intervals
WHERE user_id = $1
  AND starts_at <= @at
  AND (ends_at IS NULL OR @at < ends_at)
ORDER BY starts_at DESC
LIMIT 1;

-- name: CreateSafeOrbit :one
INSERT INTO safe_orbit_intervals (
    user_id, starts_at, ends_at, created_at, updated_at
) VALUES (
    @user_id, @starts_at, @ends_at, @starts_at, @starts_at
) RETURNING *;

-- name: ExitSafeOrbit :one
UPDATE safe_orbit_intervals
SET ends_at = @ends_at,
    updated_at = @ends_at
WHERE id = @id AND user_id = @user_id
RETURNING *;
