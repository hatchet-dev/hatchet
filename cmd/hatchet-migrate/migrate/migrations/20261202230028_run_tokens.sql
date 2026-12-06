-- +goose Up
-- +goose StatementBegin
ALTER TABLE "APIToken" ADD COLUMN "runContext" JSONB;
ALTER TABLE "APIToken" ADD COLUMN "spawnCount" INTEGER NOT NULL DEFAULT 0;
ALTER TABLE "WorkflowVersion" ADD COLUMN "requiresAuth" BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE v1_task ADD COLUMN auth_context JSONB;
ALTER TABLE v1_sandbox ADD COLUMN run_token_id UUID;
CREATE INDEX "APIToken_tenantId_user_idx" ON "APIToken" ("tenantId") WHERE "internal" = false;
CREATE INDEX "APIToken_runToken_createdAt_idx" ON "APIToken" ("createdAt") WHERE "runContext" IS NOT NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX "APIToken_runToken_createdAt_idx";
DROP INDEX "APIToken_tenantId_user_idx";
ALTER TABLE v1_sandbox DROP COLUMN run_token_id;
ALTER TABLE v1_task DROP COLUMN auth_context;
ALTER TABLE "WorkflowVersion" DROP COLUMN "requiresAuth";
ALTER TABLE "APIToken" DROP COLUMN "spawnCount";
ALTER TABLE "APIToken" DROP COLUMN "runContext";
-- +goose StatementEnd
