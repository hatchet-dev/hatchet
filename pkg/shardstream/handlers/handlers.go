// Package handlers implements shard functions called over an authenticated control-plane stream.
package handlers

import (
	"context"
	"errors"
	"maps"

	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/shardmanaged"
	"github.com/hatchet-dev/hatchet/pkg/shardstream"
)

// A shard without metering must not report missing usage as zero.
var errMeteringUnavailable = errors.New("metering is not configured on this shard")

type shard struct {
	server *server.ServerConfig
	meters repository.MetersRepository
}

func (h *shard) membershipHandlers() map[string]shardstream.Handler {
	return map[string]shardstream.Handler{
		"sync-shard-membership":              shardstream.JSONHandler(h.syncShardMembership),
		"accept-shard-tenant-invite":         shardstream.JSONHandler(h.acceptShardTenantInvite),
		"confirm-accept-shard-tenant-invite": shardstream.JSONHandler(h.confirmAcceptInvite),
		"update-shard-tenant-member":         shardstream.JSONHandler(h.updateShardTenantMember),
		"delete-shard-tenant-member":         shardstream.JSONHandler(h.deleteShardTenantMember),
	}
}

// Enrolled limits an owner-paired installation to identity management. New
// fleet functions must not implicitly become available to a paired installation.
func Enrolled(sc *server.ServerConfig) map[string]shardstream.Handler {
	h := &shard{server: sc}
	functions := shardmanaged.NewIdentity(sc.V1.Sync(), sc.Logger).Handlers()
	maps.Copy(functions, h.membershipHandlers())
	return functions
}

// New binds the operator's wire names to a shard's local dependencies.
// Credential bootstrap must run outside the stream it establishes.
func New(sc *server.ServerConfig, meters repository.MetersRepository, uptimeURL string) map[string]shardstream.Handler {
	h := &shard{server: sc, meters: meters}
	functions := map[string]shardstream.Handler{
		"confirm-create-shard-tenant":        shardstream.JSONHandler(h.confirmCreateTenant),
		"create-shard-tenant":                shardstream.JSONHandler(h.createShardTenant),
		"delete-shard-tenant":                shardstream.JSONHandler(h.deleteShardTenant),
		"update-shard-tenant":                shardstream.JSONHandler(h.updateShardTenant),
		"list-shard-tenant-api-tokens":       shardstream.JSONHandler(h.listShardTenantApiTokens),
		"create-shard-tenant-api-token":      shardstream.JSONHandler(h.createShardTenantApiToken),
		"delete-shard-tenant-api-token":      shardstream.JSONHandler(h.deleteShardTenantApiToken),
		"create-shard-tenant-slack-webhook":  shardstream.JSONHandler(h.createShardTenantSlackWebhook),
		"list-shard-users":                   shardstream.JSONHandler(h.listShardUsers),
		"get-shard-tenant-activity-days":     shardstream.JSONHandler(h.getShardTenantActivityDays),
		"get-shard-tenant-onboarding-state":  shardstream.JSONHandler(h.getShardTenantOnboardingState),
		"get-shard-tenant-feature-usage":     shardstream.JSONHandler(h.getShardTenantFeatureUsage),
		"add-shard-organization-owners":      shardstream.JSONHandler(h.addShardOrganizationOwners),
		"remove-shard-organization-owners":   shardstream.JSONHandler(h.removeShardOrganizationOwners),
		"update-tenant-entitlements":         shardstream.JSONHandler(h.updateTenantEntitlements),
		"get-shard-tenant-resource-limits":   shardstream.JSONHandler(h.getShardTenantResourceLimits),
		"get-shard-tenants-usage":            shardstream.JSONHandler(h.getShardTenantsUsage),
		"get-shard-tenants-usage-timeseries": shardstream.JSONHandler(h.getShardTenantsUsageTimeseries),
		"get-shard-allocated-resources":      shardstream.JSONHandler(h.getShardAllocatedResources),
		UptimeWebhookName: shardstream.JSONHandler(func(ctx context.Context, _ struct{}) (*UptimeMonitorOutput, error) {
			return CheckUptime(ctx, uptimeURL)
		}),
	}
	maps.Copy(functions, h.membershipHandlers())
	return functions
}
