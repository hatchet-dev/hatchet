package v2

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// ErrNoTimeout: the task's attempt has no execution deadline to refresh.
var ErrNoTimeout = errors.New("the task has no execution timeout")

// RefreshTimeout moves the deadline of the task's running attempt on by increment, as v1 does, and
// returns the new deadline. The scheduler adds the same increment when it reads the event.
func (r *viewController) RefreshTimeout(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, attempt int32, increment time.Duration) (time.Time, error) {
	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return time.Time{}, err
	}

	p := NewPipeline()
	w := r.newWakeup(tenantID, place)

	r.queries.LockTask(ctx, p.DB(), []sqlcv2.LockTaskParams{{
		TenantID: tenantID,
		TaskID:   taskID,
		Statuses: []string{string(sqlcv2.V2RunActiveStatusASSIGNED), string(sqlcv2.V2RunActiveStatusRUNNING)},
		Attempt:  pgtype.Int4{Int32: attempt, Valid: true},
	}})

	if err := w.append(ctx, r.log, p, taskID, EventKindTaskTimeoutRefreshed, TimeoutRefreshedHeader{Attempt: attempt, Increment: increment, At: time.Now()}, nil); err != nil {
		return time.Time{}, err
	}

	res := r.queries.UpdateActiveTaskTimeoutRefreshed(ctx, p.DB(), []sqlcv2.UpdateActiveTaskTimeoutRefreshedParams{{
		IncrementSeconds: increment.Seconds(),
		EventSequence:    place.EventSequence,
		ChunkID:          place.ChunkID,
		ID:               taskID,
	}})

	if err := p.Send(ctx, r.pool); err != nil {
		return time.Time{}, err
	}

	// in queue order: the event comes before the update
	readErr := w.read()

	var timeoutAt *time.Time

	res.QueryRow(func(_ int, at pgtype.Timestamptz, err error) {
		if err != nil && !errors.Is(err, pgx.ErrNoRows) && readErr == nil {
			readErr = err
		}

		timeoutAt = timestamptzPtr(at)
	})

	if err := p.Close(); err != nil {
		// a refused lock (final, or no longer on the attempt) comes back as is: IsTaskNotActive
		return time.Time{}, fmt.Errorf("could not refresh the timeout of task %s: %w", taskID, err)
	}

	if readErr != nil {
		return time.Time{}, fmt.Errorf("could not refresh the timeout of task %s: %w", taskID, readErr)
	}

	w.publish(ctx)

	if timeoutAt == nil {
		return time.Time{}, ErrNoTimeout
	}

	return *timeoutAt, nil
}
