-- +goose Up
ALTER TABLE outbox
    ADD COLUMN traceparent TEXT,
    ADD COLUMN tracestate TEXT;

-- +goose Down
ALTER TABLE outbox
    DROP COLUMN tracestate,
    DROP COLUMN traceparent;
