-- sqlc does not read goose migrations. The table is created by
-- 20261208180000_shard_stream_credential.sql.
CREATE TABLE shard_stream_credential (
    id boolean PRIMARY KEY DEFAULT true,
    token TEXT NOT NULL,
    stream_url TEXT NOT NULL,
    CONSTRAINT shard_stream_credential_singleton CHECK (id)
);
