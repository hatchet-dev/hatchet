package webhooksv1

import (
	"crypto/fips140"
	"crypto/hmac"
	"crypto/md5"  // #nosec G501 -- only used as an HMAC primitive to support third-party webhook providers that mandate HMAC-MD5; HMAC remains sound even with MD5
	"crypto/sha1" // #nosec G505 -- only used as an HMAC primitive to support third-party webhook providers that mandate HMAC-SHA1; HMAC remains sound even with SHA1
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/authz"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers/v1"
	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/pkg/encryption"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (w *V1WebhooksService) V1WebhookReceive(ctx echo.Context, request gen.V1WebhookReceiveRequestObject) (gen.V1WebhookReceiveResponseObject, error) {
	tenantId := request.Tenant
	webhookName := request.V1Webhook

	w.config.Logger.Debug().Str("webhook", webhookName).Str("tenant", tenantId.String()).Str("method", ctx.Request().Method).Str("content_type", ctx.Request().Header.Get("Content-Type")).Msg("received webhook request")

	tenant, err := w.config.V1.Tenant().GetTenantByID(ctx.Request().Context(), tenantId)

	if err != nil || tenant == nil {
		return gen.V1WebhookReceive400JSONResponse{
			Errors: []gen.APIError{
				{
					Description: "tenant not found",
				},
			},
		}, nil
	}

	webhook, err := w.config.V1.IncomingWebhooks().GetWebhook(ctx.Request().Context(), tenantId, webhookName)

	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, fmt.Errorf("failed to look up webhook")
	}

	if webhook == nil || errors.Is(err, pgx.ErrNoRows) {
		return gen.V1WebhookReceive400JSONResponse{
			Errors: []gen.APIError{
				{
					Description: fmt.Sprintf("webhook %s not found for tenant %s", webhookName, tenantId),
				},
			},
		}, nil
	}

	if webhook.TenantID != tenantId {
		return gen.V1WebhookReceive403JSONResponse{
			Errors: []gen.APIError{
				{
					Description: fmt.Sprintf("webhook %s does not belong to tenant %s", webhookName, tenantId),
				},
			},
		}, nil
	}

	rawBody, err := io.ReadAll(ctx.Request().Body)

	if err != nil {
		return nil, fmt.Errorf("failed to read request body: %w", err)
	}

	isChallenge, challengeResponse, err := w.performChallenge(rawBody, *webhook, *ctx.Request())

	if err != nil {
		return nil, fmt.Errorf("failed to perform challenge: %w", err)
	}

	if isChallenge {
		res, err := transformers.ToV1WebhookResponse(nil, challengeResponse, nil, transformers.WithPayloads(authz.CanViewPayloads(ctx)))
		if err != nil {
			return nil, fmt.Errorf("failed to transform response: %w", err)
		}

		return gen.V1WebhookReceive200JSONResponse(*res), nil
	}

	ok, validationError := w.validateWebhook(rawBody, *webhook, *ctx.Request())

	if !ok {
		err := w.config.Ingestor.IngestWebhookValidationFailure(
			ctx.Request().Context(),
			tenant,
			webhook.Name,
			validationError.ErrorText,
		)

		if err != nil {
			return nil, fmt.Errorf("failed to ingest webhook validation failure: %w", err)
		}

		return validationError.ToResponse()
	}

	payloadMap := make(map[string]interface{})

	if rawBody != nil {
		contentType := ctx.Request().Header.Get("Content-Type")

		if strings.Contains(contentType, "application/x-www-form-urlencoded") {
			formData, err := url.ParseQuery(string(rawBody))
			if err != nil {
				errorMsg := "Failed to parse form data"
				w.config.Logger.Info().Err(err).Str("webhook", webhookName).Str("tenant", tenantId.String()).Msg(errorMsg)
				return gen.V1WebhookReceive400JSONResponse{
					Errors: []gen.APIError{
						{
							Description: errorMsg,
						},
					},
				}, nil
			}

			/* Slack interactive payloads use a 'payload' parameter containing JSON
			 * See: https://docs.slack.dev/interactivity/handling-user-interaction/#payloads
			 * Slack slash commands send form fields directly without a 'payload' parameter
			 * See: https://api.slack.com/interactivity/slash-commands
			 * For GENERIC webhooks, we convert all form fields directly to the payload map
			 */
			switch webhook.SourceName {
			case enums.V1IncomingWebhookSourceNameSLACK:
				payloadValue := formData.Get("payload")
				if payloadValue != "" {
					/* Interactive components: parse the payload parameter as JSON */
					/* url.ParseQuery automatically URL-decodes the payload parameter value */
					err := json.Unmarshal([]byte(payloadValue), &payloadMap)
					if err != nil {
						errorMsg := "Failed to unmarshal payload parameter as JSON"
						w.config.Logger.Info().Err(err).Str("webhook", webhookName).Str("tenant", tenantId.String()).Int("payload_length", len(payloadValue)).Msg(errorMsg)
						return gen.V1WebhookReceive400JSONResponse{
							Errors: []gen.APIError{
								{
									Description: errorMsg,
								},
							},
						}, nil
					}
				} else {
					/* Slash commands: convert all form fields directly to the payload map */
					for key, values := range formData {
						if len(values) > 0 {
							payloadMap[key] = values[0]
						}
					}
				}
			case enums.V1IncomingWebhookSourceNameGENERIC:
				/* For GENERIC webhooks, convert all form fields to the payload map */
				for key, values := range formData {
					if len(values) > 0 {
						payloadMap[key] = values[0]
					}
				}
			case enums.V1IncomingWebhookSourceNameGITHUB,
				enums.V1IncomingWebhookSourceNameSTRIPE,
				enums.V1IncomingWebhookSourceNameLINEAR,
				enums.V1IncomingWebhookSourceNameSVIX:
				/* For other webhook sources, form-encoded data is unexpected - return error */
				return gen.V1WebhookReceive400JSONResponse{
					Errors: []gen.APIError{
						{
							Description: fmt.Sprintf("form-encoded requests are not supported for webhook source: %s", webhook.SourceName),
						},
					},
				}, nil
			}
		} else {
			var parsedBody interface{}
			err := json.Unmarshal(rawBody, &parsedBody)
			if err != nil {
				errorMsg := "Failed to unmarshal request body as JSON"
				w.config.Logger.Info().Err(err).Str("webhook", webhookName).Str("tenant", tenantId.String()).Str("content_type", contentType).Int("body_length", len(rawBody)).Msg(errorMsg)
				return gen.V1WebhookReceive400JSONResponse{
					Errors: []gen.APIError{
						{
							Description: "failed to unmarshal request body",
						},
					},
				}, nil
			}

			switch body := parsedBody.(type) {
			case map[string]interface{}:
				payloadMap = body
			case []interface{}:
				payloadMap["items"] = body
			default:
				payloadMap["value"] = body
			}
		}

		// This could cause unexpected behavior if the payload contains a key named "tenant" or "v1-webhook"
		delete(payloadMap, "tenant")
		delete(payloadMap, "v1-webhook")
	}

	headerMap := make(map[string]string)

	if len(webhook.StaticPayload) > 0 {
		var staticPayloadMap map[string]interface{}
		if unmarshalErr := json.Unmarshal(webhook.StaticPayload, &staticPayloadMap); unmarshalErr != nil {
			w.config.Logger.Error().Err(unmarshalErr).Str("webhook", webhookName).Str("tenant", tenantId.String()).Msg("Failed to unmarshal static payload")
			return gen.V1WebhookReceive400JSONResponse{
				Errors: []gen.APIError{
					{
						Description: "failed to unmarshal static payload",
					},
				},
			}, nil
		}
		// static payload takes precedence over payload map when there is a collision
		for key, value := range staticPayloadMap {
			payloadMap[key] = value
		}
	}

	for k, v := range ctx.Request().Header {
		if len(v) > 0 {
			headerMap[strings.ToLower(k)] = v[0]
		}
	}

	eventKey, err := w.celParser.EvaluateIncomingWebhookExpression(webhook.EventKeyExpression, cel.NewInput(
		cel.WithInput(payloadMap),
		cel.WithHeaders(headerMap),
	),
	)

	if err != nil {
		var errorMsg string
		errStr := err.Error()
		switch {
		case strings.Contains(errStr, "did not evaluate to a string"):
			errorMsg = "Event key expression must evaluate to a string"
		case eventKey == "":
			errorMsg = "Event key evaluated to an empty string"
		default:
			errorMsg = "Failed to evaluate event key expression"
		}

		w.config.Logger.Warn().Err(err).Str("webhook", webhookName).Str("tenant", tenantId.String()).Str("event_key_expression", webhook.EventKeyExpression).Msg(errorMsg)

		ingestionErr := w.config.Ingestor.IngestCELEvaluationFailure(
			ctx.Request().Context(),
			tenant.ID,
			err.Error(),
			sqlcv1.V1CelEvaluationFailureSourceWEBHOOK,
		)

		if ingestionErr != nil {
			return nil, fmt.Errorf("failed to ingest webhook validation failure: %w", ingestionErr)
		}

		return gen.V1WebhookReceive400JSONResponse{
			Errors: []gen.APIError{
				{
					Description: errorMsg,
				},
			},
		}, nil
	}

	var scope *string
	if webhook.ScopeExpression.Valid && webhook.ScopeExpression.String != "" {
		scopeValue, scopeErr := w.celParser.EvaluateIncomingWebhookExpression(webhook.ScopeExpression.String, cel.NewInput(
			cel.WithInput(payloadMap),
			cel.WithHeaders(headerMap),
		))

		if scopeErr != nil {
			w.config.Logger.Warn().Err(scopeErr).Str("webhook", webhookName).Str("tenant", tenantId.String()).Str("scope_expression", webhook.ScopeExpression.String).Msg("Failed to evaluate scope expression")

			ingestionErr := w.config.Ingestor.IngestCELEvaluationFailure(
				ctx.Request().Context(),
				tenant.ID,
				scopeErr.Error(),
				sqlcv1.V1CelEvaluationFailureSourceWEBHOOK,
			)

			if ingestionErr != nil {
				return nil, fmt.Errorf("failed to ingest CEL evaluation failure: %w", ingestionErr)
			}

			return gen.V1WebhookReceive400JSONResponse{
				Errors: []gen.APIError{
					{
						Description: "Failed to evaluate scope expression",
					},
				},
			}, nil
		}

		scope = &scopeValue
	}

	payload, err := json.Marshal(payloadMap)
	if err != nil {
		return gen.V1WebhookReceive400JSONResponse{
			Errors: []gen.APIError{
				{
					Description: "Failed to marshal request body",
				},
			},
		}, nil
	}

	if err := repository.ValidateJSONB(payload, "payload"); err != nil {
		return gen.V1WebhookReceive400JSONResponse{
			Errors: []gen.APIError{
				{
					Description: err.Error(),
				},
			},
		}, nil
	}

	ev, err := w.config.Ingestor.IngestEvent(
		ctx.Request().Context(),
		tenant,
		eventKey,
		payload,
		nil,
		nil,
		scope,
		&webhook.Name,
	)

	if err != nil {
		if errors.Is(err, repository.ErrResourceExhausted) {
			return gen.V1WebhookReceive429JSONResponse{
				Errors: []gen.APIError{
					{
						Description: "resource limit exceeded: task run or event limit reached for tenant",
					},
				},
			}, nil
		}

		w.config.Logger.Err(err).Str("webhook", webhookName).Str("tenant", tenantId.String()).Msg("failed to ingest event on webhook receive")

		return nil, fmt.Errorf("failed to ingest event")
	}

	if !webhook.ReturnEventAsResponsePayload {
		return gen.V1WebhookReceive204Response{}, nil
	}

	res, err := transformers.ToV1WebhookResponse(repository.StringPtr("ok"), nil, ev, transformers.WithPayloads(authz.CanViewPayloads(ctx)))

	if err != nil {
		return nil, fmt.Errorf("failed to transform response: %w", err)
	}

	return gen.V1WebhookReceive200JSONResponse(*res), nil
}

