package v2

import (
	"context"

	"github.com/google/uuid"
)

// The reads behind v1's tenant-wide metrics for a tenant on v2: the queue metrics
// (TenantGetStepRunQueueMetrics), over the tenant's namespaces, as the lists are.

func (r *olapRepository) CountQueuedByQueue(ctx context.Context, tenantID uuid.UUID) (map[string]int64, error) {
	namespaceIDs, err := r.queries.ListTenantNamespaceIDs(ctx, r.pool, tenantID)

	if err != nil || len(namespaceIDs) == 0 {
		return map[string]int64{}, err
	}

	rows, err := r.queries.CountQueuedRunsByQueue(ctx, r.pool, namespaceIDs)

	if err != nil {
		return nil, err
	}

	out := make(map[string]int64, len(rows))

	for _, row := range rows {
		out[row.Queue] = row.Queued
	}

	return out, nil
}
