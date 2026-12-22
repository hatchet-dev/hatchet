package v2

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// ProcessRepository manages liveness rows in v2_process.
type ProcessRepository interface {
	// Heartbeat upserts the process row and extends its lease by ttl.
	// Schedulers renew via ClaimPartitions instead of calling this directly.
	Heartbeat(ctx context.Context, processID uuid.UUID, kind sqlcv2.V2ProcessKind, ttl time.Duration) error
	// Delete removes the process row; any partitions it owned become unowned via ON DELETE SET NULL.
	Delete(ctx context.Context, processID uuid.UUID) error
	// DeleteExpired deletes process rows expired for at least expiredFor on the database clock
	// and returns the count removed. Returns ErrPartitionLocked if an owned partition row is locked.
	DeleteExpired(ctx context.Context, expiredFor time.Duration) (int, error)
}

// TickIfAnyTenant waits for the first tenant on v2 (see TenantRepository.Any), then runs f at once
// and every interval until ctx ends. It is the loop of every v2 process.
func TickIfAnyTenant(ctx context.Context, tenants TenantRepository, interval time.Duration, f func(context.Context)) {
	for !tenants.Any(ctx) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(optInPollInterval):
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

// ProcessRegistration is one process's identity and its v2_process row. A scheduler registers and
// renews the row through ClaimPartitions, other processes through Heartbeat.
type ProcessRegistration struct {
	processes ProcessRepository
	processID uuid.UUID
	kind      sqlcv2.V2ProcessKind
}

func NewProcessRegistration(processes ProcessRepository, kind sqlcv2.V2ProcessKind) *ProcessRegistration {
	return &ProcessRegistration{processes: processes, processID: uuid.New(), kind: kind}
}

func (r *ProcessRegistration) ID() uuid.UUID {
	return r.processID
}

func (r *ProcessRegistration) Heartbeat(ctx context.Context, ttl time.Duration) error {
	return r.processes.Heartbeat(ctx, r.processID, r.kind, ttl)
}

// Delete removes the process row, if there is one.
func (r *ProcessRegistration) Delete(ctx context.Context) error {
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

// ErrPartitionLocked is returned by DeleteExpired when a partition row owned by an expired process
// is locked; v2_delete_expired_processes uses NOWAIT so callers can retry next tick.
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
