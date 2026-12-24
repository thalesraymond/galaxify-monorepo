-- +goose Up
CREATE TABLE expedition_funding_ledger (
    expedition_id      UUID PRIMARY KEY,
    user_id            UUID NOT NULL,
    materials_invested INTEGER NOT NULL CHECK (materials_invested > 0),
    status             TEXT NOT NULL CHECK (status IN ('CONFIRMED', 'REJECTED')),
    hull_health        INTEGER NOT NULL CHECK (hull_health BETWEEN 0 AND 100),
    materials_balance  INTEGER NOT NULL CHECK (materials_balance >= 0),
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE expedition_funding_ledger;
