package v2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// FailTask ends a worker's failed attempt: the task is queued again on its next attempt while it
// has a retry left and the worker did not rule one out (retryable), else it is finalized as
// FAILED. retried reports which. attempt is the failed attempt.
func (r *viewController) FailTask(ctx context.Context, tenantID uuid.UUID, namespace string, opts FinalizeTaskOpts, attempt int32, retryable bool) (satisfied *SatisfiedEntry, retried bool, err error) {
	err = r.retryOnSealedChunk(ctx, func() error {
		ctx, span := telemetry.NewSpan(ctx, "v2-ingest-fail-task")
		defer span.End()

		place, err := r.partitions.Resolve(ctx, tenantID, namespace)

		if err != nil {
			return err
		}

		op, entry, retry, err := r.failOp(ctx, tenantID, place, opts, attempt, retryable)

		if err != nil {
			return err
		}

		// a refusal (already final, or not the worker's attempt) comes back as is: IsTaskNotActive
		if err := r.one(ctx, tenantID, place, op); err != nil {
			return fmt.Errorf("could not fail task %s: %w", opts.TaskID, err)
		}

		satisfied, retried = delivery(op, entry, opts), retry

		return nil
	})

	return satisfied, retried, err
}

// retryDue reports whether the task has a retry left, and when it may run: after the delay the
// worker asked for when it asked for one, else at once, or after v1's backoff of factor^n seconds
// for the n-th retry, capped at the version's maximum, when the version has a backoff.
func (r *viewController) retryDue(ctx context.Context, tenantID, taskID uuid.UUID, requested *time.Duration) (*time.Time, bool, error) {
	state, err := r.queries.GetTaskRetryState(ctx, r.pool, sqlcv2.GetTaskRetryStateParams{ID: taskID, TenantID: tenantID})

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// already final: the finalize that follows is refused the same way
			return nil, false, nil
		}

		return nil, false, err
	}

	cfg, err := r.configs.Get(ctx, state.TaskVersionID)

	if err != nil {
		return nil, false, err
	}

	if state.RetryCount >= cfg.Retries {
		return nil, false, nil
	}

	if requested != nil {
		at := time.Now().Add(max(*requested, 0))
		return &at, true, nil
	}

	if cfg.RetryBackoffFactor == nil {
		return nil, true, nil
	}

	maxBackoff := 24 * time.Hour

	if cfg.RetryMaxBackoff != nil {
		maxBackoff = *cfg.RetryMaxBackoff
	}

	n := float64(state.RetryCount + 1)
	delay := maxBackoff

	if seconds := math.Pow(*cfg.RetryBackoffFactor, n); seconds < maxBackoff.Seconds() {
		delay = time.Duration(seconds * float64(time.Second))
	}

	at := time.Now().Add(delay)

	return &at, true, nil
}
