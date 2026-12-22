-- name: GetFundingLedgerByExpedition :one
SELECT * FROM expedition_funding_ledger WHERE expedition_id = $1;

-- name: InsertFundingLedger :exec
INSERT INTO expedition_funding_ledger (
    expedition_id,
    user_id,
    materials_invested,
    status,
    hull_health,
    materials_balance
) VALUES ($1, $2, $3, $4, $5, $6);
