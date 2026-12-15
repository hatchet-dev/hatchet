package sandboxv1

import (
	"errors"
	"fmt"

	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	transformers "github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (s *V1SandboxService) V1SandboxProviderUpdate(ctx echo.Context, request gen.V1SandboxProviderUpdateRequestObject) (gen.V1SandboxProviderUpdateResponseObject, error) {
	provider := ctx.Get("v1-sandbox-provider").(*sqlcv1.V1SandboxProvider)
	body := request.Body

	if apiErrors, err := s.config.Validator.ValidateAPI(body); err != nil {
		return nil, err
	} else if apiErrors != nil {
		return gen.V1SandboxProviderUpdate400JSONResponse(*apiErrors), nil
	}

	if err := validateConfig(provider.Kind, body.Config); err != nil {
		return gen.V1SandboxProviderUpdate400JSONResponse(apierrors.NewAPIErrors("config: " + err.Error())), nil
	}
	config, err := marshalObject(body.Config)
	if err != nil {
		return gen.V1SandboxProviderUpdate400JSONResponse(apierrors.NewAPIErrors("config " + err.Error())), nil
	}
	metadata, err := marshalObject(body.Labels)
	if err != nil {
		return gen.V1SandboxProviderUpdate400JSONResponse(apierrors.NewAPIErrors("labels " + err.Error())), nil
	}

	opts := repository.UpdateSandboxProviderOpts{
		Name:              body.Name,
		Config:            config,
		DefaultTemplate:   body.DefaultTemplate,
		MaxIdleTtlSeconds: body.MaxIdleTtlSeconds,
		Metadata:          metadata,
		Enabled:           body.Enabled,
	}

	if body.ApiKey != nil {
		encryptedKey, err := s.config.Encryption.EncryptString(*body.ApiKey, repository.SandboxApiKeyEncryptionDataID)
		if err != nil {
			return nil, fmt.Errorf("failed to encrypt api key: %w", err)
		}
		opts.ApiKeyEnc = &encryptedKey
	}

	updated, err := s.config.V1.Sandbox().UpdateProvider(ctx.Request().Context(), provider.TenantID, provider.ID, opts)
	if err != nil {
		if errors.Is(err, repository.ErrSandboxNotFound) {
			return gen.V1SandboxProviderUpdate404JSONResponse(apierrors.NewAPIErrors("sandbox provider not found")), nil
		}
		if msg, ok := badRequestMessage(err); ok {
			return gen.V1SandboxProviderUpdate400JSONResponse(apierrors.NewAPIErrors(msg)), nil
		}
		return nil, fmt.Errorf("failed to update sandbox provider: %w", err)
	}

	return gen.V1SandboxProviderUpdate200JSONResponse(transformers.ToV1SandboxProvider(updated)), nil
}
