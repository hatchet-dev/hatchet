package webhooksv1

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	"github.com/hatchet-dev/hatchet/pkg/analytics"
	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (w *V1WebhooksService) V1WebhookCreate(ctx echo.Context, request gen.V1WebhookCreateRequestObject) (gen.V1WebhookCreateResponseObject, error) {
	tenant := ctx.Get("tenant").(*sqlcv1.Tenant)

	canCreate, _, err := w.config.V1.TenantLimit().CanCreate(ctx.Request().Context(), enums.LimitResourceINCOMINGWEBHOOK, tenant.ID, 1)

	if err != nil {
		return nil, fmt.Errorf("failed to check if webhook can be created: %w", err)
	}

	if !canCreate {
		return gen.V1WebhookCreate400JSONResponse{
			Errors: []gen.APIError{
				{
					Description: "incoming webhook limit reached",
				},
			},
		}, nil
	}

	params, err := w.constructCreateOpts(tenant.ID, *request.Body)
	if err != nil {
		var internal *webhookInternalError
		if errors.As(err, &internal) {
			return nil, err
		}

		return gen.V1WebhookCreate400JSONResponse{
			Errors: []gen.APIError{
				{
					Description: err.Error(),
				},
			},
		}, nil
	}

	webhook, err := w.config.V1.IncomingWebhooks().CreateWebhook(
		ctx.Request().Context(),
		tenant.ID,
		params,
	)

	if err != nil {
		return nil, fmt.Errorf("failed to create webhook: %w", err)
	}

	w.config.Analytics.Enqueue(
		ctx.Request().Context(),
		analytics.Webhook, analytics.Create,
		webhook.Name,
		nil,
	)

	transformed := transformers.ToV1Webhook(webhook)

	return gen.V1WebhookCreate200JSONResponse(transformed), nil
}

func extractAuthType(request json.Marshaler) (enums.V1IncomingWebhookAuthType, error) {
	j, err := request.MarshalJSON()

	if err != nil {
		return "", fmt.Errorf("failed to get marshal request: %w", err)
	}

	parsedBody := make(map[string]interface{})
	if err := json.Unmarshal(j, &parsedBody); err != nil {
		return "", fmt.Errorf("failed to unmarshal request body: %w", err)
	}

	unparsedDiscriminator, ok := parsedBody["authType"]
	if !ok {
		return "", fmt.Errorf("authType field is missing in the request body")
	}

	discriminator := unparsedDiscriminator.(string)

	authType := enums.V1IncomingWebhookAuthType(discriminator)
	if authType == "" {
		return "", fmt.Errorf("invalid auth type: %s", unparsedDiscriminator)
	}

	return authType, nil
}

func (w *V1WebhooksService) constructCreateOpts(tenantId uuid.UUID, request gen.V1CreateWebhookRequest) (v1.CreateWebhookOpts, error) {
	params := v1.CreateWebhookOpts{
		Tenantid: tenantId,
	}

	discriminator, err := extractAuthType(request)

	if err != nil {
		return params, fmt.Errorf("failed to get discriminator: %w", err)
	}

	switch discriminator {
	case enums.V1IncomingWebhookAuthTypeBASIC:
		basicAuth, err := request.AsV1CreateWebhookRequestBasicAuth()
		if err != nil {
			return params, fmt.Errorf("failed to parse basic auth: %w", err)
		}

		params.AuthConfig, err = w.encryptBasicAuth(basicAuth.Auth)
		if err != nil {
			return params, err
		}

		params.Sourcename = basicAuth.SourceName
		params.Name = basicAuth.Name
		params.Eventkeyexpression = basicAuth.EventKeyExpression
		params.ScopeExpression = basicAuth.ScopeExpression
		params.ReturnEventAsResponsePayload = returnEventResponsePayloadOrDefault(basicAuth.ReturnEventAsResponsePayload)
		if basicAuth.StaticPayload != nil {
			payloadBytes, err := json.Marshal(basicAuth.StaticPayload)
			if err != nil {
				return params, fmt.Errorf("failed to marshal static payload: %w", err)
			}
			params.StaticPayload = payloadBytes
		}
	case enums.V1IncomingWebhookAuthTypeAPIKEY:
		apiKeyAuth, err := request.AsV1CreateWebhookRequestAPIKey()
		if err != nil {
			return params, fmt.Errorf("failed to parse api key auth: %w", err)
		}

		params.AuthConfig, err = w.encryptAPIKeyAuth(apiKeyAuth.Auth)
		if err != nil {
			return params, err
		}

		params.Sourcename = apiKeyAuth.SourceName
		params.Name = apiKeyAuth.Name
		params.Eventkeyexpression = apiKeyAuth.EventKeyExpression
		params.ScopeExpression = apiKeyAuth.ScopeExpression
		params.ReturnEventAsResponsePayload = returnEventResponsePayloadOrDefault(apiKeyAuth.ReturnEventAsResponsePayload)
		if apiKeyAuth.StaticPayload != nil {
			payloadBytes, err := json.Marshal(apiKeyAuth.StaticPayload)
			if err != nil {
				return params, fmt.Errorf("failed to marshal static payload: %w", err)
			}
			params.StaticPayload = payloadBytes
		}
	case enums.V1IncomingWebhookAuthTypeHMAC:
		hmacAuth, err := request.AsV1CreateWebhookRequestHMAC()
		if err != nil {
			return params, fmt.Errorf("failed to parse hmac auth: %w", err)
		}

		params.AuthConfig, err = w.encryptHMACAuth(hmacAuth.Auth)
		if err != nil {
			return params, err
		}

		params.Sourcename = hmacAuth.SourceName
		params.Name = hmacAuth.Name
		params.Eventkeyexpression = hmacAuth.EventKeyExpression
		params.ScopeExpression = hmacAuth.ScopeExpression
		params.ReturnEventAsResponsePayload = returnEventResponsePayloadOrDefault(hmacAuth.ReturnEventAsResponsePayload)
		if hmacAuth.StaticPayload != nil {
			payloadBytes, err := json.Marshal(hmacAuth.StaticPayload)
			if err != nil {
				return params, fmt.Errorf("failed to marshal static payload: %w", err)
			}
			params.StaticPayload = payloadBytes
		}
	default:
		return params, fmt.Errorf("unsupported auth type: %s", discriminator)
	}

	return params, nil
}

