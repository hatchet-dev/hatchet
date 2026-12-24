package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type IncomingWebhookRepository interface {
	CreateWebhook(ctx context.Context, tenantId uuid.UUID, params CreateWebhookOpts) (*sqlcv1.V1IncomingWebhook, error)
	ListWebhooks(ctx context.Context, tenantId uuid.UUID, params ListWebhooksOpts) ([]*sqlcv1.V1IncomingWebhook, error)
	DeleteWebhook(ctx context.Context, tenantId uuid.UUID, webhookId string) (*sqlcv1.V1IncomingWebhook, error)
	GetWebhook(ctx context.Context, tenantId uuid.UUID, webhookId string) (*sqlcv1.V1IncomingWebhook, error)
	CanCreate(ctx context.Context, tenantId uuid.UUID, webhookLimit int32) (bool, error)
	UpdateWebhook(ctx context.Context, tenantId uuid.UUID, webhookName string, opts UpdateWebhookOpts) (*sqlcv1.V1IncomingWebhook, error)

	// RegisterAllocatedResourceChangeCallback runs after a successful create or
	// delete of an incoming webhook. The callback receives the tenant id.
	RegisterAllocatedResourceChangeCallback(callback TenantScopedCallback[struct{}])
}

type incomingWebhookRepository struct {
	*sharedRepository

	allocatedChangeCallbacks []TenantScopedCallback[struct{}]
}

func newIncomingWebhookRepository(shared *sharedRepository) IncomingWebhookRepository {
	return &incomingWebhookRepository{
		sharedRepository: shared,
	}
}

func (r *incomingWebhookRepository) RegisterAllocatedResourceChangeCallback(callback TenantScopedCallback[struct{}]) {
	r.allocatedChangeCallbacks = append(r.allocatedChangeCallbacks, callback)
}

func (r *incomingWebhookRepository) notifyAllocatedResourceChange(tenantId uuid.UUID) {
	for _, cb := range r.allocatedChangeCallbacks {
		cb.Do(r.l, tenantId, struct{}{})
	}
}

// The data ids are bound to the encrypted credentials, so changing one makes existing credentials undecryptable.
const (
	WebhookBasicAuthPasswordDataId = "v1_webhook_basic_auth_password" // #nosec G101 -- not a credential
	WebhookAPIKeyDataId            = "v1_webhook_api_key"             // #nosec G101 -- not a credential
	WebhookHMACSigningSecretDataId = "v1_webhook_hmac_signing_secret" // #nosec G101 -- not a credential
)

type BasicAuthCredentials struct {
	Username          string `json:"username" validate:"required"`
	EncryptedPassword []byte `json:"password" validate:"required"`
}

type APIKeyAuthCredentials struct {
	HeaderName   string `json:"header_name" validate:"required"`
	EncryptedKey []byte `json:"key" validate:"required"`
}

type HMACAuthCredentials struct {
	Algorithm                     enums.V1IncomingWebhookHmacAlgorithm `json:"algorithm" validate:"required"`
	Encoding                      enums.V1IncomingWebhookHmacEncoding  `json:"encoding" validate:"required"`
	SignatureHeaderName           string                               `json:"signature_header_name" validate:"required"`
	EncryptedWebhookSigningSecret []byte                               `json:"webhook_signing_secret" validate:"required"`
}

type AuthConfig struct {
	Type       enums.V1IncomingWebhookAuthType `json:"type" validate:"required"`
	BasicAuth  *BasicAuthCredentials           `json:"basic_auth,omitempty"`
	APIKeyAuth *APIKeyAuthCredentials          `json:"api_key_auth,omitempty"`
	HMACAuth   *HMACAuthCredentials            `json:"hmac_auth,omitempty"`
}

func (ac *AuthConfig) Validate() error {
	authMethodsSet := 0

	if ac.BasicAuth != nil {
		authMethodsSet++
	}
	if ac.APIKeyAuth != nil {
		authMethodsSet++
	}
	if ac.HMACAuth != nil {
		authMethodsSet++
	}

	if authMethodsSet != 1 {
		return fmt.Errorf("exactly one auth method must be set, but %d were provided", authMethodsSet)
	}

	switch ac.Type {
	case enums.V1IncomingWebhookAuthTypeBASIC:
		if ac.BasicAuth == nil {
			return fmt.Errorf("basic auth credentials must be provided when type is BASIC")
		}
	case enums.V1IncomingWebhookAuthTypeAPIKEY:
		if ac.APIKeyAuth == nil {
			return fmt.Errorf("api key auth credentials must be provided when type is API_KEY")
		}
	case enums.V1IncomingWebhookAuthTypeHMAC:
		if ac.HMACAuth == nil {
			return fmt.Errorf("hmac auth credentials must be provided when type is HMAC")
		}
	default:
		return fmt.Errorf("unsupported auth type: %s", ac.Type)
	}

	return nil
}

