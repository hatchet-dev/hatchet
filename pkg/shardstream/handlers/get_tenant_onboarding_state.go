package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// getShardTenantOnboardingStateInput bounds the read to a tenant set. Tenants
// not on this shard simply return no rows.
type getShardTenantOnboardingStateInput struct {
	TenantIDs []uuid.UUID `json:"tenantIds"`
}

// SDK attributes are client-controlled. Consumers must escape them before display.
type tenantWorkers struct {
	TenantID uuid.UUID `json:"tenantId"`

	// Count is every worker ever registered for the tenant.
	Count int64 `json:"count"`

	// FirstRegisteredAt is the earliest registration.
	FirstRegisteredAt time.Time `json:"firstRegisteredAt"`

	// Type is the first worker's "WorkerType" enum: WEBHOOK, MANAGED or
	// SELFHOSTED.
	Type string `json:"type"`

	// Language is the first worker's "WorkerSDKS" enum (GO, PYTHON, ...),
	// empty when the SDK predates runtime info.
	Language   string `json:"language,omitempty"`
	SDKVersion string `json:"sdkVersion,omitempty"`

	// OS is the client's reported operating system (e.g. linux, darwin).
	OS string `json:"os,omitempty"`
}

// getShardTenantOnboardingStateOutput carries the worker state per tenant.
// Tenants with no workers are omitted rather than sent as zero rows.
type getShardTenantOnboardingStateOutput struct {
	Workers []*tenantWorkers `json:"workers"`
}

// Include inactive workers so a restart doesn't look like a first registration.
// ListWorkers returns the full count but only the newest 10,000 rows, so the
// earliest timestamp is an upper bound for tenants beyond that cap.
func (h *shard) getShardTenantOnboardingState(ctx context.Context, input getShardTenantOnboardingStateInput) (*getShardTenantOnboardingStateOutput, error) {
	if len(input.TenantIDs) == 0 {
		return nil, fmt.Errorf("tenantIds is required: an unbounded scan across every tenant on the shard is never intended")
	}

	workerRepo := h.server.V1.Workers()
	out := &getShardTenantOnboardingStateOutput{
		Workers: make([]*tenantWorkers, 0, len(input.TenantIDs)),
	}

	for _, tenantID := range input.TenantIDs {
		rows, count, err := workerRepo.ListWorkers(ctx, tenantID, &v1.ListWorkersOpts{})
		if err != nil {
			return nil, fmt.Errorf("error listing workers for tenant %s: %w", tenantID, err)
		}

		state := tenantWorkerState(tenantID, rows, count)
		if state != nil {
			out.Workers = append(out.Workers, state)
		}
	}

	return out, nil
}

// tenantWorkerState folds the worker list into the tenant's registration
// state, nil when the tenant has none.
func tenantWorkerState(tenantID uuid.UUID, workers []*sqlcv1.ListWorkersRow, count int64) *tenantWorkers {
	var state *tenantWorkers

	for _, row := range workers {
		w := row.Worker
		if !w.CreatedAt.Valid {
			continue
		}

		createdAt := w.CreatedAt.Time.UTC()
		if state != nil && !createdAt.Before(state.FirstRegisteredAt) {
			continue
		}

		candidate := &tenantWorkers{
			TenantID:          tenantID,
			Count:             count,
			FirstRegisteredAt: createdAt,
			Type:              string(w.Type),
		}

		if w.Language.Valid {
			candidate.Language = string(w.Language.WorkerSDKS)
		}

		if w.SdkVersion.Valid {
			candidate.SDKVersion = w.SdkVersion.String
		}

		if w.Os.Valid {
			candidate.OS = w.Os.String
		}

		state = candidate
	}

	return state
}
