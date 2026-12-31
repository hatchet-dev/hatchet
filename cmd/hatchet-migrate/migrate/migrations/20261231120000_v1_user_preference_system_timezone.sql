-- +goose Up
ALTER TABLE v1_user_preference ALTER COLUMN timezone SET DEFAULT 'system';

-- +goose Down
ALTER TABLE v1_user_preference ALTER COLUMN timezone SET DEFAULT 'UTC';
