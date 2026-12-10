-- name: SetShardStreamCredential :exec
INSERT INTO shard_stream_credential (id, token, stream_url)
VALUES (true, @token, @streamUrl)
ON CONFLICT (id) DO UPDATE
SET token = EXCLUDED.token,
    stream_url = EXCLUDED.stream_url;

-- name: GetShardStreamCredential :one
SELECT token, stream_url FROM shard_stream_credential WHERE id;
