package v2

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// Namespace is one (tenant, namespace) and the partition it is placed on.
type Namespace struct {
	TenantID    uuid.UUID
	Namespace   string
	PartitionID int16
}

// ChunkPolicy is the engine's chunking configuration (not schema, see v2_partition): when a
// partition's open chunk is closed, which opens the next one, and when a closed chunk is sealed.
type ChunkPolicy struct {
	// MaxRows closes a chunk once this many event ids were handed out since it opened.
	MaxRows int64
	// MaxAge closes a non-empty chunk older than this; zero disables it.
	MaxAge time.Duration
	// SealGrace is how long a closed chunk still takes late inserts, counted from the start of the
	// transaction that closed it: a close that waited on a lock leaves writers that much less. An
	// insert after the seal fails with V2C01.
	SealGrace time.Duration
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
// partition claims, the namespaces placed on a partition, and closing and sealing chunks.
type SchedulerRepository interface {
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

	// ListNamespaces returns the namespaces placed on the given partitions.
	ListNamespaces(ctx context.Context, partitionIDs []int16) ([]Namespace, error)

	// Fence runs the ownership assertion on db, which fails with ErrNotOwner when the process no
	// longer holds the grant; a batch that acts for a partition runs it first.
	Fence(ctx context.Context, db sqlcv2.DBTX, grant Grant, processID uuid.UUID) error

	// CloseAndSealChunks applies the chunk policy to the partitions this process holds: it closes
	// each open chunk that is past the policy, which opens the next one, and seals closed chunks
	// past their grace. Each close is fenced on the process's grant.
	CloseAndSealChunks(ctx context.Context, processID uuid.UUID, grants []Grant, policy ChunkPolicy) (closed int, err error)
	// OldestClosingChunkAge is how long the oldest CLOSING chunk of any partition has waited for its
	// seal; zero when there is none.
	OldestClosingChunkAge(ctx context.Context) (time.Duration, error)
	// EnsureFinalizedRunPartitions creates the day partitions of the v2_finalized_runs table, from
	// yesterday to the day after tomorrow.
	EnsureFinalizedRunPartitions(ctx context.Context) error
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

	// the same rounding as v2_claim_partitions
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

func (r *schedulerRepository) CloseAndSealChunks(ctx context.Context, processID uuid.UUID, grants []Grant, policy ChunkPolicy) (int, error) {
	closed := 0
	partitionIDs := make([]int16, len(grants))

	var errs []error

	// a partition whose chunk cannot be closed does not hold up the others, nor the seal
	for i, grant := range grants {
		partitionIDs[i] = grant.PartitionID

		didClose, err := r.closeChunkIfDue(ctx, processID, grant, policy)

		if err != nil {
			errs = append(errs, err)
			continue
		}

		if didClose {
			closed++
		}
	}

	errs = append(errs, r.sealChunks(ctx, partitionIDs, policy.SealGrace))

	// the expired idempotency keys of the tenants on these partitions (v1 evicts them per tenant
	// from the task controller); a claim reclaims an expired row itself, this bounds the table
	if err := r.queries.EvictExpiredIdempotencyKeys(ctx, r.pool, partitionIDs); err != nil {
		errs = append(errs, fmt.Errorf("could not evict expired idempotency keys: %w", err))
	}

	return closed, errors.Join(errs...)
}

// sealChunks calls v2_seal_chunks once per partition. A lock timeout rolls back the seals
// for that partition. Later partitions wait for the timeout, then get their own transaction.
func (r *schedulerRepository) sealChunks(ctx context.Context, partitionIDs []int16, grace time.Duration) error {
	var errs []error

	for _, partitionID := range partitionIDs {
		if _, err := r.queries.SealChunks(ctx, r.pool, sqlcv2.SealChunksParams{PartitionIds: []int16{partitionID}, Grace: interval(grace)}); err != nil {
			errs = append(errs, fmt.Errorf("could not seal chunks of partition %d: %w", partitionID, err))
		}
	}

	return errors.Join(errs...)
}

// closeChunkIfDue closes the partition's open chunk when it is past the policy, by activating the
// next one. The decision and the activation share one transaction fenced on ownership, so this
// process cannot close a chunk of a partition it has just released to a new owner.
func (r *schedulerRepository) closeChunkIfDue(ctx context.Context, processID uuid.UUID, grant Grant, policy ChunkPolicy) (bool, error) {
	partitionID := grant.PartitionID

	tx, err := r.pool.Begin(ctx)

	if err != nil {
		return false, err
	}

	defer tx.Rollback(context.Background()) // nolint: errcheck

	// a partition that changed hands since the tick began is its new owner's to work on
	if err := r.Fence(ctx, tx, grant, processID); errors.Is(err, ErrNotOwner) {
		return false, nil
	} else if err != nil {
		return false, err
	}

	open, err := r.queries.GetOpenChunk(ctx, tx, partitionID)

	if err != nil {
		return false, fmt.Errorf("could not read open chunk of partition %d: %w", partitionID, err)
	}

	// the sequence name is derived from the partition id, never from input
	var lastValue int64

	err = tx.QueryRow(ctx, fmt.Sprintf("SELECT last_value FROM %s", sqlcv2.EventSequenceName(partitionID))).Scan(&lastValue)

	if err != nil {
		return false, fmt.Errorf("could not read event sequence of partition %d: %w", partitionID, err)
	}

	var used int64

	if open.FirstEventID.Valid {
		used = lastValue - open.FirstEventID.Int64
	}

	// never close an empty chunk
	if used <= 0 {
		return false, nil
	}

	tooBig := policy.MaxRows > 0 && used >= policy.MaxRows
	tooOld := policy.MaxAge > 0 && open.OpenedAt.Valid && time.Since(open.OpenedAt.Time) >= policy.MaxAge

	if !tooBig && !tooOld {
		return false, nil
	}

	if _, err := r.queries.ActivateNextChunk(ctx, tx, partitionID); err != nil {
		return false, fmt.Errorf("could not close the open chunk of partition %d: %w", partitionID, err)
	}

	return true, tx.Commit(ctx)
}

func (r *schedulerRepository) OldestClosingChunkAge(ctx context.Context) (time.Duration, error) {
	seconds, err := r.queries.OldestClosingChunkAge(ctx, r.pool)

	if err != nil {
		return 0, fmt.Errorf("could not read oldest closing chunk: %w", err)
	}

	return time.Duration(seconds * float64(time.Second)), nil
}

func (r *schedulerRepository) EnsureFinalizedRunPartitions(ctx context.Context) error {
	today := time.Now().UTC().Truncate(24 * time.Hour)

	for d := -1; d <= 2; d++ {
		day := today.AddDate(0, 0, d)

		if _, err := r.queries.CreateFinalizedRunPartition(ctx, r.pool, pgtype.Date{Time: day, Valid: true}); err != nil {
			return fmt.Errorf("could not create v2_finalized_runs partition for %s: %w", day.Format(time.DateOnly), err)
		}
	}

	return nil
}
