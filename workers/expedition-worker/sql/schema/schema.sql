-- Minimal schema stubs for sqlc code generation.
-- The authoritative migration files live in apps/expedition-service/sql/schema/.
-- Only the tables used by the expedition worker are included here.

CREATE TABLE expeditions (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id            UUID NOT NULL,
    materials_invested INTEGER NOT NULL CHECK (materials_invested > 0),
    success_chance     DOUBLE PRECISION NOT NULL CHECK (success_chance BETWEEN 0 AND 1),
    resolve_at         TIMESTAMPTZ NOT NULL,
    status             TEXT NOT NULL DEFAULT 'IN_FLIGHT'
                       CHECK (status IN ('IN_FLIGHT', 'RESOLVED', 'FAILED')),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at        TIMESTAMPTZ
);

CREATE TABLE expedition_results (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    expedition_id    UUID NOT NULL REFERENCES expeditions(id) ON DELETE CASCADE,
    outcome          TEXT NOT NULL CHECK (outcome IN ('SUCCESS', 'FAILURE')),
    materials_reward INTEGER NOT NULL DEFAULT 0,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Mirrors apps/expedition-service/sql/schema/003_expedition_domain.sql,
-- 004_outbox_request_id.sql, 005_typed_expedition_reward.sql, and
-- 006_ship_cache_revision.sql. Staged here so sqlc stays aligned with the
-- service schema.
CREATE TABLE user_ship_state_cache (
    user_id           UUID PRIMARY KEY,
    hull_health       INTEGER NOT NULL CHECK (hull_health BETWEEN 0 AND 100),
    materials_balance INTEGER NOT NULL CHECK (materials_balance >= 0),
    revision          BIGINT NOT NULL DEFAULT 0 CHECK (revision >= 0),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now()
);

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
