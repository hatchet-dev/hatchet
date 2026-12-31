package features

import (
	"context"

	"github.com/cockroachdb/errors"
	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/client/rest"
)

type WebhookAuth interface {
	toCreateRequest(opts CreateWebhookOpts) (rest.V1CreateWebhookRequest, error)
}

type BasicAuth struct {
	Username string
	Password string
}

func (a BasicAuth) toCreateRequest(opts CreateWebhookOpts) (rest.V1CreateWebhookRequest, error) {
	var req rest.V1CreateWebhookRequest
	err := req.FromV1CreateWebhookRequestBasicAuth(rest.V1CreateWebhookRequestBasicAuth{
		Name:                         opts.Name,
		SourceName:                   opts.SourceName,
		EventKeyExpression:           opts.EventKeyExpression,
		ScopeExpression:              opts.ScopeExpression,
		StaticPayload:                opts.StaticPayload,
		ReturnEventAsResponsePayload: opts.ReturnEventAsResponsePayload,
		AuthType:                     rest.V1CreateWebhookRequestBasicAuthAuthType("BASIC"),
		Auth: rest.V1WebhookBasicAuth{
			Username: a.Username,
			Password: a.Password,
		},
	})
	return req, err
}

type APIKeyAuth struct {
	HeaderName string
	APIKey     string
}

func (a APIKeyAuth) toCreateRequest(opts CreateWebhookOpts) (rest.V1CreateWebhookRequest, error) {
	var req rest.V1CreateWebhookRequest
	err := req.FromV1CreateWebhookRequestAPIKey(rest.V1CreateWebhookRequestAPIKey{
		Name:                         opts.Name,
		SourceName:                   opts.SourceName,
		EventKeyExpression:           opts.EventKeyExpression,
		ScopeExpression:              opts.ScopeExpression,
		StaticPayload:                opts.StaticPayload,
		ReturnEventAsResponsePayload: opts.ReturnEventAsResponsePayload,
		AuthType:                     rest.V1CreateWebhookRequestAPIKeyAuthType("API_KEY"),
		Auth: rest.V1WebhookAPIKeyAuth{
			HeaderName: a.HeaderName,
			ApiKey:     a.APIKey,
		},
	})
	return req, err
}

type HMACAuth struct {
	SigningSecret       string
	SignatureHeaderName string
	Algorithm           rest.V1WebhookHMACAlgorithm
	Encoding            rest.V1WebhookHMACEncoding
}

func (a HMACAuth) toCreateRequest(opts CreateWebhookOpts) (rest.V1CreateWebhookRequest, error) {
	var req rest.V1CreateWebhookRequest
	err := req.FromV1CreateWebhookRequestHMAC(rest.V1CreateWebhookRequestHMAC{
		Name:                         opts.Name,
		SourceName:                   opts.SourceName,
		EventKeyExpression:           opts.EventKeyExpression,
		ScopeExpression:              opts.ScopeExpression,
		StaticPayload:                opts.StaticPayload,
		ReturnEventAsResponsePayload: opts.ReturnEventAsResponsePayload,
		AuthType:                     rest.V1CreateWebhookRequestHMACAuthType("HMAC"),
		Auth: rest.V1WebhookHMACAuth{
			SigningSecret:       a.SigningSecret,
			SignatureHeaderName: a.SignatureHeaderName,
			Algorithm:           a.Algorithm,
			Encoding:            a.Encoding,
		},
	})
	return req, err
}

// SvixAuth implements Svix's signature verification protocol for webhooks.
// Only the signing secret (whsec_...) is required; signature headers and
// algorithms are configured explicitly to match Svix's expectations.
type SvixAuth struct {
	SigningSecret string
}

func (a SvixAuth) toCreateRequest(opts CreateWebhookOpts) (rest.V1CreateWebhookRequest, error) {
	var req rest.V1CreateWebhookRequest
	err := req.FromV1CreateWebhookRequestHMAC(rest.V1CreateWebhookRequestHMAC{
		Name:                         opts.Name,
		SourceName:                   rest.SVIX,
		EventKeyExpression:           opts.EventKeyExpression,
		ScopeExpression:              opts.ScopeExpression,
		StaticPayload:                opts.StaticPayload,
		ReturnEventAsResponsePayload: opts.ReturnEventAsResponsePayload,
		AuthType:                     rest.V1CreateWebhookRequestHMACAuthType("HMAC"),
		Auth: rest.V1WebhookHMACAuth{
			SigningSecret:       a.SigningSecret,
			SignatureHeaderName: "svix-signature",
			Algorithm:           rest.SHA256,
			Encoding:            rest.BASE64,
		},
	})
	return req, err
}

type CreateWebhookOpts struct {
	Name                         string
	SourceName                   rest.V1WebhookSourceName
	EventKeyExpression           string
	ScopeExpression              *string
	StaticPayload                *map[string]interface{}
	ReturnEventAsResponsePayload *bool
	Auth                         WebhookAuth
}

type UpdateWebhookOpts struct {
	EventKeyExpression           *string
	ScopeExpression              *string
	StaticPayload                *map[string]interface{}
	ReturnEventAsResponsePayload *bool
}

