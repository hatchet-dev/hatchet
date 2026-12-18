package v2

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// Namespace is one (tenant, namespace) and the partition it is placed on.
type Namespace struct {
	// ID is the namespace's surrogate (v2_tenant_namespace.id), which its events carry
	ID          int64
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
	// SealGrace is how long a rolled chunk stays open to late inserts, counted from the start of the
	// roll's transaction: a roll that waited on a lock leaves writers that much less. An insert
	// after the seal fails with V2C01.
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

// SchedulerRepository is the scheduling layer's database access to everything about partitions
// (the process heartbeat, partition claims, namespace placement and chunk rolling), to the cursor
// reads of its namespaces' logs and to the events of the scheduler's own decisions (scheduler.go).
// Events that a user or a worker causes are written by the ViewController.
type SchedulerRepository interface {
	// HeartbeatProcess registers the process on its first call and keeps it live for another ttl on
	// each later one. Dispatchers call it; a scheduler's heartbeat is its ClaimPartitions.
	HeartbeatProcess(ctx context.Context, processID uuid.UUID, kind sqlcv2.V2ProcessKind, ttl time.Duration) error
	// DeleteProcess removes the process's row on shutdown. Partitions it still owns become unowned.
	DeleteProcess(ctx context.Context, processID uuid.UUID) error
	// DeleteExpiredProcesses removes the rows of processes whose lease expired before the cutoff
	// (crashed processes; a graceful stop deletes its own row) and returns how many it removed.
	// Partitions they still owned become unowned.
	DeleteExpiredProcesses(ctx context.Context, expiredBefore time.Time) (int, error)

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
	// ListAllNamespaces is every active namespace on every partition.
	ListAllNamespaces(ctx context.Context) ([]Namespace, error)

	// LoadSnapshot is the owner's start: the horizon, each namespace's predecessor checkpoint and
	// the views of the namespaces, in one repeatable-read transaction. Of the waits on sleeps alone
	// it reads those with a sleep due before waitsUntil.
	LoadSnapshot(ctx context.Context, partitionID int16, namespaces []Namespace, waitsUntil time.Time) (*PartitionSnapshot, error)
	// ListWaitsDue reads every condition of the namespace's waits with a sleep due in [from, until).
	ListWaitsDue(ctx context.Context, ns Namespace, from, until time.Time) ([]*sqlcv2.ListWaitsDueRow, error)
	// PollNamespaces is one poll of the owner's reader on a partition: the cursor reads of every
	// namespace it serves there, in one batch, in the order the safe rule needs.
	PollNamespaces(ctx context.Context, partitionID int16, chunks []int64, cursors []NamespaceCursor, page int32) (*PollResult, error)
	// FetchNamespaceEvents reads the rows a poll's window re-read found and no wake-up delivered, by
	// namespace, in one batch; the rows come back by namespace in id order.
	FetchNamespaceEvents(ctx context.Context, want map[int64][]EventPos) (map[int64][]EventRow, error)

	// RegisterConsumer inserts the process's row of the given role for the namespace (the OLAP
	// writer's CONSUMER row; the scheduler's PRIMARY rows go in with its first checkpoint).
	// Checkpoint moves each namespace's PRIMARY row of the process to its own applied position,
	// inserting the rows of the new ones first, in one batch fenced on the grant (ErrNotOwner when
	// the fence or the function refuses); DeleteDeadConsumers removes the PRIMARY and STANDBY rows
	// of expired processes on the partitions, and DeleteConsumers the process's own rows on the
	// partitions it releases.
	RegisterConsumer(ctx context.Context, ns Namespace, processID uuid.UUID, role sqlcv2.V2ConsumerRole) error
	Checkpoint(ctx context.Context, grant Grant, positions []NamespacePosition, processID uuid.UUID) error
	// CheckpointFollower moves a STANDBY or OLAP consumer's rows: plain updates, the process is the
	// only writer of its own rows and owns no partition to fence on.
	CheckpointFollower(ctx context.Context, positions []NamespacePosition, processID uuid.UUID) error
	DeleteDeadConsumers(ctx context.Context, partitionIDs []int16) error
	DeleteConsumers(ctx context.Context, partitionIDs []int16, processID uuid.UUID) error

	// The OLAP writer's side of the consumer model (05-olap.md): ListLiveProcesses is the live
	// processes of a kind in id order, which the writers divide the namespaces by; LoadFollowerStart
	// is the horizon, the oldest retained position and each namespace's OLAP checkpoint on a
	// partition, in one repeatable-read transaction; ListRetainedChunks is the chunks whose Postgres
	// copy may hold an event above a position; DeleteDeadOLAPConsumers removes the CONSUMER rows of
	// expired processes for the namespaces this writer has checkpointed; ReadEventBodies reads the
	// bodies of the given events by primary key, in one batch.
	ListLiveProcesses(ctx context.Context, kind sqlcv2.V2ProcessKind) ([]uuid.UUID, error)
	LoadFollowerStart(ctx context.Context, partitionID int16) (*PartitionSnapshot, error)
	ListRetainedChunks(ctx context.Context, partitionID int16, afterID int64) ([]int64, error)
	DeleteDeadOLAPConsumers(ctx context.Context, tenantNamespaceIDs []int64) error
	ReadEventBodies(ctx context.Context, refs []EventRef) (map[int64][]byte, error)
	// SweepInactiveWorkers deletes one batch (at most batch rows, oldest first) of the partition's
	// worker rows that went down before cutoff, behind the grant's fence, and returns how many it
	// deleted. It never waits on a worker row lock (SKIP LOCKED); only the fence can wait.
	SweepInactiveWorkers(ctx context.Context, grant Grant, processID uuid.UUID, cutoff time.Time, batch int32) (int, error)

	// WriteDecisions writes one pass of a namespace's decisions in one fenced batch and pushes what
	// it wrote to the dispatchers; Push sends dispatch messages whose events are already committed.
	WriteDecisions(ctx context.Context, pass PassContext, d Decisions) (Written, error)
	// WriteDecisionsMany writes the passes of several namespaces of one partition as one fenced
	// write and returns what each wrote, in order; an error means none of them wrote anything.
	WriteDecisionsMany(ctx context.Context, writes []PassWrite) ([]Written, error)
	Push(ctx context.Context, processID, tenantID uuid.UUID, msgs []*DispatchMessage)

	// Fence runs the ownership assertion on db, which fails with ErrNotOwner when the process no
	// longer holds the grant; a batch that acts for a partition runs it first.
	Fence(ctx context.Context, db sqlcv2.DBTX, grant Grant, processID uuid.UUID) error

	// RollChunks applies the roll policy to the partitions this process holds and seals chunks
	// past their grace. Each roll is fenced on the process's grant.
	RollChunks(ctx context.Context, processID uuid.UUID, grants []Grant, policy RollPolicy) (rolled int, err error)
	// OldestClosingChunkAge is how long the oldest CLOSING chunk of any partition has waited for its
	// seal; zero when there is none.
	OldestClosingChunkAge(ctx context.Context) (time.Duration, error)
	// EnsureFinalizedPartitions creates the finalized view's daily partitions around today.
	EnsureFinalizedPartitions(ctx context.Context) error
}

type schedulerRepository struct {
	*sharedRepository
	log EventLog
	// views writes what the pass writes as a worker's report would: cancels, and DAG runs' steps
	views  *viewController
	pubsub msgqueue.PubSub
	// tailPool, when set, is the pool the cursor reads run on (WithTailPool)
	tailPool *pgxpool.Pool
	// writePool is the pool the pass writes run on (WithPassWritePool), the shared one by default
	writePool *pgxpool.Pool
	// pushers are the dispatch pushers by process (push)
	pushers sync.Map
}

func newSchedulerRepository(shared *sharedRepository, log EventLog, views *viewController, pubsub msgqueue.PubSub, writePool *pgxpool.Pool) SchedulerRepository {
	if writePool == nil {
		writePool = shared.pool
	}

	return &schedulerRepository{sharedRepository: shared, log: log, views: views, pubsub: pubsub, writePool: writePool}
}

// tail is the pool the cursor reads run on: the tail pool when there is one (WithTailPool), else
// the shared pool.
func (r *schedulerRepository) tail() sqlcv2.DBTX {
	if r.tailPool != nil {
		return r.tailPool
	}

	return r.pool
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

// ErrSweepContended is DeleteExpiredProcesses giving up for this tick: a partition row the delete's
// cascade would touch is held by someone else (the expired owner's last batch, a claim, a roll,
// another sweep), and the sweep never waits for a lock (v2_delete_expired_processes, NOWAIT).
var ErrSweepContended = errors.New("a partition the sweep needs is locked")

func (r *schedulerRepository) DeleteExpiredProcesses(ctx context.Context, expiredBefore time.Time) (int, error) {
	deleted, err := r.queries.DeleteExpiredProcesses(ctx, r.pool, pgtype.Timestamptz{Time: expiredBefore, Valid: true})

	if err != nil {
		var pgErr *pgconn.PgError

		if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
			return 0, ErrSweepContended
		}

		return 0, err
	}

	return int(deleted), nil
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
		res[i] = Namespace{ID: row.ID, TenantID: row.TenantID, Namespace: row.Namespace, PartitionID: row.PartitionID}
	}

	return res, nil
}

