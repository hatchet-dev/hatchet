package tenants

import (
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/shardenrollment"
)

// TenantCloudEnrollmentGet returns only the installation's public pairing reference.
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
	return gen.TenantCloudEnrollmentGet200JSONResponse{
		PublicKey:   info.PublicKey,
		Fingerprint: info.Fingerprint,
		Status:      info.Status,
	}, nil
}
