package v2

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// FailTask ends a worker's failed attempt: the task is queued again on its next attempt while it
// has a retry left and the worker did not rule one out (retryable), else it is finalized as
// FAILED. retried reports which. attempt is the failed attempt.
func (r *viewController) FailTask(ctx context.Context, tenantID uuid.UUID, namespace string, opts FinalizeTaskOpts, attempt int32, retryable bool) (satisfied *SatisfiedEntry, retried bool, err error) {
	if retryable {
		retryAt, ok, err := r.retryDue(ctx, tenantID, opts.TaskID, opts.RetryAfter)

		if err != nil {
			return nil, false, err
		}

		if ok {
			return nil, true, r.retry(ctx, tenantID, namespace, opts, attempt, retryAt)
		}
	}

	satisfied, err = r.FinalizeTask(ctx, tenantID, namespace, opts)

	return satisfied, false, err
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

// retry writes a failed attempt's TASK_REQUEUED and queues the task again, guarded like a final
// report: only the attempt that failed can retry the task.
func (r *viewController) retry(ctx context.Context, tenantID uuid.UUID, namespace string, opts FinalizeTaskOpts, attempt int32, retryAt *time.Time) error {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-retry-task")
	defer span.End()

	if opts.ErrorMessage != nil && strings.ContainsRune(*opts.ErrorMessage, 0) {
		msg := strings.ReplaceAll(*opts.ErrorMessage, "\x00", "")
		opts.ErrorMessage = &msg
	}

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	p := NewPipeline()
	w := r.newWakeup(tenantID, place)

	r.queries.LockTask(ctx, p.DB(), []sqlcv2.LockTaskParams{{TenantID: tenantID, TaskID: opts.TaskID, Attempt: pgtype.Int4{Int32: attempt, Valid: true}}})

	if opts.IsDurable {
		r.queries.LockDurableLogView(ctx, p.DB(), []sqlcv2.LockDurableLogViewParams{{TaskID: opts.TaskID, TenantID: tenantID}})
	}

	if opts.StartedAt != nil {
		if err := w.append(ctx, r.log, p, opts.TaskID, EventKindTaskStarted, ReportHeader{Attempt: &attempt, At: *opts.StartedAt}, nil); err != nil {
			return err
		}

		r.queries.UpdateActiveTaskStarted(ctx, p.DB(), []sqlcv2.UpdateActiveTaskStartedParams{{
			EventSequence: place.EventSequence,
			ChunkID:       place.ChunkID,
			ID:            opts.TaskID,
		}})
	}

	header := TaskRequeuedHeader{AbandonedAttempt: attempt, Reason: RequeueRetry, At: time.Now(), RetryAt: retryAt, Error: opts.ErrorMessage, Requested: opts.RetryAfter != nil}

	if err := w.append(ctx, r.log, p, opts.TaskID, EventKindTaskRequeued, header, nil); err != nil {
		return err
	}

	r.queries.UpdateActiveTaskRetried(ctx, p.DB(), []sqlcv2.UpdateActiveTaskRetriedParams{{
		RetryAfter:    nullTimestamptz(retryAt),
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
		ID:            opts.TaskID,
	}})

	if err := r.run(ctx, p, w, nil); err != nil {
		// a refused lock (already final, or not the worker's attempt) comes back as is: IsTaskNotActive
		return fmt.Errorf("could not retry task %s: %w", opts.TaskID, err)
	}

	return nil
}
