package handlers

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository"
)

type createShardTenantSlackWebhookInput struct {
	TenantID    uuid.UUID `json:"tenant_id"`
	TeamID      string    `json:"team_id"`
	TeamName    string    `json:"team_name"`
	ChannelID   string    `json:"channel_id"`
	ChannelName string    `json:"channel_name"`
	WebhookURL  []byte    `json:"webhook_url"` // already encrypted by control plane
}

type createShardTenantSlackWebhookOutput struct {
	ID uuid.UUID `json:"id"`
}

func (h *shard) createShardTenantSlackWebhook(ctx context.Context, input createShardTenantSlackWebhookInput) (*createShardTenantSlackWebhookOutput, error) {
	webhook, err := h.server.V1.Slack().UpsertSlackWebhook(ctx, input.TenantID, &repository.UpsertSlackWebhookOpts{
		TeamId:      input.TeamID,
		TeamName:    input.TeamName,
		ChannelId:   input.ChannelID,
		ChannelName: input.ChannelName,
		WebhookURL:  input.WebhookURL,
	})
	if err != nil {
		return nil, fmt.Errorf("error upserting Slack webhook for tenant %s: %w", input.TenantID, err)
	}
	return &createShardTenantSlackWebhookOutput{ID: webhook.ID}, nil
}
