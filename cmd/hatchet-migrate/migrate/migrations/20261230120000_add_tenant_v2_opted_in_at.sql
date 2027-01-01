-- +goose Up
-- Fail rather than hold up every read of "Tenant" behind a long transaction.
SET LOCAL lock_timeout = '5s';

ALTER TABLE "Tenant" ADD COLUMN "v2OptedInAt" TIMESTAMPTZ;

-- +goose Down
ALTER TABLE "Tenant" DROP COLUMN "v2OptedInAt";
