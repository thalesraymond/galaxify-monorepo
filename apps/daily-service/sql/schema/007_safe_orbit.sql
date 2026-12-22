-- +goose Up
CREATE TABLE safe_orbit_intervals (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    user_id UUID NOT NULL REFERENCES users_cache(id) ON DELETE CASCADE,
    starts_at TIMESTAMPTZ NOT NULL,
    ends_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CHECK (ends_at IS NULL OR ends_at >= starts_at + interval '1 hour')
);

CREATE UNIQUE INDEX safe_orbit_intervals_active_user_idx
    ON safe_orbit_intervals (user_id)
    WHERE ends_at IS NULL;

CREATE INDEX safe_orbit_intervals_user_bounds_idx
    ON safe_orbit_intervals (user_id, starts_at, ends_at);

-- +goose Down
DROP TABLE safe_orbit_intervals;
