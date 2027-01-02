-- name: InsertUser :one
INSERT INTO users (id, email, username, password_hash)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetUserByEmail :one
SELECT * FROM users
WHERE LOWER(TRIM(email)) = $1;

-- name: GetUserIDByNormalizedEmail :one
SELECT id FROM users
WHERE LOWER(TRIM(email)) = $1;

-- name: GetUserByEmailForUpdate :one
SELECT * FROM users
WHERE LOWER(TRIM(email)) = $1
FOR UPDATE;

-- name: GetUserByID :one
SELECT * FROM users
WHERE id = $1;

-- name: GetUserByIDForUpdate :one
SELECT * FROM users
WHERE id = $1
FOR UPDATE;

-- name: UpdateUserUsername :one
UPDATE users
SET username = $1, updated_at = now()
WHERE id = $2
RETURNING *;

-- name: MarkUserEmailVerified :execrows
UPDATE users
SET email_verified = true,
    email_verified_at = COALESCE(email_verified_at, now()),
    updated_at = now()
WHERE id = $1 AND email = $2;

-- name: UpdateUserEmailVerified :one
UPDATE users
SET email = $1,
    email_verified = true,
    email_verified_at = now(),
    updated_at = now()
WHERE id = $2
RETURNING *;

-- name: UpdateUserPasswordHash :exec
UPDATE users
SET password_hash = $1, updated_at = now()
WHERE id = $2;

-- name: DeleteUserByID :exec
DELETE FROM users
WHERE id = $1;
