-- Minimal schema stubs for sqlc code generation.
-- The authoritative migration files live in apps/daily-service/sql/schema/.
-- Only the tables used by the daily-cron worker are included here.

CREATE TABLE difficulty_rewards (
    difficulty       TEXT PRIMARY KEY,
    reward_materials INT  NOT NULL,
    damage_amount    INT  NOT NULL
);

CREATE TABLE users_cache (
    id UUID PRIMARY KEY
);

CREATE TABLE dailies (
    id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id     UUID        NOT NULL REFERENCES users_cache(id) ON DELETE CASCADE,
    title       TEXT        NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    difficulty  TEXT        NOT NULL REFERENCES difficulty_rewards(difficulty),
    due_date    TIMESTAMPTZ NOT NULL,
    time_zone   TEXT        NOT NULL DEFAULT 'UTC',
    status      TEXT        NOT NULL DEFAULT 'PENDING',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE daily_history (
    id          UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    daily_id    UUID        NOT NULL,
    user_id     UUID        NOT NULL,
    title       TEXT        NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    difficulty  TEXT        NOT NULL,
    due_date    TIMESTAMPTZ NOT NULL,
    time_zone   TEXT        NOT NULL DEFAULT 'UTC',
    status      TEXT        NOT NULL,
    completed_at TIMESTAMPTZ,
    missed_at   TIMESTAMPTZ,
    archived_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Mirrors apps/daily-service/sql/schema/008_daily_history_consistency_idx.sql.
CREATE INDEX daily_history_user_due_idx
    ON daily_history (user_id, due_date DESC, archived_at DESC, id DESC);

-- Mirrors apps/daily-service/sql/schema/009_daily_history_streak_index.sql.
CREATE INDEX daily_history_user_daily_order_idx
    ON daily_history (user_id, daily_id, due_date ASC, archived_at ASC, id ASC);

-- Mirrors apps/daily-service/sql/schema/007_safe_orbit.sql.
CREATE TABLE safe_orbit_intervals (
    id         UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id    UUID        NOT NULL REFERENCES users_cache(id) ON DELETE CASCADE,
    starts_at  TIMESTAMPTZ NOT NULL,
    ends_at    TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (ends_at IS NULL OR ends_at >= starts_at + interval '1 hour')
);

CREATE UNIQUE INDEX safe_orbit_intervals_active_user_idx
    ON safe_orbit_intervals (user_id)
    WHERE ends_at IS NULL;

CREATE INDEX safe_orbit_intervals_user_bounds_idx
    ON safe_orbit_intervals (user_id, starts_at, ends_at);

-- Mirrors apps/daily-service/sql/schema/004_outbox.sql. Staged here only so
-- sqlc can generate the outbox queries the daily-cron worker needs.
CREATE TABLE outbox (
    id           BIGSERIAL PRIMARY KEY,
    event_id     UUID NOT NULL UNIQUE,
    event_type   TEXT NOT NULL,
    payload      JSONB NOT NULL,
    request_id   TEXT,
    traceparent  TEXT,
    tracestate   TEXT,
    status       TEXT NOT NULL DEFAULT 'PENDING'
                 CHECK (status IN ('PENDING', 'PUBLISHED')),
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at TIMESTAMPTZ
);

