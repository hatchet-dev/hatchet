package webhooksv1

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"

	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (w *V1WebhooksService) V1OutboundWebhookList(ctx echo.Context, request gen.V1OutboundWebhookListRequestObject) (gen.V1OutboundWebhookListResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)

	webhooks, err := w.config.V1.OutboundWebhooks().ListOutboundWebhooks(ctx.Request().Context(), tenant.ID)

	if err != nil {
		return nil, fmt.Errorf("failed to list outbound webhooks: %w", err)
	}

	return gen.V1OutboundWebhookList200JSONResponse(transformers.ToV1OutboundWebhookList(webhooks)), nil
}

func (w *V1WebhooksService) V1OutboundWebhookCreate(ctx echo.Context, request gen.V1OutboundWebhookCreateRequestObject) (gen.V1OutboundWebhookCreateResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)

	opts, err := w.constructCreateOutboundOpts(*request.Body)

	if err != nil {
		var internal *webhookInternalError
		if errors.As(err, &internal) {
			return nil, err
		}

		return gen.V1OutboundWebhookCreate400JSONResponse(apierrors.NewAPIErrors(err.Error())), nil
	}

	if err := w.validateDestinationUrl(opts.DestinationUrl); err != nil {
		return gen.V1OutboundWebhookCreate400JSONResponse(apierrors.NewAPIErrors(err.Error())), nil
	}

	webhook, err := w.config.V1.OutboundWebhooks().CreateOutboundWebhook(ctx.Request().Context(), tenant.ID, opts)

	if err != nil {
		return nil, err
	}

	return gen.V1OutboundWebhookCreate200JSONResponse(transformers.ToV1OutboundWebhook(webhook)), nil
}

// validateDestinationUrl does not resolve the host, so private addresses are only blocked when sending.
func (w *V1WebhooksService) validateDestinationUrl(rawUrl string) error {
	if !w.config.Runtime.OutboundWebhookInsecureDestinations {
		if err := safeclient.ValidateEndpoint(rawUrl); err != nil {
			return fmt.Errorf("invalid destinationUrl: %w", err)
		}

		return nil
	}

	destination, err := url.Parse(rawUrl)

	if err != nil || destination.Host == "" || (destination.Scheme != "http" && destination.Scheme != "https") {
		return errors.New("destinationUrl must be a valid http or https URL")
	}

	return nil
}

func (w *V1WebhooksService) constructCreateOutboundOpts(request gen.V1CreateOutboundWebhookRequest) (v1.CreateOutboundWebhookOpts, error) {
	authType, err := extractAuthType(request)

	if err != nil {
		return v1.CreateOutboundWebhookOpts{}, err
	}

	body, err := request.MarshalJSON()

	if err != nil {
		return v1.CreateOutboundWebhookOpts{}, fmt.Errorf("failed to marshal outbound webhook: %w", err)
	}

	var base gen.V1CreateOutboundWebhookRequestBase

	if err := json.Unmarshal(body, &base); err != nil {
		return v1.CreateOutboundWebhookOpts{}, fmt.Errorf("failed to parse outbound webhook: %w", err)
	}

	authConfig, err := w.encryptOutboundAuth(authType, request)

	if err != nil {
		return v1.CreateOutboundWebhookOpts{}, err
	}

	return v1.CreateOutboundWebhookOpts{
		Name:           base.Name,
		Subscriptions:  base.Subscriptions,
		DestinationUrl: base.DestinationUrl,
		AuthConfig:     authConfig,
	}, nil
}

func (w *V1WebhooksService) encryptOutboundAuth(authType enums.V1IncomingWebhookAuthType, request gen.V1CreateOutboundWebhookRequest) (v1.AuthConfig, error) {
	switch authType {
	case enums.V1IncomingWebhookAuthTypeBASIC:
		basicAuth, err := request.AsV1CreateOutboundWebhookRequestBasicAuth()
		if err != nil {
			return v1.AuthConfig{}, fmt.Errorf("failed to parse basic auth: %w", err)
		}

		return w.encryptBasicAuth(basicAuth.Auth)
	case enums.V1IncomingWebhookAuthTypeAPIKEY:
		apiKeyAuth, err := request.AsV1CreateOutboundWebhookRequestAPIKey()
		if err != nil {
			return v1.AuthConfig{}, fmt.Errorf("failed to parse api key auth: %w", err)
		}

		return w.encryptAPIKeyAuth(apiKeyAuth.Auth)
	case enums.V1IncomingWebhookAuthTypeHMAC:
		hmacAuth, err := request.AsV1CreateOutboundWebhookRequestHMAC()
		if err != nil {
			return v1.AuthConfig{}, fmt.Errorf("failed to parse hmac auth: %w", err)
		}

		return w.encryptHMACAuth(hmacAuth.Auth)
	default:
		return v1.AuthConfig{}, fmt.Errorf("unsupported auth type: %s", authType)
	}
}

func (w *V1WebhooksService) V1OutboundWebhookDelete(ctx echo.Context, request gen.V1OutboundWebhookDeleteRequestObject) (gen.V1OutboundWebhookDeleteResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)

	webhook, err := w.config.V1.OutboundWebhooks().DeleteOutboundWebhook(ctx.Request().Context(), tenant.ID, request.OutboundWebhook)

	if errors.Is(err, pgx.ErrNoRows) {
		return gen.V1OutboundWebhookDelete404JSONResponse(apierrors.NewAPIErrors("outbound webhook not found")), nil
	}

	if err != nil {
		return nil, err
	}

	return gen.V1OutboundWebhookDelete200JSONResponse(transformers.ToV1OutboundWebhook(webhook)), nil
}
