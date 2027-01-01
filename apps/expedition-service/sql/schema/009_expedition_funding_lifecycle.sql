-- +goose Up
ALTER TABLE expeditions
    DROP CONSTRAINT IF EXISTS expeditions_status_check;

ALTER TABLE expeditions
    ALTER COLUMN status SET DEFAULT 'FUNDING_PENDING',
    ALTER COLUMN resolve_at DROP NOT NULL;

ALTER TABLE expeditions
    ADD CONSTRAINT expeditions_status_check
        CHECK (status IN ('FUNDING_PENDING', 'FUNDING_REJECTED', 'IN_FLIGHT', 'RESOLVED', 'FAILED')),
    ADD CONSTRAINT expeditions_resolve_at_status_check
        CHECK (
            (status IN ('IN_FLIGHT', 'RESOLVED', 'FAILED') AND resolve_at IS NOT NULL)
            OR (status IN ('FUNDING_PENDING', 'FUNDING_REJECTED') AND resolve_at IS NULL)
        );

DROP INDEX expeditions_current_idx;
CREATE UNIQUE INDEX expeditions_current_idx ON expeditions (user_id)
    WHERE status IN ('FUNDING_PENDING', 'IN_FLIGHT');

-- +goose Down
DROP INDEX expeditions_current_idx;
CREATE UNIQUE INDEX expeditions_current_idx ON expeditions (user_id, status)
    WHERE status = 'IN_FLIGHT';

ALTER TABLE expeditions
    DROP CONSTRAINT IF EXISTS expeditions_resolve_at_status_check,
    DROP CONSTRAINT IF EXISTS expeditions_status_check;

ALTER TABLE expeditions
    ALTER COLUMN status SET DEFAULT 'IN_FLIGHT',
    ALTER COLUMN resolve_at SET NOT NULL;

ALTER TABLE expeditions
    ADD CONSTRAINT expeditions_status_check
        CHECK (status IN ('IN_FLIGHT', 'RESOLVED', 'FAILED'));
