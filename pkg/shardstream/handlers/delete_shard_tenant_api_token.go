package handlers

import (
	"context"
	"fmt"

	"github.com/google/uuid"
)

type deleteShardTenantApiTokenInput struct {
	TenantID   uuid.UUID `json:"tenant_id"`
	APITokenID uuid.UUID `json:"api_token_id"`
}

type deleteShardTenantApiTokenOutput struct{}

func (h *shard) deleteShardTenantApiToken(ctx context.Context, input deleteShardTenantApiTokenInput) (*deleteShardTenantApiTokenOutput, error) {
	apiTokenRepo := h.server.V1.APIToken()
	token, err := apiTokenRepo.GetAPITokenById(ctx, input.APITokenID)
	if err != nil {
		return nil, fmt.Errorf("error fetching API token %s: %w", input.APITokenID, err)
	}
	if token.TenantId == nil || *token.TenantId != input.TenantID {
		return nil, fmt.Errorf("API token %s does not belong to tenant %s", input.APITokenID, input.TenantID)
	}
	if err := apiTokenRepo.RevokeAPIToken(ctx, input.TenantID, input.APITokenID); err != nil {
		return nil, fmt.Errorf("error revoking API token %s: %w", input.APITokenID, err)
	}
	return &deleteShardTenantApiTokenOutput{}, nil
}
