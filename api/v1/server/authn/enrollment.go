package authn

import (
	"net/http"

	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/pkg/auth/exchangetoken"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
)

type enrollmentState struct {
	client exchangetoken.ExchangeTokenClient
}

// EnrollmentClient gives CORS, authentication and metadata one consistent view of
// enrollment for this request. Fleet APIs use their own static auth configuration.
func EnrollmentClient(c echo.Context, config *server.ServerConfig) (exchangetoken.ExchangeTokenClient, error) {
	if config.Auth.CloudEnrollment == nil {
		return nil, nil
	}

	const key = "cloud-enrollment"
	if state, ok := c.Get(key).(enrollmentState); ok {
		return state.client, nil
	}

	client, err := config.Auth.CloudEnrollment(c.Request().Context())
	if err != nil {
		return nil, echo.NewHTTPError(http.StatusServiceUnavailable, "Cloud enrollment status unavailable").SetInternal(err)
	}

	c.Set(key, enrollmentState{client: client})
	return client, nil
}
