package transformers

import (
	"github.com/oapi-codegen/runtime/types"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/timezone"
)

func ToUser(user *sqlcv1.User, hasPassword bool, hashedEmail *string) *gen.User {
	var name *string

	if user.Name.Valid {
		name = &user.Name.String
	}

	return &gen.User{
		Metadata:      *toAPIMetadata(user.ID, user.CreatedAt.Time, user.UpdatedAt.Time),
		Email:         types.Email(user.Email),
		EmailHash:     hashedEmail,
		EmailVerified: user.EmailVerified,
		Name:          name,
		HasPassword:   &hasPassword,
	}
}

func ToTenantMember(tenantMember *sqlcv1.PopulateTenantMembersRow) *gen.TenantMember {
	res := &gen.TenantMember{
		Metadata: *toAPIMetadata(tenantMember.ID, tenantMember.CreatedAt.Time, tenantMember.UpdatedAt.Time),
		User: gen.UserTenantPublic{
			Email: types.Email(tenantMember.Email),
			Name:  v1.StringPtr(tenantMember.Name.String),
		},
		Tenant: &gen.Tenant{
			Metadata:            *toAPIMetadata(tenantMember.TenantId, tenantMember.TenantCreatedAt.Time, tenantMember.TenantUpdatedAt.Time),
			Name:                tenantMember.TenantName,
			Slug:                tenantMember.TenantSlug,
			AnalyticsOptOut:     &tenantMember.AnalyticsOptOut,
			AlertMemberEmails:   &tenantMember.AlertMemberEmails,
			Version:             tenantMember.TenantVersion,
			Environment:         tenantMember.TenantEnvironment,
			DataRetentionPeriod: &tenantMember.TenantDataRetentionPeriod,
		},
		Role: tenantMember.Role,
	}

	canView := tenantMember.CanViewPayloads
	if tenantMember.Role == enums.TenantMemberRoleOWNER || tenantMember.Role == enums.TenantMemberRoleADMIN {
		canView = true
	}
	res.CanViewPayloads = &canView

	return res
}

func ToUserPreferences(pref *sqlcv1.V1UserPreference) *gen.UserPreferences {
	tz := timezone.System

	if pref.Timezone.Valid {
		tz = pref.Timezone.String
	}

	return &gen.UserPreferences{
		Theme:    gen.UserTheme(pref.Theme),
		Timezone: tz,
	}
}