type CreateWebhookOpts struct {
	Tenantid                     uuid.UUID                         `json:"tenantid"`
	Sourcename                   enums.V1IncomingWebhookSourceName `json:"sourcename"`
	Name                         string                            `json:"name" validate:"required"`
	Eventkeyexpression           string                            `json:"eventkeyexpression"`
	ScopeExpression              *string                           `json:"scope_expression,omitempty"`
	StaticPayload                []byte                            `json:"static_payload,omitempty"`
	ReturnEventAsResponsePayload bool                              `json:"return_event_as_response_payload"`
	AuthConfig                   AuthConfig                        `json:"auth_config,omitempty"`
}

func (r *incomingWebhookRepository) CreateWebhook(ctx context.Context, tenantId uuid.UUID, opts CreateWebhookOpts) (*sqlcv1.V1IncomingWebhook, error) {
	db := r.pool.ForTenant(tenantId)

	if err := r.v.Validate(opts); err != nil {
		return nil, err
	}

	if err := opts.AuthConfig.Validate(); err != nil {
		return nil, err
	}

	params := sqlcv1.CreateWebhookParams{
		Tenantid:                     tenantId,
		Sourcename:                   opts.Sourcename,
		Name:                         opts.Name,
		Eventkeyexpression:           opts.Eventkeyexpression,
		Returneventasresponsepayload: opts.ReturnEventAsResponsePayload,
		Authmethod:                   opts.AuthConfig.Type,
	}

	if opts.ScopeExpression != nil {
		params.ScopeExpression = pgtype.Text{
			String: *opts.ScopeExpression,
			Valid:  true,
		}
	}

	if opts.StaticPayload != nil {
		params.StaticPayload = opts.StaticPayload
	}

	switch opts.AuthConfig.Type {
	case enums.V1IncomingWebhookAuthTypeBASIC:
		params.AuthBasicUsername = pgtype.Text{
			String: opts.AuthConfig.BasicAuth.Username,
			Valid:  true,
		}
		params.Authbasicpassword = opts.AuthConfig.BasicAuth.EncryptedPassword
	case enums.V1IncomingWebhookAuthTypeAPIKEY:
		params.AuthApiKeyHeaderName = pgtype.Text{
			String: opts.AuthConfig.APIKeyAuth.HeaderName,
			Valid:  true,
		}

		params.Authapikeykey = opts.AuthConfig.APIKeyAuth.EncryptedKey
	case enums.V1IncomingWebhookAuthTypeHMAC:
		params.AuthHmacAlgorithm = &opts.AuthConfig.HMACAuth.Algorithm
		params.AuthHmacEncoding = &opts.AuthConfig.HMACAuth.Encoding
		params.AuthHmacSignatureHeaderName = pgtype.Text{
			String: opts.AuthConfig.HMACAuth.SignatureHeaderName,
			Valid:  true,
		}
		params.Authhmacwebhooksigningsecret = opts.AuthConfig.HMACAuth.EncryptedWebhookSigningSecret
	default:
		return nil, fmt.Errorf("unsupported auth type: %s", opts.AuthConfig.Type)
	}

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)
	if err != nil {
		return nil, err
	}
	defer rollback()

	created, err := r.queries.CreateWebhook(ctx, tx, params)
	if err != nil {
		return nil, err
	}

	if err := adjustAllocatedResourceCounts(ctx, r.queries, tx, tenantId, allocatedResourceCountDelta{Webhook: 1}); err != nil {
		return nil, err
	}

	if err := commit(ctx); err != nil {
		return nil, err
	}

	r.notifyAllocatedResourceChange(tenantId)
	return created, nil
}