func checkHMACAlgorithm(algorithm enums.V1IncomingWebhookHmacAlgorithm) error {
	switch algorithm {
	case enums.V1IncomingWebhookHmacAlgorithmMD5, enums.V1IncomingWebhookHmacAlgorithmSHA1:
		if fips140.Enabled() {
			return fmt.Errorf("HMAC algorithm %s is not permitted in FIPS mode; use SHA256 or SHA512", algorithm)
		}
	case enums.V1IncomingWebhookHmacAlgorithmSHA256, enums.V1IncomingWebhookHmacAlgorithmSHA512:
	}

	return nil
}

func computeHMACSignature(payload []byte, secret []byte, algorithm enums.V1IncomingWebhookHmacAlgorithm, encoding enums.V1IncomingWebhookHmacEncoding) (string, error) {
	if err := checkHMACAlgorithm(algorithm); err != nil {
		return "", err
	}

	var hashFunc func() hash.Hash
	switch algorithm {
	case enums.V1IncomingWebhookHmacAlgorithmSHA1:
		hashFunc = sha1.New
	case enums.V1IncomingWebhookHmacAlgorithmSHA256:
		hashFunc = sha256.New
	case enums.V1IncomingWebhookHmacAlgorithmSHA512:
		hashFunc = sha512.New
	case enums.V1IncomingWebhookHmacAlgorithmMD5:
		hashFunc = md5.New
	default:
		return "", fmt.Errorf("unsupported HMAC algorithm: %s", algorithm)
	}

	h, err := encryption.NewHMAC(hashFunc, secret)

	if err != nil {
		return "", err
	}

	h.Write(payload)
	signature := h.Sum(nil)

	switch encoding {
	case enums.V1IncomingWebhookHmacEncodingHEX:
		return hex.EncodeToString(signature), nil
	case enums.V1IncomingWebhookHmacEncodingBASE64:
		return base64.StdEncoding.EncodeToString(signature), nil
	case enums.V1IncomingWebhookHmacEncodingBASE64URL:
		return base64.URLEncoding.EncodeToString(signature), nil
	default:
		return "", fmt.Errorf("unsupported HMAC encoding: %s", encoding)
	}
}

