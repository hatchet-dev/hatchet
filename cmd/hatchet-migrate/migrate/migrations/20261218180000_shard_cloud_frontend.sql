-- +goose Up
ALTER TABLE shard_identity_write_lock ADD COLUMN cloud_frontend_url text;

-- Earlier enrollments used the pinned Cloud origin for both JWTs and the dashboard.
UPDATE shard_identity_write_lock
SET cloud_frontend_url = exchange_issuer
WHERE state = 'bound' AND exchange_issuer = 'https://cloud.hatchet.run';

-- +goose Down
ALTER TABLE shard_identity_write_lock DROP COLUMN cloud_frontend_url;
