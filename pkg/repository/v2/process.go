package v2

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// TickIfAnyTenant runs f now and then every interval until ctx ends. It is the loop of every v2
// process: on a tick with no tenant on v2 it skips f (see TenantRepository.Any).
func TickIfAnyTenant(ctx context.Context, tenants TenantRepository, interval time.Duration, f func(context.Context)) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		if tenants.Any(ctx) {
			f(ctx)
		}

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
	processes SchedulerRepository
	processID uuid.UUID
	kind      sqlcv2.V2ProcessKind

	// registered is set once the row exists; only then is there anything to delete
	registered atomic.Bool
}

func NewProcessRegistration(processes SchedulerRepository, processID uuid.UUID, kind sqlcv2.V2ProcessKind) *ProcessRegistration {
	return &ProcessRegistration{processes: processes, processID: processID, kind: kind}
}

// Heartbeat registers the process on its first call and keeps it live for another ttl on each
// later one.
func (r *ProcessRegistration) Heartbeat(ctx context.Context, ttl time.Duration) error {
	if err := r.processes.HeartbeatProcess(ctx, r.processID, r.kind, ttl); err != nil {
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

	return r.processes.DeleteProcess(ctx, r.processID)
}
