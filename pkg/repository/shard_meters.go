package repository

import (
	"context"
	"time"

	"github.com/google/uuid"
)

// TenantUsage holds the counts for one tenant over a metering window.
type TenantUsage struct {
	TenantID     uuid.UUID
	TaskRunCount int64
	EventCount   int64
}

// TenantUsageDay is one tenant's billable task-run and event counts for one UTC day.
type TenantUsageDay struct {
	TenantID              uuid.UUID
	Day                   time.Time
	TaskRunCount          int64
	CompletedTaskRunCount int64
	FailedTaskRunCount    int64
	CancelledTaskRunCount int64
	EventCount            int64
	StreamPublishedBytes  int64
	StreamDeliveredBytes  int64
}

// TenantActivityDay is one tenant's workflow run counts for one UTC day.
// Days where nothing ran produce no row.
type TenantActivityDay struct {
	TenantID      uuid.UUID
	Day           time.Time
	SucceededRuns int64
	FailedRuns    int64
}

// MetersRepository supplies shard usage and activity from the metering store.
type MetersRepository interface {
	GetUsageByTenant(ctx context.Context, startTime time.Time, endTime time.Time) ([]*TenantUsage, error)
	GetUsageByTenantDay(ctx context.Context, tenantIds []uuid.UUID, startTime time.Time, endTime time.Time) ([]*TenantUsageDay, error)

	// GetTenantActivityDays returns per-UTC-day succeeded/failed counts of
	// workflow runs for the given tenants, keyed by run insert time. How the
	// tenant set is queried is the implementation's business — the caller
	// always passes the full set.
	GetTenantActivityDays(ctx context.Context, tenantIds []uuid.UUID, startTime time.Time, endTime time.Time) ([]*TenantActivityDay, error)
}
