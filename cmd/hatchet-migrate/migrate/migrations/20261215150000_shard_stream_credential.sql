-- +goose Up
-- +goose StatementBegin
CREATE TABLE shard_stream_credential (
    id boolean PRIMARY KEY DEFAULT true,
    token_enc TEXT NOT NULL,
    stream_url TEXT NOT NULL,
    CONSTRAINT shard_stream_credential_singleton CHECK (id)
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE shard_stream_credential;
-- +goose StatementEnd
