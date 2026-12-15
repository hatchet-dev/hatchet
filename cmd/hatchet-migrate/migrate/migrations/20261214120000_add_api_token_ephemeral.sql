-- +goose Up
ALTER TABLE "APIToken" ADD COLUMN "ephemeral" BOOLEAN NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE "APIToken" DROP COLUMN "ephemeral";
