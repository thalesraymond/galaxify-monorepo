-- +goose Up
ALTER TABLE user_ship_state_cache
    ADD COLUMN revision BIGINT NOT NULL DEFAULT 0 CHECK (revision >= 0);

-- +goose Down
ALTER TABLE user_ship_state_cache
    DROP COLUMN revision;
