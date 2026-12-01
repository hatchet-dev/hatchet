-- +goose Up
-- NULL means the token predates capabilities and resolves to "all", or "read-only" for read-only tokens.
ALTER TABLE "APIToken" ADD COLUMN "capabilities" TEXT[];
ALTER TABLE "APIToken" ADD COLUMN "revokedAt" TIMESTAMPTZ(3);

-- +goose Down
ALTER TABLE "APIToken" DROP COLUMN "revokedAt";
ALTER TABLE "APIToken" DROP COLUMN "capabilities";