func (w *V1WebhooksService) encryptBasicAuth(auth gen.V1WebhookBasicAuth) (v1.AuthConfig, error) {
	encryptedPassword, err := w.config.Encryption.Encrypt([]byte(auth.Password), v1.WebhookBasicAuthPasswordDataId)

	if err != nil {
		return v1.AuthConfig{}, &webhookInternalError{err: fmt.Errorf("failed to encrypt basic auth password: %w", err)}
	}

	return v1.AuthConfig{
		Type: enums.V1IncomingWebhookAuthTypeBASIC,
		BasicAuth: &v1.BasicAuthCredentials{
			Username:          auth.Username,
			EncryptedPassword: encryptedPassword,
		},
	}, nil
}

func (w *V1WebhooksService) encryptAPIKeyAuth(auth gen.V1WebhookAPIKeyAuth) (v1.AuthConfig, error) {
	encryptedKey, err := w.config.Encryption.Encrypt([]byte(auth.ApiKey), v1.WebhookAPIKeyDataId)

	if err != nil {
		return v1.AuthConfig{}, &webhookInternalError{err: fmt.Errorf("failed to encrypt api key: %w", err)}
	}

	return v1.AuthConfig{
		Type: enums.V1IncomingWebhookAuthTypeAPIKEY,
		APIKeyAuth: &v1.APIKeyAuthCredentials{
			HeaderName:   auth.HeaderName,
			EncryptedKey: encryptedKey,
		},
	}, nil
}

func (w *V1WebhooksService) encryptHMACAuth(auth gen.V1WebhookHMACAuth) (v1.AuthConfig, error) {
	if err := encryption.CheckHMACAlgorithm(auth.Algorithm); err != nil {
		return v1.AuthConfig{}, err
	}

	if err := encryption.CheckHMACKey([]byte(auth.SigningSecret)); err != nil {
		return v1.AuthConfig{}, err
	}

	encryptedSigningSecret, err := w.config.Encryption.Encrypt([]byte(auth.SigningSecret), v1.WebhookHMACSigningSecretDataId)

	if err != nil {
		return v1.AuthConfig{}, &webhookInternalError{err: fmt.Errorf("failed to encrypt signing secret: %w", err)}
	}

	return v1.AuthConfig{
		Type: enums.V1IncomingWebhookAuthTypeHMAC,
		HMACAuth: &v1.HMACAuthCredentials{
			Algorithm:                     auth.Algorithm,
			Encoding:                      auth.Encoding,
			SignatureHeaderName:           auth.SignatureHeaderName,
			EncryptedWebhookSigningSecret: encryptedSigningSecret,
		},
	}, nil
}

// webhookInternalError is an encryption failure. Its text names key material handling, so the
// handler returns it for the server error handler to replace.
type webhookInternalError struct {
	err error
}

func (e *webhookInternalError) Error() string {
	return e.err.Error()
}

func (e *webhookInternalError) Unwrap() error {
	return e.err
}

func returnEventResponsePayloadOrDefault(requestReturnEventAsResponsePayload *bool) bool {
	if requestReturnEventAsResponsePayload == nil {
		return true
	}

	return *requestReturnEventAsResponsePayload
}
