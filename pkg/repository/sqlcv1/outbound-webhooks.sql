-- name: UpsertOutboundWebhook :one
INSERT INTO v1_outbound_webhook (tenant_id, name, workflow_id, subscriptions, destination_url, encrypted_signing_secret)
VALUES (@tenantId::UUID, @name::TEXT, @workflowId::UUID, @subscriptions::v1_outbound_webhook_event_type[], @destinationUrl::TEXT, @encryptedSigningSecret::BYTEA)
ON CONFLICT (tenant_id, name) DO UPDATE
SET
    workflow_id = EXCLUDED.workflow_id,
    subscriptions = EXCLUDED.subscriptions,
    destination_url = EXCLUDED.destination_url,
    encrypted_signing_secret = EXCLUDED.encrypted_signing_secret,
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
