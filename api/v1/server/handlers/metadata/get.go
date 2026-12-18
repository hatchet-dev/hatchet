package metadata

import (
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/authn"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/authmode"
)

func (u *MetadataService) MetadataGet(ctx echo.Context, request gen.MetadataGetRequestObject) (gen.MetadataGetResponseObject, error) {
	if u.config.Auth.CloudEnrollment != nil {
		ctx.Response().Header().Set("Cache-Control", "no-store")
	}
	client, err := authn.EnrollmentClient(ctx, u.config)
	if err != nil {
		return nil, err
	}

	authTypes := []string{}

	if client == nil && !u.config.Auth.ConfigFile.DirectUserLoginDisabled() {
		if u.config.Auth.ConfigFile.BasicAuthEnabled {
			authTypes = append(authTypes, "basic")
		}

		if u.config.Auth.ConfigFile.Google.Enabled {
			authTypes = append(authTypes, "google")
		}

		if u.config.Auth.ConfigFile.Github.Enabled {
			authTypes = append(authTypes, "github")
		}
	}

	pylonAppID := u.config.Pylon.AppID

	var posthogConfig *gen.APIMetaPosthog

	if u.config.FePosthog != nil {
		posthogConfig = &gen.APIMetaPosthog{
			ApiKey:  &u.config.FePosthog.ApiKey,
			ApiHost: &u.config.FePosthog.ApiHost,
		}
	}

	observabilityEnabled := u.config.Observability.Enabled

	prometheusServerEnabled := u.config.Prometheus.PrometheusServerURL != ""

	authDisabled := authmode.IsDisabled

	meta := gen.APIMeta{
		Auth: &gen.APIMetaAuth{
			Schemes: &authTypes,
		},
		PylonAppId:              &pylonAppID,
		Posthog:                 posthogConfig,
		AllowSignup:             new(client == nil && u.config.Runtime.AllowSignup),
		AllowInvites:            new(client == nil && u.config.Runtime.AllowInvites),
		AllowCreateTenant:       new(client == nil && u.config.Runtime.AllowCreateTenant),
		AllowChangePassword:     new(client == nil && u.config.Runtime.AllowChangePassword),
		ObservabilityEnabled:    &observabilityEnabled,
		PrometheusServerEnabled: &prometheusServerEnabled,
		AuthDisabled:            &authDisabled,
		Embedded:                &u.config.Runtime.Embedded,
	}

	if client != nil {
		meta.CloudFrontendUrl = &client.FrontendURL
	}
	if authDisabled {
		if embeddedToken := authmode.EmbeddedToken(); embeddedToken != "" {
			meta.AuthDisabledToken = &embeddedToken
		}
	}

	return gen.MetadataGet200JSONResponse(meta), nil
}
