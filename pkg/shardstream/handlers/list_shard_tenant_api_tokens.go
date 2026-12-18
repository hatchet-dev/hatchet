package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

type apiTokenShardData struct {
	ID        uuid.UUID `json:"id"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Name      string    `json:"name"`
	ExpiresAt time.Time `json:"expires_at"`
	ReadOnly  bool      `json:"read_only"`
	// Capabilities is nil for tokens that predate capabilities.
	Capabilities []string `json:"capabilities"`
}

type listShardTenantApiTokensInput struct {
	TenantID uuid.UUID `json:"tenant_id"`
}

type listShardTenantApiTokensOutput struct {
	Tokens []apiTokenShardData `json:"tokens"`
}

func (h *shard) listShardTenantApiTokens(ctx context.Context, input listShardTenantApiTokensInput) (*listShardTenantApiTokensOutput, error) {
	tokens, err := h.server.V1.APIToken().ListAPITokensByTenant(ctx, input.TenantID)
	if err != nil {
		return nil, fmt.Errorf("error listing API tokens for tenant %s: %w", input.TenantID, err)
	}
	out := make([]apiTokenShardData, 0, len(tokens))
	for _, token := range tokens {
		data := apiTokenShardData{
			ID:           token.ID,
			CreatedAt:    token.CreatedAt.Time,
			UpdatedAt:    token.UpdatedAt.Time,
			ReadOnly:     token.ReadOnly,
			Capabilities: token.Capabilities,
		}
		if token.Name.Valid {
			data.Name = token.Name.String
		}
		if token.ExpiresAt.Valid {
			data.ExpiresAt = token.ExpiresAt.Time
		}
		out = append(out, data)
	}
	return &listShardTenantApiTokensOutput{Tokens: out}, nil
}
