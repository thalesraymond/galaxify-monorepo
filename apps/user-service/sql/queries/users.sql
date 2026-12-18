-- name: InsertUser :one
INSERT INTO users (id, email, username, password_hash)
VALUES ($1, $2, $3, $4)
RETURNING *;

-- name: GetUserByEmail :one
SELECT * FROM users
WHERE email = $1;

-- name: GetUserByEmailForUpdate :one
SELECT * FROM users
WHERE email = $1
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

-- name: UpdateUserPasswordHash :exec
UPDATE users
SET password_hash = $1, updated_at = now()
WHERE id = $2;

-- name: DeleteUserByID :exec
DELETE FROM users
WHERE id = $1;
