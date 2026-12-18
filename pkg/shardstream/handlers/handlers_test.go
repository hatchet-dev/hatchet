package handlers

import (
	"context"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/config/database"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/repository"
)

type enrolledRepository struct{ repository.Repository }

func (enrolledRepository) Sync() repository.SyncRepository { return nil }

func TestEnrolledHandlersOnlyManageIdentity(t *testing.T) {
	sc := &server.ServerConfig{Layer: &database.Layer{V1: enrolledRepository{}}}
	require.ElementsMatch(t, []string{
		"read-shard-identity",
		"apply-shard-identity",
		"sync-shard-membership",
		"accept-shard-tenant-invite",
		"confirm-accept-shard-tenant-invite",
		"update-shard-tenant-member",
		"delete-shard-tenant-member",
	}, slices.Collect(maps.Keys(Enrolled(sc))))
}

func TestShardStreamHandlers(t *testing.T) {
	functions := New(nil, nil, "")
	require.NotContains(t, functions, "ensure-shard-stream-credential")
	require.ElementsMatch(t, []string{
		"confirm-create-shard-tenant",
		"confirm-accept-shard-tenant-invite",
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
		"get-shard-tenant-activity-days",
		"get-shard-tenant-onboarding-state",
		"get-shard-tenant-feature-usage",
		"add-shard-organization-owners",
		"remove-shard-organization-owners",
		"update-tenant-entitlements",
		"get-shard-tenant-resource-limits",
		"get-shard-tenants-usage",
		"get-shard-tenants-usage-timeseries",
		"get-shard-allocated-resources",
		"shard-uptime-webhook",
	}, slices.Collect(maps.Keys(functions)))
}

type testMeters struct {
	repository.MetersRepository
}

func (testMeters) GetUsageByTenantDay(_ context.Context, ids []uuid.UUID, start, _ time.Time) ([]*repository.TenantUsageDay, error) {
	return []*repository.TenantUsageDay{{
		TenantID: ids[0], Day: start, TaskRunCount: 3, EventCount: 4,
		StreamPublishedBytes: 5, StreamDeliveredBytes: 6,
	}}, nil
}

func TestShardUsageTimeseries(t *testing.T) {
	const name = "get-shard-tenants-usage-timeseries"
	handler := New(nil, testMeters{}, "")[name]
	out, err := handler(t.Context(), name, []byte(`{
		"tenantIds":["00000000-0000-0000-0000-000000000001"],
		"start":"2026-01-01T23:00:00-05:00","end":"2026-01-03T00:00:00Z"
	}`))
	require.NoError(t, err)
	require.JSONEq(t, `{"days":[{
		"tenantId":"00000000-0000-0000-0000-000000000001","day":"2026-01-02",
		"taskRunCount":3,"eventCount":4,"streamPublishedBytes":5,"streamDeliveredBytes":6
	}]}`, string(out))
}

func TestShardWithoutMetering(t *testing.T) {
	functions := New(nil, nil, "")
	payload := []byte(`{
		"tenantIds":["00000000-0000-0000-0000-000000000001"],
		"start":"2026-01-01T00:00:00Z","end":"2026-01-02T00:00:00Z","day":"2026-01-01"
	}`)
	for _, name := range []string{
		"get-shard-tenant-activity-days", "get-shard-tenant-feature-usage",
		"get-shard-tenants-usage", "get-shard-tenants-usage-timeseries",
	} {
		_, err := functions[name](t.Context(), name, payload)
		require.ErrorIs(t, err, errMeteringUnavailable, name)
	}
}
