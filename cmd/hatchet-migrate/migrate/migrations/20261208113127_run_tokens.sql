-- +goose NO TRANSACTION

-- +goose Up
SET lock_timeout = '120s';
ALTER TABLE "APIToken" ADD COLUMN IF NOT EXISTS "runContext" JSONB;
ALTER TABLE "APIToken" ADD COLUMN IF NOT EXISTS "spawnCount" INTEGER NOT NULL DEFAULT 0;
ALTER TABLE "WorkflowVersion" ADD COLUMN IF NOT EXISTS "requiresAuth" BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE v1_task ADD COLUMN IF NOT EXISTS auth_context JSONB;
ALTER TABLE v1_sandbox ADD COLUMN IF NOT EXISTS run_token_id UUID;
CREATE INDEX CONCURRENTLY IF NOT EXISTS "APIToken_tenantId_user_idx" ON "APIToken" ("tenantId") WHERE "internal" = false;
CREATE INDEX CONCURRENTLY IF NOT EXISTS "APIToken_runToken_createdAt_idx" ON "APIToken" ("createdAt") WHERE "runContext" IS NOT NULL;

-- +goose Down
DROP INDEX CONCURRENTLY IF EXISTS "APIToken_runToken_createdAt_idx";
DROP INDEX CONCURRENTLY IF EXISTS "APIToken_tenantId_user_idx";
ALTER TABLE v1_sandbox DROP COLUMN IF EXISTS run_token_id;
ALTER TABLE v1_task DROP COLUMN IF EXISTS auth_context;
ALTER TABLE "WorkflowVersion" DROP COLUMN IF EXISTS "requiresAuth";
ALTER TABLE "APIToken" DROP COLUMN IF EXISTS "spawnCount";
ALTER TABLE "APIToken" DROP COLUMN IF EXISTS "runContext";
