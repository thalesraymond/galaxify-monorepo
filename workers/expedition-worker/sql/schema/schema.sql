-- Minimal schema stubs for sqlc code generation.
-- The authoritative migration files live in apps/expedition-service/sql/schema/.
-- Only the tables used by the expedition worker are included here.

-- Mirrors apps/expedition-service/sql/schema/003_expedition_domain.sql and
-- 009_expedition_funding_lifecycle.sql.
CREATE TABLE expeditions (
    id                 UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id            UUID NOT NULL,
    materials_invested INTEGER NOT NULL CHECK (materials_invested > 0),
    success_chance     DOUBLE PRECISION NOT NULL CHECK (success_chance BETWEEN 0 AND 1),
    resolve_at         TIMESTAMPTZ,
    status             TEXT NOT NULL DEFAULT 'FUNDING_PENDING'
                       CHECK (status IN ('FUNDING_PENDING', 'FUNDING_REJECTED', 'IN_FLIGHT', 'RESOLVED', 'FAILED')),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at        TIMESTAMPTZ,
    CHECK (
        (status IN ('IN_FLIGHT', 'RESOLVED', 'FAILED') AND resolve_at IS NOT NULL)
        OR (status IN ('FUNDING_PENDING', 'FUNDING_REJECTED') AND resolve_at IS NULL)
    )
);

CREATE INDEX expeditions_user_id_idx ON expeditions (user_id);
CREATE UNIQUE INDEX expeditions_current_idx ON expeditions (user_id)
    WHERE status IN ('FUNDING_PENDING', 'IN_FLIGHT');
CREATE INDEX expeditions_resolve_at_idx ON expeditions (status, resolve_at)
    WHERE status = 'IN_FLIGHT';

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

-- Mirrors apps/expedition-service/sql/schema/008_fleet_domain.sql so sqlc
-- stays aligned with the service schema.
CREATE TABLE fleets (
    id            UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name          TEXT NOT NULL CHECK (char_length(btrim(name)) BETWEEN 1 AND 64),
    owner_user_id UUID NOT NULL,
    status        TEXT NOT NULL DEFAULT 'ACTIVE'
                  CHECK (status IN ('ACTIVE', 'DISBANDED')),
    max_members   INTEGER NOT NULL DEFAULT 5 CHECK (max_members BETWEEN 1 AND 5),
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    disbanded_at  TIMESTAMPTZ,
    CHECK ((status = 'ACTIVE' AND disbanded_at IS NULL) OR (status = 'DISBANDED' AND disbanded_at IS NOT NULL))
);

CREATE TABLE fleet_members (
    fleet_id  UUID NOT NULL REFERENCES fleets(id) ON DELETE CASCADE,
    user_id   UUID NOT NULL UNIQUE,
    role      TEXT NOT NULL CHECK (role IN ('OWNER', 'MEMBER')),
    joined_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (fleet_id, user_id)
);

CREATE UNIQUE INDEX fleet_members_one_owner_idx ON fleet_members (fleet_id)
    WHERE role = 'OWNER';
CREATE INDEX fleet_members_tenure_idx ON fleet_members (fleet_id, joined_at ASC, user_id ASC);

CREATE TABLE fleet_invitations (
    id          UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    fleet_id    UUID NOT NULL REFERENCES fleets(id) ON DELETE CASCADE,
    invite_code TEXT NOT NULL UNIQUE,
    created_by  UUID NOT NULL,
    expires_at  TIMESTAMPTZ NOT NULL,
    used_at     TIMESTAMPTZ,
    used_by     UUID,
    revoked_at  TIMESTAMPTZ,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK ((used_at IS NULL) = (used_by IS NULL))
);

CREATE INDEX fleet_invitations_fleet_open_idx ON fleet_invitations (fleet_id, created_at DESC)
    WHERE used_at IS NULL AND revoked_at IS NULL;

CREATE TABLE fleet_goals (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    fleet_id         UUID NOT NULL REFERENCES fleets(id) ON DELETE CASCADE,
    target_progress  INTEGER NOT NULL DEFAULT 15 CHECK (target_progress > 0),
    current_progress INTEGER NOT NULL DEFAULT 0 CHECK (current_progress >= 0),
    reward_materials INTEGER NOT NULL DEFAULT 25 CHECK (reward_materials >= 0),
    status           TEXT NOT NULL DEFAULT 'ACTIVE'
                     CHECK (status IN ('ACTIVE', 'COMPLETED', 'FAILED')),
    starts_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    ends_at          TIMESTAMPTZ NOT NULL,
    resolved_at      TIMESTAMPTZ,
    CHECK (ends_at > starts_at),
    CHECK ((status = 'ACTIVE' AND resolved_at IS NULL) OR (status IN ('COMPLETED', 'FAILED') AND resolved_at IS NOT NULL))
);

CREATE UNIQUE INDEX fleet_goals_active_idx ON fleet_goals (fleet_id)
    WHERE status = 'ACTIVE';
CREATE INDEX fleet_goals_expiry_idx ON fleet_goals (status, ends_at)
    WHERE status = 'ACTIVE';

CREATE TABLE fleet_goal_contributions (
    id             UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    fleet_goal_id  UUID NOT NULL REFERENCES fleet_goals(id) ON DELETE CASCADE,
    user_id        UUID NOT NULL,
    event_id       UUID NOT NULL,
    contributed_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (fleet_goal_id, event_id)
);

CREATE INDEX fleet_goal_contributions_goal_user_idx
    ON fleet_goal_contributions (fleet_goal_id, user_id);

CREATE TABLE fleet_goal_rewards (
    reward_id         UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    fleet_goal_id     UUID NOT NULL REFERENCES fleet_goals(id) ON DELETE CASCADE,
    user_id           UUID NOT NULL,
    materials_reward  INTEGER NOT NULL CHECK (materials_reward >= 0),
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (fleet_goal_id, user_id)
);
