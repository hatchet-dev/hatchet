-- name: UpsertOutboundWebhook :one
INSERT INTO v1_outbound_webhook (
    tenant_id,
    name,
    subscriptions,
    destination_url,
    auth_method,
    auth__basic__username,
    auth__basic__password,
    auth__api_key__header_name,
    auth__api_key__key,
    auth__hmac__algorithm,
    auth__hmac__encoding,
    auth__hmac__signature_header_name,
    auth__hmac__webhook_signing_secret
) VALUES (
    @tenantId::UUID,
    @name::TEXT,
    @subscriptions::v1_outbound_webhook_event_type[],
    @destinationUrl::TEXT,
    @authMethod::v1_incoming_webhook_auth_type,
    sqlc.narg('authBasicUsername')::TEXT,
    @authBasicPassword::BYTEA,
    sqlc.narg('authApiKeyHeaderName')::TEXT,
    @authApiKeyKey::BYTEA,
    sqlc.narg('authHmacAlgorithm')::v1_incoming_webhook_hmac_algorithm,
    sqlc.narg('authHmacEncoding')::v1_incoming_webhook_hmac_encoding,
    sqlc.narg('authHmacSignatureHeaderName')::TEXT,
    @authHmacWebhookSigningSecret::BYTEA
)
ON CONFLICT (tenant_id, name) DO UPDATE
SET
    subscriptions = EXCLUDED.subscriptions,
    destination_url = EXCLUDED.destination_url,
    auth_method = EXCLUDED.auth_method,
    auth__basic__username = EXCLUDED.auth__basic__username,
    auth__basic__password = EXCLUDED.auth__basic__password,
    auth__api_key__header_name = EXCLUDED.auth__api_key__header_name,
    auth__api_key__key = EXCLUDED.auth__api_key__key,
    auth__hmac__algorithm = EXCLUDED.auth__hmac__algorithm,
    auth__hmac__encoding = EXCLUDED.auth__hmac__encoding,
    auth__hmac__signature_header_name = EXCLUDED.auth__hmac__signature_header_name,
    auth__hmac__webhook_signing_secret = EXCLUDED.auth__hmac__webhook_signing_secret,
    updated_at = CURRENT_TIMESTAMP
RETURNING *
;

-- name: ListOutboundWebhooksForTenant :many
SELECT *
FROM v1_outbound_webhook
WHERE
    tenant_id = @tenantId::UUID
;

-- name: DeleteOutboundWebhook :one
DELETE FROM v1_outbound_webhook
WHERE
    tenant_id = @tenantId::UUID
    AND name = @name::TEXT
RETURNING *
;
