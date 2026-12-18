package cors

import (
	"net/http"
	"path"

	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/authn"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
)

// Middleware returns an echo middleware that handles CORS for all requests.
//
// If AllowedOrigins is configured in the server runtime config, the request Origin header is
// matched against each pattern using wildcard glob syntax (e.g. "https://*.example.com").
// On a match, Access-Control-Allow-Origin is set to the exact origin value from the request.
// On no match for an OPTIONS preflight, 403 is returned. For other methods the request
// proceeds without the header, leaving the browser to enforce the same-origin policy.
//
// An empty AllowedOrigins permits all origins. A bound OSS installation instead
// permits only the Cloud dashboard, regardless of its standalone origin policy.
func Middleware(config *server.ServerConfig) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			origin := c.Request().Header.Get("Origin")
			var binding *server.CloudBinding
			if config.Auth.CloudEnrollment != nil {
				// SDK requests need neither CORS headers nor an enrollment lookup.
				if origin == "" && c.Request().Method != http.MethodOptions {
					return next(c)
				}
				var err error
				binding, err = authn.EnrollmentClient(c, config)
				if err != nil {
					return err
				}
			}
			allowOrigin, matched := resolveAllowOrigin(origin, config.Runtime.AllowedOrigins)
			if binding != nil {
				// The imported origin is a literal, never a glob.
				allowOrigin, matched = origin, origin != "" && origin == binding.FrontendURL
			}

			if c.Request().Method == http.MethodOptions {
				if !matched {
					return c.NoContent(http.StatusForbidden)
				}

				h := c.Response().Header()
				h.Set("Access-Control-Allow-Origin", allowOrigin)
				h.Set("Access-Control-Allow-Methods", "GET,POST,PUT,PATCH,DELETE,OPTIONS")
				if binding != nil && c.Request().Header.Get("Access-Control-Request-Private-Network") == "true" {
					h.Set("Access-Control-Allow-Private-Network", "true")
				}

				// Reflect the requested headers when present so clients sending additional
				// non-simple headers (e.g. X-Request-Id) are not blocked. Fall back to the
				// static allowlist to preserve existing behaviour when none are requested.
				if requested := c.Request().Header.Get("Access-Control-Request-Headers"); requested != "" {
					h.Set("Access-Control-Allow-Headers", requested)
				} else {
					h.Set("Access-Control-Allow-Headers", "Origin, Content-Type, Authorization, x-exchange-token")
				}

				// When echoing a specific origin, add Vary: Origin so caches do not serve
				// one origin's preflight response to a different origin.
				if allowOrigin != "*" {
					h.Add("Vary", "Origin")
				}

				return c.NoContent(http.StatusOK)
			}

			if matched {
				h := c.Response().Header()
				h.Set("Access-Control-Allow-Origin", allowOrigin)
				if allowOrigin != "*" {
					h.Add("Vary", "Origin")
				}
			}

			return next(c)
		}
	}
}

// resolveAllowOrigin returns the value to use for Access-Control-Allow-Origin and whether
// the request origin is permitted.
//
//   - No configured origins → ("*", true) — open / backwards-compatible.
//   - Configured origins, origin matches a pattern → (origin, true).
//   - Configured origins, no match → ("", false).
func resolveAllowOrigin(origin string, allowedOrigins []string) (string, bool) {
	if len(allowedOrigins) == 0 {
		return "*", true
	}

	if origin == "" {
		return "", false
	}

	for _, pattern := range allowedOrigins {
		matched, err := path.Match(pattern, origin)
		if err == nil && matched {
			return origin, true
		}
	}

	return "", false
}