type ValidationError struct {
	Code      int
	ErrorText string
}

func (vr ValidationError) ToResponse() (gen.V1WebhookReceiveResponseObject, error) {
	switch vr.Code {
	case http.StatusBadRequest:
		return gen.V1WebhookReceive400JSONResponse{
			Errors: []gen.APIError{
				{
					Description: vr.ErrorText,
				},
			},
		}, nil
	case http.StatusForbidden:
		return gen.V1WebhookReceive403JSONResponse{
			Errors: []gen.APIError{
				{
					Description: vr.ErrorText,
				},
			},
		}, nil
	case http.StatusInternalServerError:
		return nil, errors.New(vr.ErrorText)
	default:
		return nil, fmt.Errorf("no validation error set")
	}
}

type IsValid bool
type IsChallenge bool

func (w *V1WebhooksService) performChallenge(webhookPayload []byte, webhook sqlcv1.V1IncomingWebhook, request http.Request) (IsChallenge, *string, error) {
	switch webhook.SourceName {
	case enums.V1IncomingWebhookSourceNameSLACK:
		/* Slack Events API URL verification challenges come as application/json with direct JSON payload
		 * Interactive components are form-encoded but are NOT challenges - they're regular events
		 * See: https://docs.slack.dev/apis/events-api/using-http-request-urls/#challenge
		 */
		payload := make(map[string]interface{})
		err := json.Unmarshal(webhookPayload, &payload)
		if err != nil {
			/* If we can't parse JSON, it's likely not a challenge - let normal processing handle it */
			return false, nil, nil
		}

		if challenge, ok := payload["challenge"].(string); ok && challenge != "" {
			return true, repository.StringPtr(challenge), nil
		}

		return false, nil, nil
	case enums.V1IncomingWebhookSourceNameGENERIC,
		enums.V1IncomingWebhookSourceNameGITHUB,
		enums.V1IncomingWebhookSourceNameSTRIPE,
		enums.V1IncomingWebhookSourceNameLINEAR,
		enums.V1IncomingWebhookSourceNameSVIX:
		return false, nil, nil
	default:
		return false, nil, nil
	}
}