type ListWebhooksOpts struct {
	WebhookNames       []string                            `json:"webhook_names"`
	WebhookSourceNames []enums.V1IncomingWebhookSourceName `json:"webhook_source_names"`
	Limit              *int64                              `json:"limit" validate:"omitnil,min=1"`
	Offset             *int64                              `json:"offset" validate:"omitnil,min=0"`
}

func (r *incomingWebhookRepository) ListWebhooks(ctx context.Context, tenantId uuid.UUID, opts ListWebhooksOpts) ([]*sqlcv1.V1IncomingWebhook, error) {
	db := r.pool.ForTenant(tenantId)

	if err := r.v.Validate(opts); err != nil {
		return nil, err
	}

	var limit pgtype.Int8
	var offset pgtype.Int8

	if opts.Limit != nil {
		limit = pgtype.Int8{
			Int64: *opts.Limit,
			Valid: true,
		}
	}

	if opts.Offset != nil {
		offset = pgtype.Int8{
			Int64: *opts.Offset,
			Valid: true,
		}
	}

	return r.queries.ListWebhooks(ctx, db, sqlcv1.ListWebhooksParams{
		Tenantid:      tenantId,
		Webhooknames:  opts.WebhookNames,
		Sourcenames:   opts.WebhookSourceNames,
		WebhookLimit:  limit,
		WebhookOffset: offset,
	})

}

func (r *incomingWebhookRepository) DeleteWebhook(ctx context.Context, tenantId uuid.UUID, name string) (*sqlcv1.V1IncomingWebhook, error) {
	db := r.pool.ForTenant(tenantId)

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)
	if err != nil {
		return nil, err
	}
	defer rollback()

	deleted, err := r.queries.DeleteWebhook(ctx, tx, sqlcv1.DeleteWebhookParams{
		Tenantid: tenantId,
		Name:     name,
	})
	if err != nil {
		return nil, err
	}

	if err := adjustAllocatedResourceCounts(ctx, r.queries, tx, tenantId, allocatedResourceCountDelta{Webhook: -1}); err != nil {
		return nil, err
	}

	if err := commit(ctx); err != nil {
		return nil, err
	}

	r.notifyAllocatedResourceChange(tenantId)
	return deleted, nil
}

func (r *incomingWebhookRepository) GetWebhook(ctx context.Context, tenantId uuid.UUID, name string) (*sqlcv1.V1IncomingWebhook, error) {
	db := r.pool.ForTenant(tenantId)

	return r.queries.GetWebhook(ctx, db, sqlcv1.GetWebhookParams{
		Tenantid: tenantId,
		Name:     name,
	})
}

func (r *incomingWebhookRepository) CanCreate(ctx context.Context, tenantId uuid.UUID, webhookLimit int32) (bool, error) {
	db := r.pool.ForTenant(tenantId)

	return r.queries.CanCreateWebhook(ctx, db, sqlcv1.CanCreateWebhookParams{
		Tenantid:     tenantId,
		Webhooklimit: webhookLimit,
	})
}

type UpdateWebhookOpts struct {
	EventKeyExpression           *string `json:"event_key_expression,omitempty"`
	ScopeExpression              *string `json:"scope_expression,omitempty"`
	StaticPayload                []byte  `json:"static_payload,omitempty"`
	ReturnEventAsResponsePayload *bool   `json:"return_event_as_response_payload,omitempty"`
}

func (r *incomingWebhookRepository) UpdateWebhook(ctx context.Context, tenantId uuid.UUID, webhookName string, opts UpdateWebhookOpts) (*sqlcv1.V1IncomingWebhook, error) {
	db := r.pool.ForTenant(tenantId)

	params := sqlcv1.UpdateWebhookExpressionParams{
		Tenantid:    tenantId,
		Webhookname: webhookName,
	}

	if opts.EventKeyExpression != nil {
		params.EventKeyExpression = pgtype.Text{
			String: *opts.EventKeyExpression,
			Valid:  true,
		}
	}

	if opts.ScopeExpression != nil {
		params.ScopeExpression = pgtype.Text{
			String: *opts.ScopeExpression,
			Valid:  true,
		}
	}

	if opts.StaticPayload != nil {
		params.StaticPayload = opts.StaticPayload
	}

	params.ReturnEventAsResponsePayload = opts.ReturnEventAsResponsePayload

	return r.queries.UpdateWebhookExpression(ctx, db, params)
}
