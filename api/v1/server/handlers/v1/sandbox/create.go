package sandboxv1

import (
	"fmt"

	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (s *V1SandboxService) V1SandboxProviderCreate(ctx echo.Context, request gen.V1SandboxProviderCreateRequestObject) (gen.V1SandboxProviderCreateResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)
	body := request.Body

	if apiErrors, err := s.config.Validator.ValidateAPI(body); err != nil {
		return nil, err
	} else if apiErrors != nil {
		return gen.V1SandboxProviderCreate400JSONResponse(*apiErrors), nil
	}

	repo := s.config.V1.Sandbox()

	entitled, err := repo.HasEntitlement(ctx.Request().Context(), tenant.ID)
	if err != nil {
		return nil, fmt.Errorf("failed to check the sandbox entitlement: %w", err)
	}
	if !entitled {
		return gen.V1SandboxProviderCreate403JSONResponse(apierrors.NewAPIErrors(notEntitledMessage)), nil
	}

	if body.Config == nil {
		body.Config = &map[string]interface{}{}
	}
	if err := validateConfig(body.Kind, body.Config); err != nil {
		return gen.V1SandboxProviderCreate400JSONResponse(apierrors.NewAPIErrors("config: " + err.Error())), nil
	}
	config, err := marshalObject(body.Config)
	if err != nil {
		return gen.V1SandboxProviderCreate400JSONResponse(apierrors.NewAPIErrors("config " + err.Error())), nil
	}
	metadata, err := marshalObject(body.Labels)
	if err != nil {
		return gen.V1SandboxProviderCreate400JSONResponse(apierrors.NewAPIErrors("labels " + err.Error())), nil
	}

	encryptedKey, err := s.config.Encryption.EncryptString(body.ApiKey, repository.SandboxApiKeyEncryptionDataID)
	if err != nil {
		return nil, fmt.Errorf("failed to encrypt api key: %w", err)
	}

	provider, err := repo.CreateProvider(ctx.Request().Context(), tenant.ID, repository.CreateSandboxProviderOpts{
		Name:              body.Name,
		Kind:              body.Kind,
		ApiKeyEnc:         encryptedKey,
		Config:            config,
		DefaultTemplate:   body.DefaultTemplate,
		MaxIdleTtlSeconds: body.MaxIdleTtlSeconds,
		Metadata:          metadata,
		Enabled:           body.Enabled,
	})
	if err != nil {
		if msg, ok := badRequestMessage(err); ok {
			return gen.V1SandboxProviderCreate400JSONResponse(apierrors.NewAPIErrors(msg)), nil
		}
		return nil, fmt.Errorf("failed to create sandbox provider: %w", err)
	}

	s.config.Analytics.Enqueue(
		ctx.Request().Context(),
		analytics.SandboxProvider, analytics.Create,
		provider.ID.String(),
		analytics.Props("kind", string(provider.Kind)),
	)

	return gen.V1SandboxProviderCreate200JSONResponse(transformers.ToV1SandboxProvider(provider)), nil
}