// internalValidationError logs err and returns a response whose text does not include it.
// A 500 validation error is stored as a validation failure and then returned for the server
// error handler to replace.
func (w *V1WebhooksService) internalValidationError(err error, message string) *ValidationError {
	w.config.Logger.Error().Err(err).Msg(message)

	return &ValidationError{
		Code:      http.StatusInternalServerError,
		ErrorText: message,
	}
}

func (w *V1WebhooksService) validateWebhook(webhookPayload []byte, webhook sqlcv1.V1IncomingWebhook, request http.Request) (
	IsValid,
	*ValidationError,
) {
	switch webhook.SourceName {
	case enums.V1IncomingWebhookSourceNameSLACK, enums.V1IncomingWebhookSourceNameSTRIPE:
		// these sources are selected by source name, not auth method, and create does not force HMAC on them
		if webhook.AuthMethod != enums.V1IncomingWebhookAuthTypeHMAC || webhook.AuthHmacAlgorithm == nil || webhook.AuthHmacEncoding == nil {
			return false, w.internalValidationError(
				fmt.Errorf("webhook %s has source %s but is not configured for HMAC auth", webhook.Name, webhook.SourceName),
				fmt.Sprintf("%s webhooks require HMAC auth", webhook.SourceName),
			)
		}

		if webhook.SourceName == enums.V1IncomingWebhookSourceNameSLACK {
			return w.validateSlackWebhook(webhookPayload, webhook, request)
		}
		return w.validateStripeWebhook(webhookPayload, webhook, request)
	case enums.V1IncomingWebhookSourceNameSVIX:
		return w.validateSvixWebhook(webhookPayload, webhook, request)
	case enums.V1IncomingWebhookSourceNameGITHUB:
		fallthrough
	case enums.V1IncomingWebhookSourceNameLINEAR:
		fallthrough
	case enums.V1IncomingWebhookSourceNameGENERIC:
		switch webhook.AuthMethod {
		case enums.V1IncomingWebhookAuthTypeBASIC:
			username, password, ok := request.BasicAuth()

			if !ok {
				return false, &ValidationError{
					Code:      http.StatusForbidden,
					ErrorText: "missing or invalid authorization header",
				}
			}

			decryptedPassword, err := w.config.Encryption.Decrypt(webhook.AuthBasicPassword, "v1_webhook_basic_auth_password")

			if err != nil {
				return false, w.internalValidationError(err, "failed to decrypt webhook credentials")
			}

			usernameMatch := hmac.Equal([]byte(username), []byte(webhook.AuthBasicUsername.String))
			passwordMatch := hmac.Equal([]byte(password), decryptedPassword)

			if !usernameMatch || !passwordMatch {
				return false, &ValidationError{
					Code:      http.StatusForbidden,
					ErrorText: "invalid basic auth credentials",
				}
			}
		case enums.V1IncomingWebhookAuthTypeAPIKEY:
			apiKey := request.Header.Get(webhook.AuthApiKeyHeaderName.String)

			if apiKey == "" {
				return false, &ValidationError{
					Code:      http.StatusForbidden,
					ErrorText: fmt.Sprintf("missing or invalid api key header: %s", webhook.AuthApiKeyHeaderName.String),
				}
			}

			decryptedApiKey, err := w.config.Encryption.Decrypt(webhook.AuthApiKeyKey, "v1_webhook_api_key")

			if err != nil {
				return false, w.internalValidationError(err, "failed to decrypt webhook credentials")
			}

			if !hmac.Equal([]byte(apiKey), decryptedApiKey) {
				return false, &ValidationError{
					Code:      http.StatusForbidden,
					ErrorText: fmt.Sprintf("invalid api key: %s", webhook.AuthApiKeyHeaderName.String),
				}
			}
		case enums.V1IncomingWebhookAuthTypeHMAC:
			signature := request.Header.Get(webhook.AuthHmacSignatureHeaderName.String)

			if signature == "" {
				return false, &ValidationError{
					Code:      http.StatusForbidden,
					ErrorText: fmt.Sprintf("missing or invalid signature header: %s", webhook.AuthHmacSignatureHeaderName.String),
				}
			}

			decryptedSigningSecret, err := w.config.Encryption.Decrypt(webhook.AuthHmacWebhookSigningSecret, "v1_webhook_hmac_signing_secret")

			if err != nil {
				return false, w.internalValidationError(err, "failed to decrypt webhook credentials")
			}

			expectedSignature, err := computeHMACSignature(webhookPayload, decryptedSigningSecret, *webhook.AuthHmacAlgorithm, *webhook.AuthHmacEncoding)

			if err != nil {
				return false, w.internalValidationError(err, "failed to compute HMAC signature")
			}

			if !signaturesMatch(signature, expectedSignature) {
				return false, &ValidationError{
					Code:      http.StatusForbidden,
					ErrorText: "invalid HMAC signature",
				}
			}
		default:
			return false, &ValidationError{
				Code:      http.StatusBadRequest,
				ErrorText: fmt.Sprintf("unsupported auth type: %s", webhook.AuthMethod),
			}
		}
	default:
		return false, &ValidationError{
			Code:      http.StatusBadRequest,
			ErrorText: fmt.Sprintf("unsupported source name: %+v", webhook.SourceName),
		}
	}

	return true, nil
}

