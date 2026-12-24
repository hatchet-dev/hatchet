package transformers

import (
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func ToV1OutboundWebhook(webhook *sqlcv1.V1OutboundWebhook) gen.V1OutboundWebhook {
	return gen.V1OutboundWebhook{
		TenantId:       webhook.TenantID.String(),
		Name:           webhook.Name,
		Subscriptions:  webhook.Subscriptions,
		DestinationUrl: webhook.DestinationUrl,
		AuthType:       webhook.AuthMethod,
	}
}

func ToV1OutboundWebhookList(webhooks []*sqlcv1.V1OutboundWebhook) gen.V1OutboundWebhookList {
	rows := make([]gen.V1OutboundWebhook, len(webhooks))

	for i, webhook := range webhooks {
		rows[i] = ToV1OutboundWebhook(webhook)
	}

	return gen.V1OutboundWebhookList{Rows: rows}
}
