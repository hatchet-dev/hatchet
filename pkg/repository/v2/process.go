package v2

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// ProcessRepository is the database access to v2_process: the row a v2 process of any kind
// (scheduler, dispatcher) keeps live while it runs, and that its lease is read from.
type ProcessRepository interface {
	// Heartbeat registers the process on its first call and keeps it live for another ttl on each
	// later one. Dispatchers call it; a scheduler's heartbeat is its ClaimPartitions.
	Heartbeat(ctx context.Context, processID uuid.UUID, kind sqlcv2.V2ProcessKind, ttl time.Duration) error
	// Delete removes the process's row on shutdown. Partitions it still owns become unowned.
	Delete(ctx context.Context, processID uuid.UUID) error
	// DeleteExpired removes the rows of processes whose lease has been expired for at least
	// expiredFor on the database clock (crashed processes; a graceful stop deletes its own row) and
	// returns how many it removed. Partitions they still owned become unowned.
	DeleteExpired(ctx context.Context, expiredFor time.Duration) (int, error)
}

// TickIfAnyTenant waits for the first tenant on v2 (see TenantRepository.Any), then runs f at once
// and every interval until ctx ends. It is the loop of every v2 process.
func TickIfAnyTenant(ctx context.Context, tenants TenantRepository, interval time.Duration, f func(context.Context)) {
	for !tenants.Any() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(tenantRefreshInterval):
		}
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		f(ctx)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// ProcessRegistration is one process's own row in v2_process. The process calls Heartbeat from the
// loop that does its work, so a loop that stops lets the row expire, and Delete when it shuts down.
type ProcessRegistration struct {
	processes ProcessRepository
	processID uuid.UUID
	kind      sqlcv2.V2ProcessKind

	// registered is set once the row exists; only then is there anything to delete
	registered atomic.Bool
}

func NewProcessRegistration(processes ProcessRepository, processID uuid.UUID, kind sqlcv2.V2ProcessKind) *ProcessRegistration {
	return &ProcessRegistration{processes: processes, processID: processID, kind: kind}
}

// Heartbeat registers the process on its first call and keeps it live for another ttl on each
// later one.
func (r *ProcessRegistration) Heartbeat(ctx context.Context, ttl time.Duration) error {
	if err := r.processes.Heartbeat(ctx, r.processID, r.kind, ttl); err != nil {
		return err
	}

	r.registered.Store(true)

	return nil
}

// Delete removes the row. A process that never registered (no v2 tenant) has no row, and Delete
// then runs no query.
func (r *ProcessRegistration) Delete(ctx context.Context) error {
	if !r.registered.Load() {
		return nil
	}

	return r.processes.Delete(ctx, r.processID)
}

type processRepository struct {
	*sharedRepository
}

func newProcessRepository(shared *sharedRepository) ProcessRepository {
	return &processRepository{sharedRepository: shared}
}

func (r *processRepository) Heartbeat(ctx context.Context, processID uuid.UUID, kind sqlcv2.V2ProcessKind, ttl time.Duration) error {
	return r.queries.HeartbeatProcess(ctx, r.pool, sqlcv2.HeartbeatProcessParams{
		ProcessID: processID,
		Kind:      kind,
		Ttl:       interval(ttl),
	})
}

func (r *processRepository) Delete(ctx context.Context, processID uuid.UUID) error {
	return r.queries.DeleteProcess(ctx, r.pool, processID)
}

// ErrPartitionLocked is DeleteExpired giving up for this tick: a partition row the delete's cascade
// would touch is held by someone else (the expired owner's last batch, a claim, a chunk close,
// another delete), and the delete never waits for a lock (v2_delete_expired_processes, NOWAIT).
var ErrPartitionLocked = errors.New("a partition an expired process owns is locked")

func (r *processRepository) DeleteExpired(ctx context.Context, expiredFor time.Duration) (int, error) {
	deleted, err := r.queries.DeleteExpiredProcesses(ctx, r.pool, interval(expiredFor))

	if err != nil {
		var pgErr *pgconn.PgError

		if errors.As(err, &pgErr) && pgErr.Code == "55P03" {
			return 0, ErrPartitionLocked
		}

		return 0, err
	}

	return int(deleted), nil
}
