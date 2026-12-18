package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
)

type getShardTenantFeatureUsageInput struct {
	TenantIDs []uuid.UUID `json:"tenantIds"`

	// Day is the UTC date, formatted YYYY-MM-DD.
	Day string `json:"day"`
}

// tenantFeatureUsage is one tenant's feature usage. The first group is as of
// when this call runs; the second group is for Day.
type tenantFeatureUsage struct {
	TenantID uuid.UUID `json:"tenantId"`

	CronCount                        int64    `json:"cronCount"`
	ScheduledRunCount                int64    `json:"scheduledRunCount"`
	WebhookCount                     int64    `json:"webhookCount"`
	FilterCount                      int64    `json:"filterCount"`
	DagCount                         int64    `json:"dagCount"`
	StandaloneTaskCount              int64    `json:"standaloneTaskCount"`
	DurableTaskCount                 int64    `json:"durableTaskCount"`
	WorkflowConcurrencyStrategyCount int64    `json:"workflowConcurrencyStrategyCount"`
	TaskConcurrencyStrategyCount     int64    `json:"taskConcurrencyStrategyCount"`
	TenantConcurrencyStrategyCount   int64    `json:"tenantConcurrencyStrategyCount"`
	SandboxProviderCount             int64    `json:"sandboxProviderCount"`
	SandboxCount                     int64    `json:"sandboxCount"`
	ServerlessEndpointCount          int64    `json:"serverlessEndpointCount"`
	StreamTopicCount                 int64    `json:"streamTopicCount"`
	ActiveWorkerCount                int64    `json:"activeWorkerCount"`
	WorkerSdkLanguages               []string `json:"workerSdkLanguages"`

	TaskRunCount          int64 `json:"taskRunCount"`
	CompletedTaskRunCount int64 `json:"completedTaskRunCount"`
	FailedTaskRunCount    int64 `json:"failedTaskRunCount"`
	CancelledTaskRunCount int64 `json:"cancelledTaskRunCount"`
	EventCount            int64 `json:"eventCount"`
	StreamPublishedBytes  int64 `json:"streamPublishedBytes"`
	StreamDeliveredBytes  int64 `json:"streamDeliveredBytes"`
}

// getShardTenantFeatureUsageOutput leaves out tenants whose counts are all zero.
type getShardTenantFeatureUsageOutput struct {
	Tenants []*tenantFeatureUsage `json:"tenants"`
}

func (h *shard) getShardTenantFeatureUsage(ctx context.Context, input getShardTenantFeatureUsageInput) (*getShardTenantFeatureUsageOutput, error) {
	if len(input.TenantIDs) == 0 {
		return nil, fmt.Errorf("tenantIds is required: an unbounded scan across every tenant on the shard is never intended")
	}

	dayStart, err := time.ParseInLocation("2006-01-02", input.Day, time.UTC)
	if err != nil {
		return nil, fmt.Errorf("invalid day %q: %w", input.Day, err)
	}
	if h.meters == nil {
		return nil, errMeteringUnavailable
	}
	dayEnd := dayStart.AddDate(0, 0, 1)

	usageByTenant := make(map[uuid.UUID]*tenantFeatureUsage)
	usageFor := func(tenantID uuid.UUID) *tenantFeatureUsage {
		usage, ok := usageByTenant[tenantID]
		if !ok {
			usage = &tenantFeatureUsage{TenantID: tenantID}
			usageByTenant[tenantID] = usage
		}
		return usage
	}

	allocated, err := h.server.V1.WorkflowSchedules().CountAllocatedResourcesByTenant(ctx, input.TenantIDs)
	if err != nil {
		return nil, fmt.Errorf("error counting allocated resources: %w", err)
	}
	for _, row := range allocated {
		usage := usageFor(row.TenantID)
		usage.CronCount = row.CronCount
		usage.ScheduledRunCount = row.ScheduledRunCount
		usage.WebhookCount = row.WebhookCount
	}

	features, err := h.server.V1.Tenant().CountTenantFeatureUsage(ctx, input.TenantIDs)
	if err != nil {
		return nil, fmt.Errorf("error counting tenant feature usage: %w", err)
	}
	for _, row := range features {
		usage := usageFor(row.TenantID)
		usage.FilterCount = row.FilterCount
		usage.DagCount = row.DagCount
		usage.StandaloneTaskCount = row.StandaloneTaskCount
		usage.DurableTaskCount = row.DurableTaskCount
		usage.WorkflowConcurrencyStrategyCount = row.WorkflowConcurrencyStrategyCount
		usage.TaskConcurrencyStrategyCount = row.TaskConcurrencyStrategyCount
		usage.TenantConcurrencyStrategyCount = row.TenantConcurrencyStrategyCount
		usage.SandboxProviderCount = row.SandboxProviderCount
		usage.ServerlessEndpointCount = row.ServerlessEndpointCount
		usage.StreamTopicCount = row.StreamTopicCount
		usage.SandboxCount = row.SandboxCount
		usage.ActiveWorkerCount = row.ActiveWorkerCount
		usage.WorkerSdkLanguages = row.WorkerSdkLanguages
	}

	runsAndEvents, err := h.meters.GetUsageByTenantDay(ctx, input.TenantIDs, dayStart, dayEnd)
	if err != nil {
		return nil, fmt.Errorf("error getting task run, event and stream byte counts: %w", err)
	}
	for _, row := range runsAndEvents {
		usage := usageFor(row.TenantID)
		usage.TaskRunCount = row.TaskRunCount
		usage.CompletedTaskRunCount = row.CompletedTaskRunCount
		usage.FailedTaskRunCount = row.FailedTaskRunCount
		usage.CancelledTaskRunCount = row.CancelledTaskRunCount
		usage.EventCount = row.EventCount
		usage.StreamPublishedBytes = row.StreamPublishedBytes
		usage.StreamDeliveredBytes = row.StreamDeliveredBytes
	}

	out := &getShardTenantFeatureUsageOutput{Tenants: make([]*tenantFeatureUsage, 0, len(usageByTenant))}
	for _, usage := range usageByTenant {
		out.Tenants = append(out.Tenants, usage)
	}

	return out, nil
}
