package webhooksv1

import (
	"errors"
	"fmt"
	"net/url"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/operator/safeclient"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// minOutboundSigningSecretLength matches the minLength of signingSecret in the OpenAPI spec, which no middleware enforces.
const minOutboundSigningSecretLength = 32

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

	if err := w.validateDestinationUrl(request.Body.DestinationUrl); err != nil {
		return gen.V1OutboundWebhookCreate400JSONResponse(apierrors.NewAPIErrors(err.Error())), nil
	}

	if len(request.Body.SigningSecret) < minOutboundSigningSecretLength {
		return gen.V1OutboundWebhookCreate400JSONResponse(apierrors.NewAPIErrors(fmt.Sprintf("signingSecret must be at least %d characters", minOutboundSigningSecretLength))), nil
	}

	workflow, err := w.config.V1.Workflows().GetWorkflowById(ctx.Request().Context(), request.Body.WorkflowId)

	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("failed to get workflow: %w", err)
	}

	// a webhook on the workflow that sends webhooks would trigger itself in a loop
	if err != nil || workflow.Workflow.TenantId != tenant.ID || workflow.Workflow.Name == v1.OutboundWebhookWorkflowName {
		return gen.V1OutboundWebhookCreate400JSONResponse(apierrors.NewAPIErrors("workflow not found")), nil
	}

	existingWebhooks, err := w.config.V1.OutboundWebhooks().ListOutboundWebhooks(ctx.Request().Context(), tenant.ID)

	if err != nil {
		return nil, fmt.Errorf("failed to list outbound webhooks: %w", err)
	}

	isOverwrite := slices.ContainsFunc(existingWebhooks, func(existing *sqlcv1.V1OutboundWebhook) bool {
		return existing.Name == request.Body.Name
	})

	if !isOverwrite {
		canCreate, _, err := w.config.V1.TenantLimit().CanCreate(ctx.Request().Context(), enums.LimitResourceOUTBOUNDWEBHOOK, tenant.ID, 1)

		if err != nil {
			return nil, fmt.Errorf("failed to check if outbound webhook can be created: %w", err)
		}

		if !canCreate {
			return gen.V1OutboundWebhookCreate400JSONResponse(apierrors.NewAPIErrors("outbound webhook limit reached")), nil
		}
	}

	encryptedSigningSecret, err := w.config.Encryption.Encrypt([]byte(request.Body.SigningSecret), v1.OutboundWebhookSigningSecretDataId)

	if err != nil {
		return nil, fmt.Errorf("failed to encrypt signing secret: %w", err)
	}

	webhook, err := w.config.V1.OutboundWebhooks().CreateOutboundWebhook(ctx.Request().Context(), tenant.ID, v1.CreateOutboundWebhookOpts{
		Name:                   request.Body.Name,
		WorkflowId:             request.Body.WorkflowId,
		Subscriptions:          request.Body.Subscriptions,
		DestinationUrl:         request.Body.DestinationUrl,
		EncryptedSigningSecret: encryptedSigningSecret,
	})

	if err != nil {
		return nil, err
	}

	w.config.Analytics.Enqueue(
		ctx.Request().Context(),
		analytics.OutboundWebhook, analytics.Create,
		webhook.Name,
		nil,
	)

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

func (w *V1WebhooksService) V1OutboundWebhookDelete(ctx echo.Context, request gen.V1OutboundWebhookDeleteRequestObject) (gen.V1OutboundWebhookDeleteResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)

	webhook, err := w.config.V1.OutboundWebhooks().DeleteOutboundWebhook(ctx.Request().Context(), tenant.ID, request.OutboundWebhook)

	if errors.Is(err, pgx.ErrNoRows) {
		return gen.V1OutboundWebhookDelete404JSONResponse(apierrors.NewAPIErrors("outbound webhook not found")), nil
	}

	if err != nil {
		return nil, err
	}

	w.config.Analytics.Enqueue(
		ctx.Request().Context(),
		analytics.OutboundWebhook, analytics.Delete,
		webhook.Name,
		nil,
	)

	return gen.V1OutboundWebhookDelete200JSONResponse(transformers.ToV1OutboundWebhook(webhook)), nil
}
