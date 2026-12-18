-- +goose Up
ALTER TABLE ships
    ADD COLUMN revision BIGINT NOT NULL DEFAULT 0 CHECK (revision >= 0);

-- +goose Down
ALTER TABLE ships
    DROP COLUMN revision;
