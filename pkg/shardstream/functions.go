package shardstream

// Functions are the shard calls the control plane operator owns.
// The shard invokes the function and returns the result. It does not register a workflow.
var Functions = []string{
	"create-shard-tenant",
	"delete-shard-tenant",
	"update-shard-tenant",
	"delete-shard-tenant-member",
	"update-shard-tenant-member",
	"accept-shard-tenant-invite",
	"list-shard-tenant-api-tokens",
	"create-shard-tenant-api-token",
	"delete-shard-tenant-api-token",
	"create-shard-tenant-slack-webhook",
	"sync-shard-membership",
	"list-shard-users",
	"read-shard-identity",
	"apply-shard-identity",
	"get-shard-tenant-activity-days",
	"get-shard-tenant-onboarding-state",
	"add-shard-organization-owners",
	"remove-shard-organization-owners",
	"update-tenant-entitlements",
	"get-shard-tenant-resource-limits",
	"get-shard-tenants-usage",
	"get-shard-tenants-usage-timeseries",
	"get-shard-allocated-resources",
	"shard-uptime-webhook",
}

// BillingFunctions run on the billing tenant. The operator registers them beside the
// control plane worker so a connected shard is not called through a shard billing worker.
var BillingFunctions = []string{
	"update-tenant-entitlements",
	"get-shard-tenants-usage",
	"get-shard-tenants-usage-timeseries",
	"get-shard-allocated-resources",
}
