package main

import (
	"context"
	"log"
	"os"

	"github.com/hatchet-dev/hatchet/pkg/client/rest"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	hatchet "github.com/hatchet-dev/hatchet/sdks/go"
)

func main() {
	client, err := hatchet.NewClient()
	if err != nil {
		log.Fatalf("failed to create hatchet client: %v", err)
	}

	ctx := context.Background()

	// > Create an outbound webhook
	workflowId, err := client.Workflows().GetId(ctx, "process-message")
	if err != nil {
		log.Fatalf("failed to get workflow id: %v", err)
	}

	_, err = client.Webhooks().CreateOutbound(ctx, rest.V1CreateOutboundWebhookRequest{
		Name:           "notify-on-finish",
		WorkflowId:     workflowId,
		DestinationUrl: "https://example.com/hatchet-webhooks",
		Subscriptions: []rest.V1OutboundWebhookEventType{
			enums.V1OutboundWebhookEventTypeTaskCompleted,
			enums.V1OutboundWebhookEventTypeTaskFailed,
		},
		SigningSecret: os.Getenv("HATCHET_OUTBOUND_WEBHOOK_SECRET"),
	})
	if err != nil {
		log.Fatalf("failed to create outbound webhook: %v", err)
	}
	// !!
}
