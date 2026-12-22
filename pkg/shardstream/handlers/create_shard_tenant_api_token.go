package handlers

import (
	"context"
	"encoding/base64"
	"fmt"
	"time"

	"github.com/google/uuid"

	authtoken "github.com/hatchet-dev/hatchet/pkg/auth/token"
)

type createShardTenantApiTokenInput struct {
	TokenID      *uuid.UUID `json:"token_id,omitempty"`
	TenantID     uuid.UUID  `json:"tenant_id"`
	Name         string     `json:"name"`
	ExpiresIn    *string    `json:"expires_in,omitempty"`
	ReadOnly     *bool      `json:"read_only,omitempty"`
	Capabilities *[]string  `json:"capabilities,omitempty"`
}

type createShardTenantApiTokenOutput struct {
	EncryptedToken string    `json:"encrypted_token"`
	ID             uuid.UUID `json:"id"`
	Name           string    `json:"name"`
	ExpiresAt      time.Time `json:"expires_at"`
	// Capabilities echoes what was stored, so the control plane can refuse a token that lost its scope.
	Capabilities []string `json:"capabilities"`
}

func (h *shard) createShardTenantApiToken(ctx context.Context, input createShardTenantApiTokenInput) (*createShardTenantApiTokenOutput, error) {
	jwtManager := h.server.Auth.JWTManager
	encryption := h.server.Encryption

	var expiresAt *time.Time
	if input.ExpiresIn != nil {
		d, err := time.ParseDuration(*input.ExpiresIn)
		if err != nil {
			return nil, fmt.Errorf("invalid expires_in duration %q: %w", *input.ExpiresIn, err)
		}
		e := time.Now().UTC().Add(d)
		expiresAt = &e
	}

	readOnly := input.ReadOnly != nil && *input.ReadOnly

	var opts []authtoken.GenerateOption
	if input.TokenID != nil {
		opts = append(opts, authtoken.WithTokenID(*input.TokenID))
	}
	var capabilities []string
	if input.Capabilities != nil {
		if readOnly {
			return nil, fmt.Errorf("read_only cannot be combined with capabilities")
		}

		capabilities = *input.Capabilities

		if err := authtoken.ValidateCapabilities(capabilities); err != nil {
			return nil, err
		}

		opts = append(opts, authtoken.WithCapabilities(capabilities))
	}

	t, err := jwtManager.GenerateTenantToken(ctx, input.TenantID, input.Name, false, readOnly, expiresAt, opts...)
	if err != nil {
		return nil, fmt.Errorf("error generating token for tenant %s: %w", input.TenantID, err)
	}

	ciphertext, err := encryption.Encrypt([]byte(t.Token), t.TokenId.String())
	if err != nil {
		return nil, fmt.Errorf("error encrypting token: %w", err)
	}

	return &createShardTenantApiTokenOutput{
		EncryptedToken: base64.StdEncoding.EncodeToString(ciphertext),
		ID:             t.TokenId,
		Name:           input.Name,
		ExpiresAt:      t.ExpiresAt,
		Capabilities:   capabilities,
	}, nil
}
