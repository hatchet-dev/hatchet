package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/api/v1/server/middleware/cors"
	"github.com/hatchet-dev/hatchet/pkg/auth/exchangetoken"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
)

func TestLiteManagedDashboardProxy(t *testing.T) {
	const origin = "https://cloud.hatchet.run"
	path := "/api/v1/tenants/" + uuid.NewString()
	e := echo.New()
	cfg := &server.ServerConfig{}
	cfg.Auth.CloudEnrollment = func(context.Context) (exchangetoken.ExchangeTokenClient, error) {
		return struct {
			exchangetoken.ExchangeTokenClient
		}{}, nil
	}
	e.Use(cors.Middleware(cfg))
	e.GET(path, func(c echo.Context) error {
		h := c.Request().Header
		if h.Get("Authorization") != "Bearer dashboard" || h.Get("X-Exchange-Token") != "true" {
			return echo.ErrUnauthorized
		}
		return c.NoContent(http.StatusOK)
	})
	api := httptest.NewServer(e)
	defer api.Close()
	apiURL, err := url.Parse(api.URL)
	require.NoError(t, err)
	proxy := liteProxy(apiURL, nil)

	preflight := httptest.NewRequest(http.MethodOptions, path, nil)
	preflight.Header.Set("Origin", origin)
	preflight.Header.Set("Access-Control-Request-Method", "GET")
	preflight.Header.Set("Access-Control-Request-Headers", "authorization,x-exchange-token")
	preflight.Header.Set("Access-Control-Request-Private-Network", "true")
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, preflight)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, origin, rec.Header().Get("Access-Control-Allow-Origin"))
	require.Equal(t, "true", rec.Header().Get("Access-Control-Allow-Private-Network"))
	require.Equal(t, "authorization,x-exchange-token", rec.Header().Get("Access-Control-Allow-Headers"))

	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("Origin", origin)
	req.Header.Set("Authorization", "Bearer dashboard")
	req.Header.Set("X-Exchange-Token", "true")
	rec = httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, origin, rec.Header().Get("Access-Control-Allow-Origin"))
}
