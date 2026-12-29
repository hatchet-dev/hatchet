package repository

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

const (
	partitionUpdateLeaseDuration = 15 * time.Minute

	analyzeTimeout = 3 * time.Hour
	// longer than analyzeTimeout so that the lease can't expire, and be taken by another engine, during an analyze
	analyzeLeaseDuration = analyzeTimeout + 5*time.Minute
)

// acquirePartitionLease tries to acquire a system-wide partition lease using the existing
// Lease table.
func (r *sharedRepository) acquirePartitionLease(ctx context.Context, db sqlcv1.DBTX, leaseKey string, duration time.Duration) ([]*sqlcv1.Lease, error) {
	leases, err := r.queries.AcquireOrExtendLeases(ctx, db, sqlcv1.AcquireOrExtendLeasesParams{
		LeaseDuration:    pgtype.Interval{Microseconds: duration.Microseconds(), Valid: true},
		Kind:             sqlcv1.LeaseKindTABLEPARTITIONMAINTENANCE,
		Resourceids:      []string{leaseKey},
		Tenantid:         uuid.Nil,
		Existingleaseids: []int64{},
	})
	if err != nil {
		return nil, err
	}

	return leases, nil
}

func (r *sharedRepository) releasePartitionLease(ctx context.Context, db sqlcv1.DBTX, leases []*sqlcv1.Lease) error {
	leaseIds := make([]int64, len(leases))
	for i, l := range leases {
		leaseIds[i] = l.ID
	}
	_, err := r.queries.ReleaseLeases(ctx, db, leaseIds)
	return err
}