func (w *V1WebhooksService) validateSlackWebhook(webhookPayload []byte, webhook sqlcv1.V1IncomingWebhook, request http.Request) (
	IsValid,
	*ValidationError,
) {
	timestampHeader := request.Header.Get("X-Slack-Request-Timestamp")

	if timestampHeader == "" {
		return false, &ValidationError{
			Code:      http.StatusForbidden,
			ErrorText: "missing or invalid timestamp header: X-Slack-Request-Timestamp",
		}
	}

	timestamp, err := strconv.ParseInt(strings.TrimSpace(timestampHeader), 10, 64)

	if err != nil {
		return false, &ValidationError{
			Code:      http.StatusForbidden,
			ErrorText: "Invalid timestamp in header",
		}
	}

	// qq: should this be utc?
	if time.Unix(timestamp, 0).UTC().Before(time.Now().Add(-5 * time.Minute)) {
		return false, &ValidationError{
			Code:      http.StatusForbidden,
			ErrorText: "timestamp in header is out of range",
		}
	}

	algorithm := *webhook.AuthHmacAlgorithm
	encoding := *webhook.AuthHmacEncoding
	decryptedSigningSecret, err := w.config.Encryption.Decrypt(webhook.AuthHmacWebhookSigningSecret, "v1_webhook_hmac_signing_secret")

	if err != nil {
		return false, w.internalValidationError(err, "failed to decrypt webhook credentials")
	}

	sigBaseString := fmt.Sprintf("v0:%d:%s", timestamp, webhookPayload)

	hash, err := computeHMACSignature([]byte(sigBaseString), decryptedSigningSecret, algorithm, encoding)

	if err != nil {
		return false, w.internalValidationError(err, "failed to compute HMAC signature")
	}

	expectedSignature := fmt.Sprintf("v0=%s", hash)

	signatureHeader := request.Header.Get(webhook.AuthHmacSignatureHeaderName.String)

	if signatureHeader == "" {
		return false, &ValidationError{
			Code:      http.StatusForbidden,
			ErrorText: fmt.Sprintf("missing or invalid signature header: %s", webhook.AuthHmacSignatureHeaderName.String),
		}
	}

	if !signaturesMatch(signatureHeader, expectedSignature) {
		return false, &ValidationError{
			Code:      http.StatusForbidden,
			ErrorText: "invalid HMAC signature",
		}
	}

	return true, nil
}