// WebhooksClient provides methods for managing incoming and outbound webhooks.
//
// Incoming webhooks trigger workflows when an external system sends a request to Hatchet.
// Outbound webhooks send requests from Hatchet to a URL you choose when tasks change state,
// and are managed with the methods ending in Outbound.
type WebhooksClient struct {
	api      *rest.ClientWithResponses
	tenantId uuid.UUID
}

// NewWebhooksClient creates a new WebhooksClient
func NewWebhooksClient(
	api *rest.ClientWithResponses,
	tenantId string,
) *WebhooksClient {
	tenantIdUUID := uuid.MustParse(tenantId)

	return &WebhooksClient{
		api:      api,
		tenantId: tenantIdUUID,
	}
}

// List retrieves a collection of webhooks based on the provided parameters.
func (c *WebhooksClient) List(ctx context.Context, opts rest.V1WebhookListParams) (*rest.V1WebhookList, error) {
	resp, err := c.api.V1WebhookListWithResponse(
		ctx,
		c.tenantId,
		&opts,
	)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list webhooks")
	}

	if err := validateJSON200Response(resp.StatusCode(), resp.Body, resp.JSON200); err != nil {
		return nil, err
	}

	return resp.JSON200, nil
}

// Get retrieves a specific webhook by its name.
func (c *WebhooksClient) Get(ctx context.Context, webhookName string) (*rest.V1Webhook, error) {
	resp, err := c.api.V1WebhookGetWithResponse(
		ctx,
		c.tenantId,
		webhookName,
	)
	if err != nil {
		return nil, errors.Wrap(err, "failed to get webhook")
	}

	if err := validateJSON200Response(resp.StatusCode(), resp.Body, resp.JSON200); err != nil {
		return nil, err
	}

	return resp.JSON200, nil
}

// Create creates a new webhook configuration.
func (c *WebhooksClient) Create(ctx context.Context, opts CreateWebhookOpts) (*rest.V1Webhook, error) {
	if opts.Auth == nil {
		return nil, errors.New("auth is required")
	}

	req, err := opts.Auth.toCreateRequest(opts)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create webhook request")
	}

	resp, err := c.api.V1WebhookCreateWithResponse(
		ctx,
		c.tenantId,
		req,
	)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create webhook")
	}

	if err := validateJSON200Response(resp.StatusCode(), resp.Body, resp.JSON200); err != nil {
		return nil, err
	}

	return resp.JSON200, nil
}

// Update updates an existing webhook configuration.
func (c *WebhooksClient) Update(ctx context.Context, webhookName string, opts UpdateWebhookOpts) (*rest.V1Webhook, error) {
	resp, err := c.api.V1WebhookUpdateWithResponse(
		ctx,
		c.tenantId,
		webhookName,
		rest.V1UpdateWebhookRequest{
			EventKeyExpression:           opts.EventKeyExpression,
			ScopeExpression:              opts.ScopeExpression,
			StaticPayload:                opts.StaticPayload,
			ReturnEventAsResponsePayload: opts.ReturnEventAsResponsePayload,
		},
	)
	if err != nil {
		return nil, errors.Wrap(err, "failed to update webhook")
	}

	if err := validateJSON200Response(resp.StatusCode(), resp.Body, resp.JSON200); err != nil {
		return nil, err
	}

	return resp.JSON200, nil
}

// Delete removes a webhook configuration.
func (c *WebhooksClient) Delete(ctx context.Context, webhookName string) error {
	resp, err := c.api.V1WebhookDeleteWithResponse(
		ctx,
		c.tenantId,
		webhookName,
	)
	if err != nil {
		return errors.Wrap(err, "failed to delete webhook")
	}

	if err := validateStatusCodeResponse(resp.StatusCode(), resp.Body); err != nil {
		return err
	}

	return nil
}

// ListOutbound retrieves all outbound webhooks for the tenant.
func (c *WebhooksClient) ListOutbound(ctx context.Context) (*rest.V1OutboundWebhookList, error) {
	resp, err := c.api.V1OutboundWebhookListWithResponse(ctx, c.tenantId)
	if err != nil {
		return nil, errors.Wrap(err, "failed to list outbound webhooks")
	}

	if err := validateJSON200Response(resp.StatusCode(), resp.Body, resp.JSON200); err != nil {
		return nil, err
	}

	return resp.JSON200, nil
}

// CreateOutbound creates an outbound webhook, which sends a request to a URL when one of the
// subscribed events happens to a task in the workflow. If an outbound webhook with this name
// already exists, it is overwritten.
func (c *WebhooksClient) CreateOutbound(ctx context.Context, opts rest.V1CreateOutboundWebhookRequest) (*rest.V1OutboundWebhook, error) {
	resp, err := c.api.V1OutboundWebhookCreateWithResponse(ctx, c.tenantId, opts)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create outbound webhook")
	}

	if err := validateJSON200Response(resp.StatusCode(), resp.Body, resp.JSON200); err != nil {
		return nil, err
	}

	return resp.JSON200, nil
}

// DeleteOutbound removes an outbound webhook by its name.
func (c *WebhooksClient) DeleteOutbound(ctx context.Context, webhookName string) error {
	resp, err := c.api.V1OutboundWebhookDeleteWithResponse(ctx, c.tenantId, webhookName)
	if err != nil {
		return errors.Wrap(err, "failed to delete outbound webhook")
	}

	return validateStatusCodeResponse(resp.StatusCode(), resp.Body)
}
