package v2

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// target is where a command writes: the tenant, the namespace and the namespace's placement.
type target struct {
	tenantID  uuid.UUID
	namespace string
	place     Placement
}

// viewChange is one view write a decide function returns. queue puts its statement on the
// pipeline, right behind the event it projects: the statement reads that event's id with currval.
type viewChange interface {
	queue(ctx context.Context, q *sqlcv2.Queries, p *Pipeline, t target)
}

// queueAppends queues each event of ops onto p, recording it for the wake-up, and behind it the view
// changes that project it.
func (r *viewController) queueAppends(ctx context.Context, p *Pipeline, w *wakeup, t target, ops []appendOp) error {
	for _, op := range ops {
		if err := w.append(ctx, r.log, p, op.TopicID, op.Kind, op.Header, op.Body); err != nil {
			return err
		}

		for _, v := range op.Views {
			v.queue(ctx, r.queries, p, t)
		}
	}

	return nil
}

// commandTx is the shell of a task command that reads before it decides: one transaction on one
// connection, in two round trips. The first begins the transaction and locks and reads the rows
// the command touches; the second writes what decide returned and commits. The locks are taken
// before the transaction's first event id, so the topics they guard get their ids in commit order
// (and the transaction has its xid before its first nextval), and they keep the rows as decide saw
// them until the commit.
type commandTx struct {
	r     *viewController
	t     target
	conn  *pgxpool.Conn
	p     *Pipeline
	reads []func() error
}

func (r *viewController) beginCommand(ctx context.Context, tenantID uuid.UUID, namespace string) (*commandTx, error) {
	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return nil, err
	}

	conn, err := r.pool.Acquire(ctx)

	if err != nil {
		return nil, err
	}

	p := NewPipeline()
	p.Begin()

	return &commandTx{r: r, t: target{tenantID: tenantID, namespace: namespace, place: place}, conn: conn, p: p}, nil
}

// lockRun queues the lock and read of a task's active row into *run, nil when the task is not
// active.
func (tx *commandTx) lockRun(ctx context.Context, taskID uuid.UUID, run **activeRun) {
	res := tx.r.queries.LockActiveRun(ctx, tx.p.DB(), []sqlcv2.LockActiveRunParams{{TenantID: tx.t.tenantID, TaskID: taskID}})

	tx.reads = append(tx.reads, func() (err error) {
		res.QueryRow(func(_ int, attempt int32, rowErr error) {
			switch {
			case rowErr == nil:
				*run = &activeRun{Attempt: attempt}
			case !errors.Is(rowErr, pgx.ErrNoRows):
				err = rowErr
			}
		})

		return err
	})
}

// lockDurableLog queues the lock and read of a task's durable log row into *log, nil when the task
// is not durable or is final. A nil log takes the lock only.
func (tx *commandTx) lockDurableLog(ctx context.Context, taskID uuid.UUID, log **durableLog) {
	res := tx.r.queries.LockDurableLog(ctx, tx.p.DB(), []sqlcv2.LockDurableLogParams{{TenantID: tx.t.tenantID, TaskID: taskID}})

	tx.reads = append(tx.reads, func() (err error) {
		res.QueryRow(func(_ int, row *sqlcv2.LockDurableLogRow, rowErr error) {
			switch {
			case rowErr == nil && log != nil:
				*log = &durableLog{InvocationCount: row.InvocationCount, LatestNodeID: row.LatestNodeID, LatestSatisfiedOrder: row.LatestSatisfiedOrder}
			case rowErr != nil && !errors.Is(rowErr, pgx.ErrNoRows):
				err = rowErr
			}
		})

		return err
	})
}

// read sends the first round trip and reads the locked rows into their destinations.
func (tx *commandTx) read(ctx context.Context) error {
	if err := tx.p.Send(ctx, tx.conn); err != nil {
		return err
	}

	var readErr error

	for _, read := range tx.reads {
		if err := read(); err != nil && readErr == nil {
			readErr = err
		}
	}

	if err := tx.p.Close(); err != nil {
		return err
	}

	return readErr
}

// write sends the second round trip: the events and view changes of ops, then COMMIT. The wake-up
// is published once the transaction has committed.
func (tx *commandTx) write(ctx context.Context, ops []appendOp) error {
	p := NewPipeline()
	w := tx.r.newWakeup(tx.t.tenantID, tx.t.place)

	if err := tx.r.queueAppends(ctx, p, w, tx.t, ops); err != nil {
		return err
	}

	p.Commit()

	return tx.r.runOn(ctx, tx.conn, p, w)
}

// end returns the connection to the pool, rolling back a transaction that did not commit (a
// refusal, or an error). A connection that cannot roll back is not idle, and the pool destroys it
// on release.
func (tx *commandTx) end(ctx context.Context) {
	if tx.conn.Conn().PgConn().TxStatus() != 'I' {
		_, _ = tx.conn.Exec(context.WithoutCancel(ctx), "ROLLBACK")
	}

	tx.conn.Release()
}

