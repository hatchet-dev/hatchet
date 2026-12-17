package v2

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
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

	op, timeoutAt := r.refreshTimeoutOp(ctx, place, taskID, attempt, increment)

	// a refusal (final, or no longer on the attempt) comes back as is: IsTaskNotActive
	if err := r.one(ctx, tenantID, place, op); err != nil {
		return time.Time{}, fmt.Errorf("could not refresh the timeout of task %s: %w", taskID, err)
	}

	if *timeoutAt == nil {
		return time.Time{}, ErrNoTimeout
	}

	return **timeoutAt, nil
}
