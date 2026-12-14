-- name: SetShardStreamCredential :exec
INSERT INTO shard_stream_credential (id, token_enc, stream_url)
VALUES (true, @tokenEnc, @streamUrl)
ON CONFLICT (id) DO UPDATE
SET token_enc = EXCLUDED.token_enc,
    stream_url = EXCLUDED.stream_url;

-- name: GetShardStreamCredential :one
SELECT token_enc, stream_url FROM shard_stream_credential WHERE id;
