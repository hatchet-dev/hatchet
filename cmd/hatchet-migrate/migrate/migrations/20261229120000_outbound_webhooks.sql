-- +goose Up
-- +goose StatementBegin
CREATE TYPE v1_outbound_webhook_event_type AS ENUM ('task-started', 'task-completed', 'task-failed', 'task-cancelled');

CREATE TABLE v1_outbound_webhook (
    tenant_id UUID NOT NULL,
    name TEXT NOT NULL,
    workflow_id UUID NOT NULL,
    subscriptions v1_outbound_webhook_event_type[] NOT NULL,
    destination_url TEXT NOT NULL,

    encrypted_signing_secret BYTEA NOT NULL,

    inserted_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CHECK (CARDINALITY(subscriptions) > 0),
    PRIMARY KEY (tenant_id, name)
);

ALTER TYPE v1_operator_kind ADD VALUE IF NOT EXISTS 'OUTBOUND_WEBHOOK';
ALTER TYPE "LimitResource" ADD VALUE IF NOT EXISTS 'OUTBOUND_WEBHOOK';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE v1_outbound_webhook;
DROP TYPE v1_outbound_webhook_event_type;
-- +goose StatementEnd