func (w *V1WebhooksService) validateStripeWebhook(webhookPayload []byte, webhook sqlcv1.V1IncomingWebhook, request http.Request) (
	IsValid,
	*ValidationError,
) {
	signatureHeader := request.Header.Get(webhook.AuthHmacSignatureHeaderName.String)

	if signatureHeader == "" {
		return false, &ValidationError{
			Code:      http.StatusBadRequest,
			ErrorText: fmt.Sprintf("missing or invalid signature header: %s", webhook.AuthHmacSignatureHeaderName.String),
		}
	}

	splitHeader := strings.Split(signatureHeader, ",")
	headersMap := make(map[string]string)

	for _, header := range splitHeader {
		parts := strings.Split(header, "=")
		if len(parts) != 2 {
			return false, &ValidationError{
				Code:      http.StatusBadRequest,
				ErrorText: fmt.Sprintf("invalid signature header format: %s", webhook.AuthHmacSignatureHeaderName.String),
			}
		}
		headersMap[strings.TrimSpace(parts[0])] = strings.TrimSpace(parts[1])
	}

	timestampHeader, hasTimestampHeader := headersMap["t"]
	v1SignatureHeader, hasV1SignatureHeader := headersMap["v1"]

	if timestampHeader == "" || v1SignatureHeader == "" || !hasTimestampHeader || !hasV1SignatureHeader {
		return false, &ValidationError{
			Code:      http.StatusBadRequest,
			ErrorText: fmt.Sprintf("missing or invalid signature header: %s", webhook.AuthHmacSignatureHeaderName.String),
		}
	}

	timestamp := strings.TrimPrefix(timestampHeader, "t=")
	signature := strings.TrimPrefix(v1SignatureHeader, "v1=")

	if timestamp == "" || signature == "" {
		return false, &ValidationError{
			Code:      http.StatusBadRequest,
			ErrorText: fmt.Sprintf("missing or invalid signature header: %s", webhook.AuthHmacSignatureHeaderName.String),
		}
	}

	parsedTimestamp, err := strconv.ParseInt(timestamp, 10, 64)

	if err != nil {
		return false, &ValidationError{
			Code:      http.StatusBadRequest,
			ErrorText: "Invalid timestamp in signature header",
		}
	}

	if time.Unix(parsedTimestamp, 0).UTC().Before(time.Now().Add(-10 * time.Minute)) {
		return false, &ValidationError{
			Code:      http.StatusBadRequest,
			ErrorText: "timestamp in signature header is out of range",
		}
	}

	decryptedSigningSecret, err := w.config.Encryption.Decrypt(webhook.AuthHmacWebhookSigningSecret, "v1_webhook_hmac_signing_secret")
	if err != nil {
		return false, w.internalValidationError(err, "failed to decrypt webhook credentials")
	}

	algorithm := *webhook.AuthHmacAlgorithm
	encoding := *webhook.AuthHmacEncoding

	signedPayload := fmt.Sprintf("%s.%s", timestamp, webhookPayload)

	expectedSignature, err := computeHMACSignature([]byte(signedPayload), decryptedSigningSecret, algorithm, encoding)

	if err != nil {
		return false, w.internalValidationError(err, "failed to compute HMAC signature")
	}

	if !signaturesMatch(signature, expectedSignature) {
		return false, &ValidationError{
			Code:      http.StatusForbidden,
			ErrorText: "invalid HMAC signature",
		}
	}

	return true, nil
}

