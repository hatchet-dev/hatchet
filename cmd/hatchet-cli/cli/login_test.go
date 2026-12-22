package cli

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCliAuthorizeURL(t *testing.T) {
	u, err := cliAuthorizeURL("https://cloud.onhatchet.run/", 4567, "abc", "")
	require.NoError(t, err)

	parsed, err := url.Parse(u)
	require.NoError(t, err)
	require.Equal(t, "/cli/authorize", parsed.Path)
	require.Equal(t, "4567", parsed.Query().Get("port"))
	require.Equal(t, "abc", parsed.Query().Get("state"))
	require.Contains(t, parsed.Query().Get("name"), "hatchet-cli")
	require.False(t, parsed.Query().Has("tenant"))

	u, err = cliAuthorizeURL("http://localhost:8080/hatchet?x=1", 4567, "abc", "tenant-id")
	require.NoError(t, err)

	parsed, err = url.Parse(u)
	require.NoError(t, err)
	require.Equal(t, "/hatchet/cli/authorize", parsed.Path)
	require.False(t, parsed.Query().Has("x"))
	require.Equal(t, "tenant-id", parsed.Query().Get("tenant"))

	for _, host := range []string{"cloud.onhatchet.run", "ftp://example.com", "https://"} {
		_, err := cliAuthorizeURL(host, 1, "s", "")
		require.Error(t, err, host)
	}
}

func TestCurrentLoginHost(t *testing.T) {
	for host, want := range map[string]string{
		"https://cloud.onhatchet.run":         "https://cloud.hatchet.run",
		" https://Cloud.OnHatchet.run/ ":      "https://cloud.hatchet.run",
		"https://cloud.hatchet.run":           "https://cloud.hatchet.run",
		"https://tenant.onhatchet.run":        "https://tenant.onhatchet.run",
		"https://hatchet.example.com/hatchet": "https://hatchet.example.com/hatchet",
		"cloud.onhatchet.run":                 "cloud.onhatchet.run",
	} {
		require.Equal(t, want, currentLoginHost(host), host)
	}
}

func TestLoginCallbackHandler(t *testing.T) {
	const port = 4567
	origin := "http://127.0.0.1:4567"

	post := func(h http.Handler, origin, body string) int {
		req := httptest.NewRequest(http.MethodPost, "/callback", strings.NewReader(body))
		req.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	t.Run("serves the page that reads the fragment", func(t *testing.T) {
		h := loginCallbackHandler("state", port, make(chan string, 1))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/callback", nil))

		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "location.hash")
		require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	})

	t.Run("delivers the token once", func(t *testing.T) {
		tokens := make(chan string, 1)
		h := loginCallbackHandler("state", port, tokens)

		require.Equal(t, http.StatusNoContent, post(h, origin, `{"state":"state","token":"tok"}`))
		require.Equal(t, "tok", <-tokens)
		require.Equal(t, http.StatusConflict, post(h, origin, `{"state":"state","token":"other"}`))
		require.Empty(t, tokens)
	})

	t.Run("rejects other origins, wrong state, and empty tokens", func(t *testing.T) {
		tokens := make(chan string, 1)
		h := loginCallbackHandler("state", port, tokens)

		require.Equal(t, http.StatusForbidden, post(h, "https://evil.example", `{"state":"state","token":"tok"}`))
		require.Equal(t, http.StatusForbidden, post(h, "", `{"state":"state","token":"tok"}`))
		require.Equal(t, http.StatusBadRequest, post(h, origin, `{"state":"wrong","token":"tok"}`))
		require.Equal(t, http.StatusBadRequest, post(h, origin, `{"state":"state","token":""}`))
		require.Equal(t, http.StatusBadRequest, post(h, origin, `not json`))
		require.Empty(t, tokens)
	})
}
