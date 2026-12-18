package v2

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// TenantStreamBytes is a tenant's durable stream payload bytes since the last flush: what its
// producers published (the stored messages; a retried message is not stored again) and what its
// subscribers were sent (inline payloads; a payload fetched by reference is counted where it is
// fetched, as v1 counts them).
type TenantStreamBytes struct {
	TenantID       uuid.UUID
	PublishedBytes int64
	DeliveredBytes int64
}

// AddStreamBytes adds each tenant's bytes to the current minute's row of v2_olap_stream_bytes_minute
// on the tenant's default namespace, where a stream's events are (section 7 of sql/schema/v2.sql; the one
// aggregate without a delta table: each process adds its totals once per flush interval, as v1's
// AddStreamBytes). A tenant whose default namespace is not placed is no v2 tenant and is dropped
// with a warning; a minute whose day partition does not exist yet has it created and the flush
// done again.
func (r *olapRepository) AddStreamBytes(ctx context.Context, usage []TenantStreamBytes) error {
	type row struct {
		tenantID    uuid.UUID
		namespaceID int64
		published   int64
		delivered   int64
	}

	rows := make([]row, 0, len(usage))

	for _, u := range usage {
		if u.PublishedBytes <= 0 && u.DeliveredBytes <= 0 {
			continue
		}

		place, err := r.partitions.Resolve(ctx, u.TenantID, DefaultNamespace)

		if err != nil {
			r.l.Warn().Err(err).Str("tenant_id", u.TenantID.String()).Msg("v2 olap: dropping the stream bytes of a tenant whose default namespace is not placed")
			continue
		}

		rows = append(rows, row{tenantID: u.TenantID, namespaceID: place.TenantNamespaceID, published: max(u.PublishedBytes, 0), delivered: max(u.DeliveredBytes, 0)})
	}

	if len(rows) == 0 {
		return nil
	}

	// one lock order across concurrent flushes
	slices.SortFunc(rows, func(a, b row) int { return cmp.Compare(a.namespaceID, b.namespaceID) })

	params := sqlcv2.AddOLAPStreamBytesParams{
		TenantIds:          make([]uuid.UUID, len(rows)),
		TenantNamespaceIds: make([]int64, len(rows)),
		PublishedBytes:     make([]int64, len(rows)),
		DeliveredBytes:     make([]int64, len(rows)),
	}

	for i, row := range rows {
		params.TenantIds[i], params.TenantNamespaceIds[i], params.PublishedBytes[i], params.DeliveredBytes[i] = row.tenantID, row.namespaceID, row.published, row.delivered
	}

	err := r.queries.AddOLAPStreamBytes(ctx, r.pool, params)

	var pgErr *pgconn.PgError

	if errors.As(err, &pgErr) && pgErr.Code == "23514" {
		// no partition of relation found for a row: this process ran ahead of the partition tick
		if _, ensureErr := r.EnsurePartitions(ctx); ensureErr != nil {
			return fmt.Errorf("could not create the OLAP partitions after the stream bytes found none: %w", ensureErr)
		}

		err = r.queries.AddOLAPStreamBytes(ctx, r.pool, params)
	}

	if err != nil {
		return fmt.Errorf("could not add the stream bytes: %w", err)
	}

	return nil
}
