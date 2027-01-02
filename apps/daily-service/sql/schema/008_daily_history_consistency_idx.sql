-- +goose Up
CREATE INDEX daily_history_user_due_idx
    ON daily_history (user_id, due_date DESC, archived_at DESC, id DESC);

-- +goose Down
DROP INDEX daily_history_user_due_idx;
