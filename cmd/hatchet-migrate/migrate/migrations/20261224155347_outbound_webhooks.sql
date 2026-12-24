-- +goose Up
-- +goose StatementBegin
CREATE TYPE v1_outbound_webhook_event_type AS ENUM ('task-started', 'task-completed', 'task-failed', 'task-cancelled');

CREATE TABLE v1_outbound_webhook (
    tenant_id UUID NOT NULL,
    name TEXT NOT NULL,
    subscriptions v1_outbound_webhook_event_type[] NOT NULL,
    destination_url TEXT NOT NULL,

    -- rough edge here to share these types, but I think it makes sense
    auth_method v1_incoming_webhook_auth_type NOT NULL,

    auth__basic__username TEXT,
    auth__basic__password BYTEA,

    auth__api_key__header_name TEXT,
    auth__api_key__key BYTEA,

    auth__hmac__algorithm v1_incoming_webhook_hmac_algorithm,
    auth__hmac__encoding v1_incoming_webhook_hmac_encoding,
    auth__hmac__signature_header_name TEXT,
    auth__hmac__webhook_signing_secret BYTEA,

    inserted_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP,

    CHECK (
        (
            auth_method = 'BASIC'
            AND (
                auth__basic__username IS NOT NULL
                AND auth__basic__password IS NOT NULL
            )
        )
        OR
        (
            auth_method = 'API_KEY'
            AND (
                auth__api_key__header_name IS NOT NULL
                AND auth__api_key__key IS NOT NULL
            )
        )
        OR
        (
            auth_method = 'HMAC'
            AND (
                auth__hmac__algorithm IS NOT NULL
                AND auth__hmac__encoding IS NOT NULL
                AND auth__hmac__signature_header_name IS NOT NULL
                AND auth__hmac__webhook_signing_secret IS NOT NULL
            )
        )
    ),
    CHECK (CARDINALITY(subscriptions) > 0),
    PRIMARY KEY (tenant_id, name)
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE v1_outbound_webhook;
DROP TYPE v1_outbound_webhook_event_type;
-- +goose StatementEnd
