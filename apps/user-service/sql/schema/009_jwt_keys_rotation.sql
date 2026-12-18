-- +goose Up
ALTER TABLE jwt_keys
    ALTER COLUMN private_key DROP NOT NULL,
    ADD COLUMN status TEXT NOT NULL DEFAULT 'RETIRED'
        CHECK (status IN ('ACTIVE', 'VERIFY_ONLY', 'RETIRED', 'REVOKED')),
    ADD COLUMN verify_until TIMESTAMPTZ,
    ADD COLUMN updated_at TIMESTAMPTZ NOT NULL DEFAULT now();

WITH newest AS (
    SELECT kid
    FROM jwt_keys
    ORDER BY created_at DESC, kid DESC
    LIMIT 1
)
UPDATE jwt_keys
SET status = 'ACTIVE'
WHERE kid IN (SELECT kid FROM newest);

UPDATE jwt_keys
SET private_key = NULL
WHERE status <> 'ACTIVE';

CREATE UNIQUE INDEX jwt_keys_single_active_idx
    ON jwt_keys (status)
    WHERE status = 'ACTIVE';

-- +goose Down
DROP INDEX IF EXISTS jwt_keys_single_active_idx;
DELETE FROM jwt_keys WHERE private_key IS NULL;
ALTER TABLE jwt_keys
    DROP COLUMN updated_at,
    DROP COLUMN verify_until,
    DROP COLUMN status,
    ALTER COLUMN private_key SET NOT NULL;
