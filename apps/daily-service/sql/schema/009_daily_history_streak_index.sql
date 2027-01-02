-- +goose Up
CREATE INDEX daily_history_user_daily_order_idx
    ON daily_history (user_id, daily_id, due_date ASC, archived_at ASC, id ASC);

-- +goose Down
DROP INDEX daily_history_user_daily_order_idx;
