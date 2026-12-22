package v2

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

type Namespace struct {
	TenantID    uuid.UUID
	Namespace   string
	PartitionID int16
}

// Grant identifies one uninterrupted ownership term of a partition. Every claim increments
// Generation, so regaining a lost partition produces a new Grant and invalidates older ones.
type Grant struct {
	PartitionID int16
	Generation  int64
}

// SchedulerRepository is the scheduling layer's database access to everything about partitions:
// partition claims and the namespaces placed on a partition.
type SchedulerRepository interface {
	// ClaimPartitions renews this scheduler's lease for ttl, claims unowned or expired partitions up
	// to its fair share, and returns all owned grants ordered by partition ID in one statement.
	// It is a scheduler's only lease renewal, so a scheduler whose claims fail does not count toward fair share.
	ClaimPartitions(ctx context.Context, processID uuid.UUID, ttl time.Duration) ([]Grant, error)
	ReleasePartitions(ctx context.Context, processID uuid.UUID) error
	ReleaseSomePartitions(ctx context.Context, processID uuid.UUID, partitionIDs []int16) error
	// FairShare returns ceil(partitions / live schedulers).
	FairShare(ctx context.Context, partitions int) (int, error)

	// ListNamespaces returns ACTIVE namespaces placed on partitionIDs.
	ListNamespaces(ctx context.Context, partitionIDs []int16) ([]Namespace, error)

	// Fence asserts that processID still owns grant.PartitionID at grant.Generation and locks the
	// partition row FOR SHARE for the rest of the transaction on db. Returns ErrNotOwner otherwise.
	Fence(ctx context.Context, db sqlcv2.DBTX, grant Grant, processID uuid.UUID) error
}

type schedulerRepository struct {
	*sharedRepository
}

func newSchedulerRepository(shared *sharedRepository) SchedulerRepository {
	return &schedulerRepository{sharedRepository: shared}
}

func (r *schedulerRepository) ClaimPartitions(ctx context.Context, processID uuid.UUID, ttl time.Duration) ([]Grant, error) {
	owned, err := r.queries.ClaimPartitions(ctx, r.pool, sqlcv2.ClaimPartitionsParams{ProcessID: processID, Ttl: interval(ttl)})

	if err != nil {
		return nil, fmt.Errorf("could not claim partitions: %w", err)
	}

	grants := make([]Grant, len(owned))

	for i, p := range owned {
		grants[i] = Grant{PartitionID: p.PartitionID, Generation: p.Generation}
	}

	return grants, nil
}

func (r *schedulerRepository) ReleasePartitions(ctx context.Context, processID uuid.UUID) error {
	_, err := r.queries.ReleasePartitions(ctx, r.pool, processID)
	return err
}

func (r *schedulerRepository) ReleaseSomePartitions(ctx context.Context, processID uuid.UUID, partitionIDs []int16) error {
	_, err := r.queries.ReleaseSomePartitions(ctx, r.pool, sqlcv2.ReleaseSomePartitionsParams{ProcessID: processID, PartitionIds: partitionIDs})
	return err
}

func (r *schedulerRepository) FairShare(ctx context.Context, partitions int) (int, error) {
	live, err := r.queries.CountLiveSchedulers(ctx, r.pool)

	if err != nil {
		return 0, err
	}

	if live < 1 {
		live = 1
	}

	// Ceiling division, matching v2_claim_partitions.
	return (partitions + int(live) - 1) / int(live), nil
}

func (r *schedulerRepository) ListNamespaces(ctx context.Context, partitionIDs []int16) ([]Namespace, error) {
	rows, err := r.queries.ListNamespacesOnPartitions(ctx, r.pool, partitionIDs)

	if err != nil {
		return nil, err
	}

	res := make([]Namespace, len(rows))

	for i, row := range rows {
		res[i] = Namespace{TenantID: row.TenantID, Namespace: row.Namespace, PartitionID: row.PartitionID}
	}

	return res, nil
}

// ErrNotOwner is returned by Fence when the process does not own the partition at the given generation.
var ErrNotOwner = errors.New("process does not own the partition")

// notOwnerErrCode is the SQLSTATE raised by v2_assert_partition_owner.
const notOwnerErrCode = "V2P01"

func (r *schedulerRepository) Fence(ctx context.Context, db sqlcv2.DBTX, grant Grant, processID uuid.UUID) error {
	var err error

	res := r.queries.AssertPartitionOwner(ctx, db, []sqlcv2.AssertPartitionOwnerParams{{PartitionID: grant.PartitionID, ProcessID: processID, Generation: grant.Generation}})
	res.Exec(func(_ int, e error) { err = e })

	if closeErr := res.Close(); err == nil {
		err = closeErr
	}

	var pgErr *pgconn.PgError

	if errors.As(err, &pgErr) && pgErr.Code == notOwnerErrCode {
		return fmt.Errorf("%w: partition %d generation %d", ErrNotOwner, grant.PartitionID, grant.Generation)
	}

	return err
}
