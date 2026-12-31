-- +goose Up
ALTER TABLE v1_user_preference ALTER COLUMN timezone DROP NOT NULL, ALTER COLUMN timezone DROP DEFAULT;

-- +goose Down
UPDATE v1_user_preference SET timezone = 'UTC' WHERE timezone IS NULL;
ALTER TABLE v1_user_preference ALTER COLUMN timezone SET DEFAULT 'UTC', ALTER COLUMN timezone SET NOT NULL;