func (c runCreated) queue(ctx context.Context, q *sqlcv2.Queries, p *Pipeline, t target) {
	task := c.Task

	q.InsertActiveTask(ctx, p.DB(), []sqlcv2.InsertActiveTaskParams{{
		ID:                  task.ID,
		TenantID:            t.tenantID,
		Namespace:           t.namespace,
		TaskVersionID:       task.Config.ID,
		RootTaskID:          task.RootTaskID,
		ParentTaskID:        task.ParentTaskID,
		ChildIndex:          nullInt4(task.ChildIndex),
		ChildKey:            nullTextPtr(task.ChildKey),
		DisplayName:         task.Config.Name,
		ActionID:            task.Config.ActionID,
		Queue:               task.Config.ActionID,
		Priority:            task.priority(),
		Sticky:              task.Config.Sticky,
		DesiredWorkerID:     task.DesiredWorkerID,
		DesiredWorkerLabels: task.DesiredWorkerLabels,
		ScheduleTimeoutAt:   nullTimestamptz(&c.ScheduleTimeoutAt),
		TriggeringEventID:   task.TriggeringEventID,
		AdditionalMetadata:  task.AdditionalMetadata,
		EventSequence:       t.place.EventSequence,
		ChunkID:             t.place.ChunkID,
	}})
}

func (c runStarted) queue(ctx context.Context, q *sqlcv2.Queries, p *Pipeline, t target) {
	q.UpdateActiveTaskStarted(ctx, p.DB(), []sqlcv2.UpdateActiveTaskStartedParams{{
		StartedAt:     nullTimestamptz(&c.StartedAt),
		EventSequence: t.place.EventSequence,
		ChunkID:       t.place.ChunkID,
		ID:            c.TaskID,
	}})
}

func (c runFinalized) queue(ctx context.Context, q *sqlcv2.Queries, p *Pipeline, t target) {
	q.FinalizeTask(ctx, p.DB(), []sqlcv2.FinalizeTaskParams{{
		ID:            c.TaskID,
		Status:        sqlcv2.V2RunFinalStatus(c.Status),
		StartedAt:     nullTimestamptz(c.StartedAt),
		FinalizedAt:   nullTimestamptz(&c.FinalizedAt),
		ErrorMessage:  nullTextPtr(c.ErrorMessage),
		EventSequence: t.place.EventSequence,
		ChunkID:       t.place.ChunkID,
	}})
}

func (c durableLogCreated) queue(ctx context.Context, q *sqlcv2.Queries, p *Pipeline, t target) {
	q.InsertDurableLogView(ctx, p.DB(), []sqlcv2.InsertDurableLogViewParams{{
		TaskID:        c.TaskID,
		TenantID:      t.tenantID,
		Namespace:     t.namespace,
		EventSequence: t.place.EventSequence,
		ChunkID:       t.place.ChunkID,
	}})
}

func (c durableLogClosed) queue(ctx context.Context, q *sqlcv2.Queries, p *Pipeline, _ target) {
	// the durable log row before its wait conditions: the order every writer locks them in
	q.DeleteDurableLogView(ctx, p.DB(), []uuid.UUID{c.TaskID})
	q.DeleteWaitConditionsForTask(ctx, p.DB(), []uuid.UUID{c.TaskID})
}

func (c durableEntryCreated) queue(ctx context.Context, q *sqlcv2.Queries, p *Pipeline, t target) {
	q.UpdateDurableLogViewEntryCreated(ctx, p.DB(), []sqlcv2.UpdateDurableLogViewEntryCreatedParams{{
		NodeID:        c.NodeID,
		EventSequence: t.place.EventSequence,
		ChunkID:       t.place.ChunkID,
		TaskID:        c.TaskID,
	}})
}

func (c durableEntrySatisfied) queue(ctx context.Context, q *sqlcv2.Queries, p *Pipeline, t target) {
	q.UpdateDurableLogViewEntrySatisfied(ctx, p.DB(), []sqlcv2.UpdateDurableLogViewEntrySatisfiedParams{{
		EventSequence: t.place.EventSequence,
		ChunkID:       t.place.ChunkID,
		TaskID:        c.TaskID,
	}})
}

func (c waitRegistered) queue(ctx context.Context, q *sqlcv2.Queries, p *Pipeline, t target) {
	q.InsertWaitCondition(ctx, p.DB(), []sqlcv2.InsertWaitConditionParams{{
		TenantID:        t.tenantID,
		Namespace:       t.namespace,
		TaskID:          c.TaskID,
		DurableNodeID:   c.NodeID,
		OrGroupID:       c.WaitForTaskID,
		ReadableDataKey: c.ReadableDataKey,
		WaitForTaskID:   c.WaitForTaskID,
		EventSequence:   t.place.EventSequence,
		ChunkID:         t.place.ChunkID,
	}})
}

func (c waitDeleted) queue(ctx context.Context, q *sqlcv2.Queries, p *Pipeline, _ target) {
	q.DeleteWaitCondition(ctx, p.DB(), []sqlcv2.DeleteWaitConditionParams{{
		TaskID:        c.TaskID,
		DurableNodeID: c.NodeID,
		WaitForTaskID: c.WaitForTaskID,
	}})
}
