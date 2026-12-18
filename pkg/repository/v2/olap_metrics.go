package v2

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The reads behind v1's tenant-wide metrics for a tenant on v2: the failure alerts (the OLAP
// controller's processTenantAlerts) and the queue metrics (TenantGetStepRunQueueMetrics). Both span
// the tenant's namespaces, as the lists do.

func (r *olapRepository) ListFailedRuns(ctx context.Context, tenantID uuid.UUID, after, through time.Time, limit int) ([]*RunRow, error) {
	namespaceIDs, err := r.queries.ListTenantNamespaceIDs(ctx, r.pool, tenantID)

	if err != nil || len(namespaceIDs) == 0 {
		return nil, err
	}

	rows, err := r.queries.ListOLAPFailedRuns(ctx, r.pool, sqlcv2.ListOLAPFailedRunsParams{
		TenantNamespaceIds: namespaceIDs,
		FinishedAfter:      pgtype.Timestamptz{Time: after, Valid: true},
		FinishedThrough:    pgtype.Timestamptz{Time: through, Valid: true},
		RowLimit:           int32(limit), // nolint:gosec
	})

	if err != nil {
		return nil, err
	}

	out := make([]*RunRow, 0, len(rows))

	for _, row := range rows {
		out = append(out, rowOf(row))
	}

	return out, r.fillVersions(ctx, r.pool, out)
}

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
