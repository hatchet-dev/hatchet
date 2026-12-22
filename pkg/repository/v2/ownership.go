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

type Namespace struct {
	TenantID    uuid.UUID
	Namespace   string
	PartitionID int16
}

// ChunkPolicy controls when an open event-log chunk rolls over and when a closing chunk is sealed.
type ChunkPolicy struct {
	// MaxRows closes an open chunk once this many event IDs have been allocated since it opened. Zero or negative disables it.
	MaxRows int64
	// MaxAge closes a non-empty chunk once it is this old. Zero disables it.
	MaxAge time.Duration
	// SealGrace is how long a closing chunk stays writable before sealing, measured from the start
	// of the closing transaction. Inserts after sealing fail with SQLSTATE V2C01.
	SealGrace time.Duration
}

// Grant identifies one uninterrupted ownership term of a partition. Every claim increments
// Generation, so regaining a lost partition produces a new Grant and invalidates older ones.
type Grant struct {
	PartitionID int16
	Generation  int64
}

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

	// CloseAndSealChunks rolls over open chunks past policy (each close fenced on grant) and seals
	// closing chunks past SealGrace, continuing across partitions if one fails.
	CloseAndSealChunks(ctx context.Context, processID uuid.UUID, grants []Grant, policy ChunkPolicy) (closed int, err error)
	// OldestClosingChunkAge returns the age of the oldest CLOSING chunk across all partitions, or zero if none.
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

func (r *schedulerRepository) CloseAndSealChunks(ctx context.Context, processID uuid.UUID, grants []Grant, policy ChunkPolicy) (int, error) {
	closed := 0
	partitionIDs := make([]int16, len(grants))

	var errs []error

	// Continue on error so one failing partition does not block closing or sealing others.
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

	return closed, errors.Join(errs...)
}

// sealChunks seals one partition per statement so a lock timeout on one partition does not roll back others.
func (r *schedulerRepository) sealChunks(ctx context.Context, partitionIDs []int16, grace time.Duration) error {
	var errs []error

	for _, partitionID := range partitionIDs {
		if _, err := r.queries.SealChunks(ctx, r.pool, sqlcv2.SealChunksParams{PartitionIds: []int16{partitionID}, Grace: interval(grace)}); err != nil {
			errs = append(errs, fmt.Errorf("could not seal chunks of partition %d: %w", partitionID, err))
		}
	}

	return errors.Join(errs...)
}

// closeChunkIfDue rolls over a partition's open chunk when it exceeds policy.
// The check and activation share one fenced transaction so a former owner cannot roll over a chunk after losing the partition.
func (r *schedulerRepository) closeChunkIfDue(ctx context.Context, processID uuid.UUID, grant Grant, policy ChunkPolicy) (bool, error) {
	partitionID := grant.PartitionID

	tx, err := r.pool.Begin(ctx)

	if err != nil {
		return false, err
	}

	defer tx.Rollback(context.Background()) // nolint: errcheck

	// Partition changed hands since grants were snapshotted; skip without error.
	if err := r.Fence(ctx, tx, grant, processID); errors.Is(err, ErrNotOwner) {
		return false, nil
	} else if err != nil {
		return false, err
	}

	open, err := r.queries.GetOpenChunk(ctx, tx, partitionID)

	if err != nil {
		return false, fmt.Errorf("could not read open chunk of partition %d: %w", partitionID, err)
	}

	// Sequence name comes from an int16 partition ID, not user input.
	var lastValue int64

	err = tx.QueryRow(ctx, fmt.Sprintf("SELECT last_value FROM %s", sqlcv2.EventSequenceName(partitionID))).Scan(&lastValue)

	if err != nil {
		return false, fmt.Errorf("could not read event sequence of partition %d: %w", partitionID, err)
	}

	var used int64

	if open.FirstEventID.Valid {
		used = lastValue - open.FirstEventID.Int64
	}

	// Never close an empty chunk.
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
