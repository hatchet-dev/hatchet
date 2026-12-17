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

// Namespace is one (tenant, namespace) and the partition it is placed on.
type Namespace struct {
	TenantID    uuid.UUID
	Namespace   string
	PartitionID int16
}

// Grant is one claim of a partition: the partition and the generation the claim gave it. Every
// claim of a partition, by any process, bumps its generation, so a process's grant names one
// uninterrupted stretch of its ownership: a process that loses a partition and claims it back holds
// a new grant, and the fence refuses work decided under the old one.
type Grant struct {
	PartitionID int16
	Generation  int64
}

// SchedulerRepository is the scheduling layer's database access to everything about partitions:
// the process heartbeat, partition claims, namespace placement and chunk rolling.
type SchedulerRepository interface {
	// HeartbeatProcess registers the process on its first call and keeps it live for another ttl on
	// each later one. Dispatchers call it; a scheduler's heartbeat is its ClaimPartitions.
	HeartbeatProcess(ctx context.Context, processID uuid.UUID, kind sqlcv2.V2ProcessKind, ttl time.Duration) error
	// DeleteProcess removes the process's row on shutdown. Partitions it still owns become unowned.
	DeleteProcess(ctx context.Context, processID uuid.UUID) error

	// ClaimPartitions renews this scheduler's lease for ttl, takes its fair share of unowned
	// partitions and returns everything it owns afterwards, ordered by partition, in one
	// statement. It is a scheduler's only lease renewal: a scheduler counts toward the fair share
	// only while its claims succeed.
	ClaimPartitions(ctx context.Context, processID uuid.UUID, ttl time.Duration) ([]Grant, error)
	// ReleasePartitions hands back every partition the process owns, so that another scheduler can
	// claim them without waiting for the lease to expire.
	ReleasePartitions(ctx context.Context, processID uuid.UUID) error
	// ReleaseSomePartitions hands the given partitions back: the cooperative half of rebalancing.
	ReleaseSomePartitions(ctx context.Context, processID uuid.UUID, partitionIDs []int16) error
	// FairShare is how many partitions one live scheduler should own.
	FairShare(ctx context.Context, partitions int) (int, error)

	// PlaceTenants places the default namespace of every v2 tenant that has none yet.
	PlaceTenants(ctx context.Context) error
	// ListNamespaces returns the namespaces placed on the given partitions.
	ListNamespaces(ctx context.Context, partitionIDs []int16) ([]Namespace, error)

	// Fence runs the ownership assertion on db, which fails with ErrNotOwner when the process no
	// longer holds the grant; a batch that acts for a partition runs it first.
	Fence(ctx context.Context, db sqlcv2.DBTX, grant Grant, processID uuid.UUID) error
}

type schedulerRepository struct {
	*sharedRepository
}

func newSchedulerRepository(shared *sharedRepository) SchedulerRepository {
	return &schedulerRepository{sharedRepository: shared}
}

func (r *schedulerRepository) HeartbeatProcess(ctx context.Context, processID uuid.UUID, kind sqlcv2.V2ProcessKind, ttl time.Duration) error {
	return r.queries.HeartbeatProcess(ctx, r.pool, sqlcv2.HeartbeatProcessParams{
		ProcessID: processID,
		Kind:      kind,
		Ttl:       interval(ttl),
	})
}

func (r *schedulerRepository) DeleteProcess(ctx context.Context, processID uuid.UUID) error {
	return r.queries.DeleteProcess(ctx, r.pool, processID)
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

	// the same rounding as v2_claim_partitions
	return (partitions + int(live) - 1) / int(live), nil
}

func (r *schedulerRepository) PlaceTenants(ctx context.Context) error {
	tenants, err := r.queries.ListUnplacedTenants(ctx, r.pool, DefaultNamespace)

	if err != nil {
		return err
	}

	var errs []error

	// a tenant that cannot be placed does not hold up the others
	for _, tenantID := range tenants {
		if _, err := r.queries.AssignNamespace(ctx, r.pool, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: DefaultNamespace}); err != nil {
			errs = append(errs, fmt.Errorf("could not place tenant %s: %w", tenantID, err))
		}
	}

	return errors.Join(errs...)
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

// ErrNotOwner is the fence's answer when another process owns the partition.
var ErrNotOwner = errors.New("process does not own the partition")

// notOwnerErrCode is the ERRCODE v2_assert_partition_owner raises with.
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