func (r *schedulerRepository) ListAllNamespaces(ctx context.Context) ([]Namespace, error) {
	rows, err := r.queries.ListTenantPartitions(ctx, r.pool)

	if err != nil {
		return nil, err
	}

	res := make([]Namespace, 0, len(rows))

	for _, row := range rows {
		if row.State != sqlcv2.V2NamespaceStateACTIVE {
			continue
		}

		res = append(res, Namespace{ID: row.ID, TenantID: row.TenantID, Namespace: row.Namespace, PartitionID: row.PartitionID})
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

	return fenceErr(err, grant)
}

// queueFence queues the ownership assertion as the first statement of a pipeline. The assertion
// locks the partition row FOR SHARE, which also assigns the batch its xid ahead of its first
// nextval (tail POC A.5). The returned read reports ErrNotOwner when it refused.
func (r *schedulerRepository) queueFence(ctx context.Context, p *Pipeline, grant Grant, processID uuid.UUID) func() error {
	res := r.queries.AssertPartitionOwner(ctx, p.DB(), []sqlcv2.AssertPartitionOwnerParams{{PartitionID: grant.PartitionID, ProcessID: processID, Generation: grant.Generation}})

	return func() error {
		var err error
		res.Exec(func(_ int, e error) { err = e })

		return fenceErr(err, grant)
	}
}

func fenceErr(err error, grant Grant) error {
	var pgErr *pgconn.PgError

	if errors.As(err, &pgErr) && pgErr.Code == notOwnerErrCode {
		return fmt.Errorf("%w: partition %d generation %d", ErrNotOwner, grant.PartitionID, grant.Generation)
	}

	return err
}

func (r *schedulerRepository) RollChunks(ctx context.Context, processID uuid.UUID, grants []Grant, policy RollPolicy) (int, error) {
	rolled := 0
	partitionIDs := make([]int16, len(grants))

	var errs []error

	// a partition that cannot be rolled does not hold up the others, nor the seal
	for i, grant := range grants {
		partitionIDs[i] = grant.PartitionID

		didRoll, err := r.rollPartition(ctx, processID, grant, policy)

		if err != nil {
			errs = append(errs, err)
			continue
		}

		if didRoll {
			rolled++
		}
	}

	errs = append(errs, r.sealChunks(ctx, partitionIDs, policy.SealGrace))

	// the expired idempotency keys of the tenants on these partitions (v1 evicts them per tenant
	// from the task controller); a claim reclaims an expired row itself, this bounds the table
	if err := r.queries.EvictExpiredIdempotencyKeys(ctx, r.pool, partitionIDs); err != nil {
		errs = append(errs, fmt.Errorf("could not evict expired idempotency keys: %w", err))
	}

	return rolled, errors.Join(errs...)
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

// rollPartition activates the partition's next chunk when the open one is past the policy. The
// decision and the activation share one transaction fenced on ownership, so a partition this
// process has just released cannot be rolled by it under its new owner.
func (r *schedulerRepository) rollPartition(ctx context.Context, processID uuid.UUID, grant Grant, policy RollPolicy) (bool, error) {
	partitionID := grant.PartitionID

	tx, err := r.pool.Begin(ctx)

	if err != nil {
		return false, err
	}

	defer tx.Rollback(context.Background()) // nolint: errcheck

	// a partition that changed hands since the tick began is its new owner's to roll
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

	// never roll an empty chunk
	if used <= 0 {
		return false, nil
	}

	tooBig := policy.MaxRows > 0 && used >= policy.MaxRows
	tooOld := policy.MaxAge > 0 && open.OpenedAt.Valid && time.Since(open.OpenedAt.Time) >= policy.MaxAge

	if !tooBig && !tooOld {
		return false, nil
	}

	if _, err := r.queries.ActivateNextChunk(ctx, tx, partitionID); err != nil {
		return false, fmt.Errorf("could not roll partition %d: %w", partitionID, err)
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

func (r *schedulerRepository) EnsureFinalizedPartitions(ctx context.Context) error {
	today := time.Now().UTC().Truncate(24 * time.Hour)

	for d := -1; d <= 2; d++ {
		day := today.AddDate(0, 0, d)

		if _, err := r.queries.CreateFinalizedPartition(ctx, r.pool, pgtype.Date{Time: day, Valid: true}); err != nil {
			return fmt.Errorf("could not create finalized view partition for %s: %w", day.Format(time.DateOnly), err)
		}

		// the OLAP read tables' partitions (05b-olap-core.md) live by the same calendar
		if _, err := r.queries.CreateOLAPPartitions(ctx, r.pool, pgtype.Date{Time: day, Valid: true}); err != nil {
			return fmt.Errorf("could not create the OLAP partitions for %s: %w", day.Format(time.DateOnly), err)
		}
	}

	return nil
}
