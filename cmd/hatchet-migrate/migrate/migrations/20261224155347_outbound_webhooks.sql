-- +goose Up
-- +goose StatementBegin
CREATE TYPE v1_outbound_webhook_event_type AS ENUM ('task-started', 'task-completed', 'task-failed', 'task-cancelled');

CREATE TABLE v1_outbound_webhook (
    tenant_id UUID NOT NULL,
    name TEXT NOT NULL,
    subscriptions v1_outbound_webhook_event_type[] NOT NULL,
    destination_url TEXT NOT NULL,

    -- todo: auth

    CHECK (CARDINALITY(subscriptions) > 0),
    PRIMARY KEY (tenant_id, name)
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE v1_outbound_webhook;
DROP TYPE v1_outbound_webhook_event_type;
-- +goose StatementEnd