func (w *V1WebhooksService) validateSvixWebhook(webhookPayload []byte, webhook sqlcv1.V1IncomingWebhook, request http.Request) (
	IsValid,
	*ValidationError,
) {
	decryptedSigningSecret, err := w.config.Encryption.Decrypt(webhook.AuthHmacWebhookSigningSecret, "v1_webhook_hmac_signing_secret")

	if err != nil {
		return false, w.internalValidationError(err, "failed to decrypt webhook credentials")
	}

	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(string(decryptedSigningSecret), "whsec_"))
	if err != nil {
		return false, w.internalValidationError(err, "failed to decode webhook signing secret")
	}

	headers := request.Header

	msgId := headers.Get("svix-id")
	msgSignature := headers.Get("svix-signature")
	msgTimestamp := headers.Get("svix-timestamp")

	if msgId == "" || msgSignature == "" || msgTimestamp == "" {
		msgId = headers.Get("webhook-id")
		msgSignature = headers.Get("webhook-signature")
		msgTimestamp = headers.Get("webhook-timestamp")
		if msgId == "" || msgSignature == "" || msgTimestamp == "" {
			return false, &ValidationError{
				Code:      http.StatusBadRequest,
				ErrorText: "missing or invalid headers",
			}
		}
	}

	timestamp, err := svixParseTimestampHeader(msgTimestamp)
	if err != nil {
		return false, &ValidationError{
			Code:      http.StatusBadRequest,
			ErrorText: fmt.Sprintf("invalid timestamp header: %s", err),
		}
	}

	err = svixVerifyTimestamp(timestamp)
	if err != nil {
		return false, &ValidationError{
			Code:      http.StatusBadRequest,
			ErrorText: fmt.Sprintf("invalid timestamp header: %s", err),
		}
	}

	computedSignature, err := svixSign(key, msgId, timestamp, webhookPayload)
	if err != nil {
		return false, w.internalValidationError(err, "failed to sign webhook payload")
	}
	expectedSignature := []byte(strings.Split(computedSignature, ",")[1])

	passedSignatures := strings.SplitSeq(msgSignature, " ")

	for versionedSignature := range passedSignatures {
		sigParts := strings.Split(versionedSignature, ",")
		if len(sigParts) < 2 {
			continue
		}
		version := sigParts[0]
		signature := []byte(sigParts[1])

		if version != "v1" {
			continue
		}

		if hmac.Equal(signature, expectedSignature) {
			return true, nil
		}
	}

	return false, &ValidationError{
		Code:      http.StatusForbidden,
		ErrorText: "invalid SVIX signature",
	}
}

