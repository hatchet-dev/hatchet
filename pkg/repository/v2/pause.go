package v2

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// PauseTaskVersionOpts is a pause or a resume of a definition. QueueTTL is how long a task of a
// paused definition may stay queued before it is cancelled, zero for no limit; the behaviors are
// what a paused definition does with its cron and scheduled runs.
type PauseTaskVersionOpts struct {
	Paused            bool
	QueueTTL          time.Duration
	CronBehavior      sqlcv2.V2PausedQueueBehavior
	ScheduledBehavior sqlcv2.V2PausedQueueBehavior
}

// PauseTaskVersions pauses or resumes every version of the named definition and the definitions of
// its steps, and appends TASK_VERSION_PAUSED for the scheduler. A pause of a paused definition
// writes its settings again.
func (r *viewController) PauseTaskVersions(ctx context.Context, tenantID uuid.UUID, namespace, name string, opts PauseTaskVersionOpts) error {
	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	topicID, err := uuid.NewV7()

	if err != nil {
		return err
	}

	header := TaskVersionPausedHeader{Namespace: namespace, Name: name, Paused: opts.Paused, At: time.Now(), QueueTTL: opts.QueueTTL}

	op := &writeOp{}

	// the rows are written in the first round trip, under the name's lock, as a registration
	// writes them, so the event names every version the pause reached
	op.prepare = func(ctx context.Context, db sqlcv2.DBTX, _ *lockedRows) error {
		if err := r.queries.LockTaskVersionName(ctx, db, sqlcv2.LockTaskVersionNameParams{TenantID: tenantID.String(), Namespace: namespace, Name: name}); err != nil {
			return err
		}

		var err error

		if opts.Paused {
			header.VersionIDs, err = r.queries.PauseTaskVersion(ctx, db, sqlcv2.PauseTaskVersionParams{
				PausedCronBehavior:      opts.CronBehavior,
				PausedScheduledBehavior: opts.ScheduledBehavior,
				PausedQueueTtl:          interval(opts.QueueTTL),
				TenantID:                tenantID,
				Namespace:               namespace,
				Name:                    name,
			})
		} else {
			header.VersionIDs, err = r.queries.UnpauseTaskVersion(ctx, db, sqlcv2.UnpauseTaskVersionParams{TenantID: tenantID, Namespace: namespace, Name: name})
		}

		return err
	}

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		if len(header.VersionIDs) == 0 {
			return nil
		}

		return w.append(ctx, r.log, p, topicID, EventKindTaskVersionPaused, header, nil)
	}

	return r.one(ctx, tenantID, place, op)
}

// PausedTaskVersion is a paused version in a scheduler snapshot.
type PausedTaskVersion struct {
	ID       uuid.UUID
	PausedAt time.Time
	QueueTTL time.Duration
}

func pausedTaskVersions(rows []*sqlcv2.ListPausedTaskVersionsRow) []PausedTaskVersion {
	out := make([]PausedTaskVersion, 0, len(rows))

	for _, row := range rows {
		out = append(out, PausedTaskVersion{ID: row.ID, PausedAt: row.PausedAt.Time, QueueTTL: fromInterval(row.PausedQueueTtl)})
	}

	return out
}
