-- +goose Up
ALTER TABLE v1_durable_event_log_entry ADD COLUMN satisfied_keys TEXT[];

-- +goose Down
ALTER TABLE v1_durable_event_log_entry DROP COLUMN satisfied_keys;
