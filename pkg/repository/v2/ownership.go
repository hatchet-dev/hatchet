package v2

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// Namespace is one (tenant, namespace) and the partition it is placed on.
type Namespace struct {
	TenantID    uuid.UUID
	Namespace   string
	PartitionID int16
}

// RollPolicy is the engine's chunking configuration (not schema, see v2_partition).
type RollPolicy struct {
	// MaxRows rolls a chunk once this many event ids were handed out since it opened.
	MaxRows int64
	// MaxAge rolls a non-empty chunk older than this; zero disables it.
	MaxAge time.Duration
	// SealGrace is how long a closing chunk may still receive late commits.
	SealGrace time.Duration
}

// SchedulerRepository is the scheduling layer's database access to everything about partitions:
// the process heartbeat, partition claims, namespace placement and chunk rolling.
type SchedulerRepository interface {
	HeartbeatProcess(ctx context.Context, processID uuid.UUID, kind sqlcv2.V2ProcessKind, ttl time.Duration) error
	DeleteProcess(ctx context.Context, processID uuid.UUID) error

	// ClaimPartitions takes this process's fair share of unowned partitions and returns
	// everything it owns afterwards.
	ClaimPartitions(ctx context.Context, processID uuid.UUID) ([]int16, error)
	ReleasePartitions(ctx context.Context, processID uuid.UUID) error
	// ReleaseSomePartitions hands the given partitions back: the cooperative half of rebalancing.
	ReleaseSomePartitions(ctx context.Context, processID uuid.UUID, partitionIDs []int16) error
	// FairShare is how many partitions one live scheduler should own.
	FairShare(ctx context.Context, partitions int) (int, error)

	// PlaceTenants places the default namespace of every v2 tenant that has none yet.
	PlaceTenants(ctx context.Context) error
	ListNamespaces(ctx context.Context, partitionIDs []int16) ([]Namespace, error)

	// Fence runs the ownership assertion on db, which fails when the process no longer owns the
	// partition; a batch that acts for a partition runs it first.
	Fence(ctx context.Context, db sqlcv2.DBTX, partitionID int16, processID uuid.UUID) error

	// RollChunks applies the roll policy to the partitions and seals chunks past their grace.
	RollChunks(ctx context.Context, partitionIDs []int16, policy RollPolicy) (rolled int, err error)
	// EnsureFinalizedPartitions creates the finalized view's daily partitions around today.
	EnsureFinalizedPartitions(ctx context.Context) error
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

func (r *schedulerRepository) ClaimPartitions(ctx context.Context, processID uuid.UUID) ([]int16, error) {
	if _, err := r.queries.ClaimPartitions(ctx, r.pool, processID); err != nil {
		return nil, fmt.Errorf("could not claim partitions: %w", err)
	}

	owned, err := r.queries.ListOwnedPartitions(ctx, r.pool, processID)

	if err != nil {
		return nil, err
	}

	ids := make([]int16, len(owned))

	for i, p := range owned {
		ids[i] = p.ID
	}

	return ids, nil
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

	for _, tenantID := range tenants {
		if _, err := r.queries.AssignNamespace(ctx, r.pool, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: DefaultNamespace}); err != nil {
			return fmt.Errorf("could not place tenant %s: %w", tenantID, err)
		}
	}

	return nil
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

func (r *schedulerRepository) Fence(ctx context.Context, db sqlcv2.DBTX, partitionID int16, processID uuid.UUID) error {
	var err error

	res := r.queries.AssertPartitionOwner(ctx, db, []sqlcv2.AssertPartitionOwnerParams{{PartitionID: partitionID, ProcessID: processID}})
	res.Exec(func(_ int, e error) { err = e })

	if closeErr := res.Close(); err == nil {
		err = closeErr
	}

	return err
}

func (r *schedulerRepository) RollChunks(ctx context.Context, partitionIDs []int16, policy RollPolicy) (int, error) {
	rolled := 0

	for _, partitionID := range partitionIDs {
		open, err := r.queries.GetOpenChunk(ctx, r.pool, partitionID)

		if err != nil {
			return rolled, fmt.Errorf("could not read open chunk of partition %d: %w", partitionID, err)
		}

		// the sequence name is derived from the partition id, never from input
		var lastValue int64

		err = r.pool.QueryRow(ctx, fmt.Sprintf("SELECT last_value FROM %s", sqlcv2.EventSequenceName(partitionID))).Scan(&lastValue)

		if err != nil {
			return rolled, fmt.Errorf("could not read event sequence of partition %d: %w", partitionID, err)
		}

		var used int64

		if open.FirstEventID.Valid {
			used = lastValue - open.FirstEventID.Int64
		}

		// never roll an empty chunk
		if used <= 0 {
			continue
		}

		tooBig := policy.MaxRows > 0 && used >= policy.MaxRows
		tooOld := policy.MaxAge > 0 && open.OpenedAt.Valid && time.Since(open.OpenedAt.Time) >= policy.MaxAge

		if !tooBig && !tooOld {
			continue
		}

		if _, err := r.queries.ActivateNextChunk(ctx, r.pool, partitionID); err != nil {
			return rolled, fmt.Errorf("could not roll partition %d: %w", partitionID, err)
		}

		rolled++
	}

	if _, err := r.queries.SealChunks(ctx, r.pool, sqlcv2.SealChunksParams{PartitionIds: partitionIDs, Grace: interval(policy.SealGrace)}); err != nil {
		return rolled, fmt.Errorf("could not seal chunks: %w", err)
	}

	return rolled, nil
}

func (r *schedulerRepository) EnsureFinalizedPartitions(ctx context.Context) error {
	today := time.Now().UTC().Truncate(24 * time.Hour)

	for d := -1; d <= 2; d++ {
		day := today.AddDate(0, 0, d)

		if _, err := r.queries.CreateFinalizedPartition(ctx, r.pool, pgtype.Date{Time: day, Valid: true}); err != nil {
			return fmt.Errorf("could not create finalized view partition for %s: %w", day.Format(time.DateOnly), err)
		}
	}

	return nil
}