func signaturesMatch(providedSignature, expectedSignature string) bool {
	providedSignature = strings.TrimSpace(providedSignature)
	expectedSignature = strings.TrimSpace(expectedSignature)

	return hmac.Equal(
		[]byte(removePrefixesFromSignature(providedSignature)),
		[]byte(removePrefixesFromSignature(expectedSignature)),
	)
}

func removePrefixesFromSignature(signature string) string {
	signature = strings.TrimPrefix(signature, "sha1=")
	signature = strings.TrimPrefix(signature, "sha256=")
	signature = strings.TrimPrefix(signature, "sha512=")
	signature = strings.TrimPrefix(signature, "md5=")

	return signature
}

var errInvalidHeaders = errors.New("invalid headers")
var errMessageTooOld = errors.New("message too old")
var errMessageTooNew = errors.New("message too new")
var tolerance = 5 * time.Minute

func svixParseTimestampHeader(timestampHeader string) (time.Time, error) {
	timeInt, err := strconv.ParseInt(timestampHeader, 10, 64)
	if err != nil {
		return time.Time{}, errInvalidHeaders
	}
	timestamp := time.Unix(timeInt, 0)
	return timestamp, nil
}

func svixVerifyTimestamp(timestamp time.Time) error {
	now := time.Now()

	if now.Sub(timestamp) > tolerance {
		return errMessageTooOld
	}
	if timestamp.Unix() > now.Add(tolerance).Unix() {
		return errMessageTooNew
	}

	return nil
}

func svixSign(key []byte, msgId string, timestamp time.Time, payload []byte) (string, error) {
	toSign := fmt.Sprintf("%s.%d.%s", msgId, timestamp.Unix(), payload)

	h, err := encryption.NewHMAC(sha256.New, key)

	if err != nil {
		return "", err
	}

	h.Write([]byte(toSign))
	sig := make([]byte, base64.StdEncoding.EncodedLen(h.Size()))
	base64.StdEncoding.Encode(sig, h.Sum(nil))
	return fmt.Sprintf("v1,%s", sig), nil
}
