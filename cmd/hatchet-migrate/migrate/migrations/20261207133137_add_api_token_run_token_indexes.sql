-- +goose NO TRANSACTION
-- +goose Up
CREATE INDEX CONCURRENTLY "APIToken_tenantId_user_idx" ON "APIToken" ("tenantId") WHERE "internal" = false;
CREATE INDEX CONCURRENTLY "APIToken_runToken_createdAt_idx" ON "APIToken" ("createdAt") WHERE "runContext" IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS "APIToken_runToken_createdAt_idx";
DROP INDEX CONCURRENTLY IF EXISTS "APIToken_tenantId_user_idx";
