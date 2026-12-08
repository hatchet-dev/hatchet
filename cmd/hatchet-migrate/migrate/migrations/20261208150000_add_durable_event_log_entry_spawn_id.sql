-- +goose Up
ALTER TABLE v1_durable_event_log_entry ADD COLUMN spawn_id UUID;

-- +goose Down
ALTER TABLE v1_durable_event_log_entry DROP COLUMN spawn_id;
