package tenants

import (
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/shardenrollment"
)

// TenantCloudEnrollmentGet returns the pairing reference and SDK destinations to the owner.
func (t *TenantService) TenantCloudEnrollmentGet(c echo.Context, request gen.TenantCloudEnrollmentGetRequestObject) (gen.TenantCloudEnrollmentGetResponseObject, error) {
	if t.config.Auth.CloudEnrollment == nil {
		return gen.TenantCloudEnrollmentGet404Response{}, nil
	}

	member, ok := c.Get("tenant-member").(*sqlcv1.PopulateTenantMembersRow)
	if !ok || member == nil || member.TenantId != request.Tenant || member.Role != enums.TenantMemberRoleOWNER {
		return gen.TenantCloudEnrollmentGet403Response{}, nil
	}

	info, err := shardenrollment.Info(c.Request().Context(), t.config.V1.Sync(), t.config.Encryption)
	if err != nil {
		return nil, err
	}

	c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
	response := gen.TenantCloudEnrollmentGet200JSONResponse{
		PublicKey:   info.PublicKey,
		Fingerprint: info.Fingerprint,
		Status:      info.Status,
	}
	// Use the same advertised addresses as the JWT manager, not request
	// headers, internal proxies or the URL of the dashboard serving this page.
	api := strings.TrimSuffix(t.config.Runtime.ServerURL, "/")
	if u, err := url.Parse(api); err == nil && api == "https://"+u.Host && enrollmentHost(u.Hostname()) &&
		!strings.HasSuffix(u.Host, ":") && (u.Port() == "" || enrollmentPort(u.Port())) {
		response.ApiUrl = &api
	}
	grpc := t.config.Runtime.GRPCBroadcastAddress
	if host, port, err := net.SplitHostPort(grpc); err == nil && enrollmentHost(host) && enrollmentPort(port) {
		response.GrpcHostPort = &grpc
	}
	return response, nil
}

func enrollmentHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsGlobalUnicast()
	}
	return host != "" && !strings.EqualFold(host, "localhost") && !strings.ContainsAny(host, " \t\r\n:/\\@?#*%")
}

func enrollmentPort(port string) bool {
	n, err := strconv.ParseUint(port, 10, 16)
	return err == nil && n != 0
}
