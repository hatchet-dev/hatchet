package webhooksv1

import (
	"errors"
	"fmt"
	"net/url"

	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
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

	// TODO: apply the same SSRF policy as serverless endpoints (pkg/operator/safeclient) here and when sending
	destination, err := url.Parse(request.Body.DestinationUrl)

	if err != nil || destination.Host == "" || (destination.Scheme != "http" && destination.Scheme != "https") {
		return gen.V1OutboundWebhookCreate400JSONResponse(apierrors.NewAPIErrors("destinationUrl must be a valid http or https URL")), nil
	}

	webhook, err := w.config.V1.OutboundWebhooks().CreateOutboundWebhook(ctx.Request().Context(), tenant.ID, v1.CreateOutboundWebhookOpts{
		Name:           request.Body.Name,
		Subscriptions:  request.Body.Subscriptions,
		DestinationUrl: request.Body.DestinationUrl,
	})

	if err != nil {
		return nil, err
	}

	return gen.V1OutboundWebhookCreate200JSONResponse(transformers.ToV1OutboundWebhook(webhook)), nil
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
