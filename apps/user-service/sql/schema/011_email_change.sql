-- +goose Up
CREATE UNIQUE INDEX users_email_lower_idx
    ON users (LOWER(TRIM(email)));

CREATE TABLE email_change_requests (
    id          BIGSERIAL   PRIMARY KEY,
    user_id     UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    new_email   TEXT        NOT NULL,
    token_hash  TEXT        NOT NULL UNIQUE,
    expires_at  TIMESTAMPTZ NOT NULL,
    consumed_at TIMESTAMPTZ,
    revoked_at  TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX email_change_requests_user_created_idx
    ON email_change_requests (user_id, created_at DESC);

CREATE INDEX email_change_requests_user_active_idx
    ON email_change_requests (user_id, expires_at DESC)
    WHERE consumed_at IS NULL AND revoked_at IS NULL;

-- +goose Down
DROP INDEX IF EXISTS email_change_requests_user_active_idx;
DROP INDEX IF EXISTS email_change_requests_user_created_idx;
DROP TABLE IF EXISTS email_change_requests;
DROP INDEX IF EXISTS users_email_lower_idx;
