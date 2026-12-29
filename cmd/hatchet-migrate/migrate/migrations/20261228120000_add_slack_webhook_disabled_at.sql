-- +goose Up
ALTER TABLE "SlackAppWebhook" ADD COLUMN "disabledAt" TIMESTAMPTZ;

-- +goose Down
ALTER TABLE "SlackAppWebhook" DROP COLUMN "disabledAt";
