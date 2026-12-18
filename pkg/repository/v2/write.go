package v2

import (
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// Every write to the log and the views goes through write, in two round trips on one connection:
//
//  1. BEGIN, the fence when the writer has one, and the rows the ops touch, locked in one fixed
//     order (sqlcv2/writes.sql) and read.
//  2. Each op's guard checks it against the locked rows (transitions.go) and moves them on, so a
//     later op of the batch sees the earlier ones; the statements of the ops that hold are sent
//     with COMMIT. An op whose guard does not hold writes nothing and the rest go on.
//
// So only events that took effect are in the log, the views are written in the same transaction,
// and a topic's ids are handed out in commit order (its row is locked before any of them is taken).

// waitNode is a durable task's wait, by the node of its log entry.
type waitNode struct {
	taskID uuid.UUID
	nodeID int64
}

// locks is the rows an op needs locked, and read, before its guard runs.
type locks struct {
	workers []uuid.UUID
	tasks   []uuid.UUID
	// dagSteps are DAG steps whose start may write their run's row
	dagSteps []uuid.UUID
	finals   []uuid.UUID
	durables []uuid.UUID
	waits    []waitNode
}

func (l *locks) add(o locks) {
	l.workers = append(l.workers, o.workers...)
	l.tasks = append(l.tasks, o.tasks...)
	l.dagSteps = append(l.dagSteps, o.dagSteps...)
	l.finals = append(l.finals, o.finals...)
	l.durables = append(l.durables, o.durables...)
	l.waits = append(l.waits, o.waits...)
}

// lockedRows is what the first round trip read, as the ops accepted so far left it.
type lockedRows struct {
	workers  map[uuid.UUID]*sqlcv2.LockWorkersForWriteRow
	tasks    map[uuid.UUID]*lockedTask
	finals   map[uuid.UUID]bool
	durables map[uuid.UUID]*lockedDurable
	waits    map[waitNode]bool
}

// hasDurable reports whether the task's durable log row exists: whether the task is durable and
// not final.
func (s *lockedRows) hasDurable(id uuid.UUID) bool {
	_, ok := s.durables[id]
	return ok
}

// writeOp is one write of a batch.
type writeOp struct {
	locks locks
	// prepare runs after the locks and before any guard, inside the transaction, for an op that has
	// to read or claim more before it can decide (a round trip of its own). An error fails the write.
	// What it writes commits with the batch even if the op's guard then refuses it, so an op that
	// claims here is written on its own.
	prepare func(ctx context.Context, db sqlcv2.DBTX, s *lockedRows) error
	// guard checks the op against the locked rows and moves them on (transitions.go); an error
	// refuses the op, which then queues nothing. nil always holds.
	guard func(s *lockedRows) error
	// queue queues the op's statements and events; it may read the locked rows
	queue func(s *lockedRows, p *Pipeline, w *wakeup) error
	// read reads the op's own results once the batch has run. Its statements must come after the
	// op's last event: the events are read first.
	read func() error
	// quiet leaves the op's events out of the wake-up: the scheduler's own decisions, which it
	// applies from the write's result, and which no run subscription waits on
	quiet bool

	// err is the guard's verdict, once write has run
	err    error
	events []*AppendedEvent
}

// applied reports whether the op's guard held and its statements committed.
func (op *writeOp) applied() bool {
	return op.err == nil
}

// rows is the events the op appended, as they were written.
func (op *writeOp) rows() []EventRow {
	rows := make([]EventRow, len(op.events))

	for i, e := range op.events {
		rows[i] = e.EventRow
	}

	return rows
}

// writeFence is the partition claim a scheduler's write is fenced on.
type writeFence struct {
	grant     Grant
	processID uuid.UUID

	// oneTrip sends the write in one round trip, locks and statements together, when none of its
	// ops guards in Go: their statements guard themselves (assignGuarded)
	oneTrip bool
}

// writeGroup is the ops of one namespace in a write: they share its tenant, its placement and the
// wake-up it publishes.
type writeGroup struct {
	tenantID uuid.UUID
	place    Placement
	ops      []*writeOp

	locked *lockedRows
}

// write runs the ops as one transaction (see above). Its error is the batch's own (the fence, the
// connection, a statement), and then nothing was written; each op's guard verdict is in op.err.
// The wake-up is published once the batch has committed.
func (r *viewController) write(ctx context.Context, tenantID uuid.UUID, place Placement, fence *writeFence, ops ...*writeOp) error {
	return r.writeGroups(ctx, fence, []*writeGroup{{tenantID: tenantID, place: place, ops: ops}})
}

// writeGroups runs the ops of several namespaces of one partition as one transaction, under one
// fence: each group's ops are locked, guarded and woken up as their own write would, and all of
// them commit or none do.
func (r *viewController) writeGroups(ctx context.Context, fence *writeFence, groups []*writeGroup) error {
	return r.writeGroupsOn(ctx, r.pool, fence, groups)
}

// writeGroupsOn is writeGroups on a connection of pool: the scheduler's passes have their own
// (WithPassWritePool), so that a pass never waits behind the RPC handlers for one.
func (r *viewController) writeGroupsOn(ctx context.Context, pool *pgxpool.Pool, fence *writeFence, groups []*writeGroup) error {
	conn, err := pool.Acquire(ctx)

	if err != nil {
		return err
	}


	defer conn.Release()

	committed := false

	defer func() {
		if !committed {
			rollback(ctx, conn)
		}
	}()

	p := NewPipeline()

	// finishLocks reads the locks' results of a write sent in one round trip
	var finishLocks func() error

	if fence != nil && fence.oneTrip && guardsInSQL(groups) {
		if finishLocks, err = r.queueLocks(ctx, p, fence, groups); err != nil {
			return err
		}
	} else if err := r.lock(ctx, conn, fence, groups); err != nil {
		return err
	}

	for _, g := range groups {
		for _, op := range g.ops {
			if op.err != nil || op.prepare == nil {
				continue
			}

			if err := op.prepare(ctx, conn, g.locked); err != nil {
				return err
			}
		}
	}

	wakeups := make([]*wakeup, len(groups))

	for i, g := range groups {
		w := r.newWakeup(g.tenantID, g.place)
		wakeups[i] = w

		for _, op := range g.ops {
			if op.err != nil {
				continue
			}

			if op.guard != nil {
				if op.err = op.guard(g.locked); op.err != nil {
					if !isGuardError(op.err) {
						return op.err
					}

					continue
				}
			}

			from := len(w.events)

			if op.queue != nil {
				if err := op.queue(g.locked, p, w); err != nil {
					return err
				}
			}

			op.events = w.events[from:]
		}
	}

	if p.Len() == 0 {
		// nothing to write: the rollback releases the locks
		return nil
	}

	p.queue("COMMIT")

	if err := p.Send(ctx, conn); err != nil {
		return err
	}

	if finishLocks != nil {
		if err := finishLocks(); err != nil {
			_ = p.Close()
			return err
		}
	}

	var readErr error

	for _, g := range groups {
		for _, op := range g.ops {
			if !op.applied() {
				continue
			}

			for _, e := range op.events {
				if err := e.Read(); err != nil {
					readErr = firstErr(readErr, err)
				}
			}

			if op.read != nil {
				readErr = firstErr(readErr, op.read())
			}
		}
	}

	if err := p.Close(); err != nil {
		return err
	}

	// a statement that failed skips the rest of the batch, COMMIT included
	if conn.Conn().PgConn().TxStatus() != 'I' {
		return errors.New("write batch did not commit")
	}

	committed = true

	if readErr != nil {
		// committed, but a result could not be decoded: a bug in a query or its reader. The
		// events are in the log, and the scheduler's tail finds them.
		r.l.Error().Err(readErr).Msg("v2: write committed but its results could not be read")
		return nil
	}

	for i, g := range groups {
		var published []*AppendedEvent

		for _, op := range g.ops {
			if op.applied() && !op.quiet {
				published = append(published, op.events...)
			}
		}

		if len(published) == 0 {
			continue
		}

		wakeups[i].events = published
		wakeups[i].publish(ctx)
	}

	return nil
}

// guardsInSQL reports whether no op of the write guards or prepares in Go, so its statements can be
// sent with its locks.
func guardsInSQL(groups []*writeGroup) bool {
	for _, g := range groups {
		for _, op := range g.ops {
			if op.guard != nil || op.prepare != nil {
				return false
			}
		}
	}

	return true
}

func firstErr(a, b error) error {
	if a != nil {
		return a
	}

	return b
}

func isGuardError(err error) bool {
	var g *guardError
	return errors.As(err, &g)
}

func rollback(ctx context.Context, conn *pgxpool.Conn) {
	if conn.Conn().PgConn().TxStatus() == 'I' {
		return
	}

	if _, err := conn.Exec(context.WithoutCancel(ctx), "ROLLBACK"); err != nil {
		// a connection left in a transaction must not go back to the pool
		_ = conn.Conn().Close(context.WithoutCancel(ctx))
	}
}

// lock is the first round trip: BEGIN, the fence, and every group's rows locked and read into
// its locked rows.
func (r *viewController) lock(ctx context.Context, conn *pgxpool.Conn, fence *writeFence, groups []*writeGroup) error {
	p := NewPipeline()

	finish, err := r.queueLocks(ctx, p, fence, groups)

	if err != nil {
		return err
	}

	if err := p.Send(ctx, conn); err != nil {
		return err
	}

	err = finish()

	if closeErr := p.Close(); err == nil {
		err = closeErr
	}

	return err
}

// queueLocks queues BEGIN, the fence and the lock queries on p; finish reads their results once p
// is sent, before anything queued after them.
func (r *viewController) queueLocks(ctx context.Context, p *Pipeline, fence *writeFence, groups []*writeGroup) (finish func() error, err error) {
	p.queue("BEGIN")

	var fenced func() error

	if fence != nil {
		res := r.queries.AssertPartitionOwner(ctx, p.DB(), []sqlcv2.AssertPartitionOwnerParams{{PartitionID: fence.grant.PartitionID, ProcessID: fence.processID, Generation: fence.grant.Generation}})

		fenced = func() error {
			var err error
			res.Exec(func(_ int, e error) { err = e })

			return fenceErr(err, fence.grant)
		}
	}

	alls := make([]locks, len(groups))

	for i, g := range groups {
		for _, op := range g.ops {
			alls[i].add(op.locks)
		}

		g.locked = &lockedRows{
			workers:  make(map[uuid.UUID]*sqlcv2.LockWorkersForWriteRow),
			tasks:    make(map[uuid.UUID]*lockedTask),
			finals:   make(map[uuid.UUID]bool),
			durables: make(map[uuid.UUID]*lockedDurable),
			waits:    make(map[waitNode]bool),
		}
	}

	reads := r.lockWaiting(ctx, p, groups, alls)

	for i, g := range groups {
		waits := uniq(alls[i].waits)

		if len(waits) == 0 {
			continue
		}

		params := sqlcv2.ListWaitNodesForWriteParams{}

		for _, k := range waits {
			params.TaskIds = append(params.TaskIds, k.taskID)
			params.NodeIds = append(params.NodeIds, k.nodeID)
		}

		res := r.queries.ListWaitNodesForWrite(ctx, p.DB(), []sqlcv2.ListWaitNodesForWriteParams{params})
		s := g.locked

		reads = append(reads, func() error {
			return readMany(res.Query, func(row *sqlcv2.ListWaitNodesForWriteRow) {
				s.waits[waitNode{taskID: row.TaskID, nodeID: row.DurableNodeID.Int64}] = true
			})
		})
	}

	return func() error {
		var err error

		if fenced != nil {
			err = fenced()
		}

		for _, read := range reads {
			if err != nil {
				break
			}

			err = read()
		}

		return err
	}, nil
}

// lockWaiting queues the lock queries that wait for each row. Every write takes its rows kind by
// kind in the same order, workers, runs, finalized runs, durable logs, whichever namespaces it
// writes for: a write of several namespaces that took one namespace's rows before the next one's
// could hold a run and wait on a worker that a single write holds while it waits on that run.
func (r *viewController) lockWaiting(ctx context.Context, p *Pipeline, groups []*writeGroup, alls []locks) []func() error {
	var reads []func() error

	for i, g := range groups {
		if ids := uniq(alls[i].workers); len(ids) > 0 {
			res := r.queries.LockWorkersForWrite(ctx, p.DB(), []sqlcv2.LockWorkersForWriteParams{{TenantID: g.tenantID, Ids: ids}})
			s := g.locked

			reads = append(reads, func() error {
				return readMany(res.Query, func(row *sqlcv2.LockWorkersForWriteRow) { s.workers[row.ID] = row })
			})
		}
	}

	for i, g := range groups {
		if ids, steps := uniq(alls[i].tasks), uniq(alls[i].dagSteps); len(ids) > 0 || len(steps) > 0 {
			res := r.queries.LockActiveRunsForWrite(ctx, p.DB(), []sqlcv2.LockActiveRunsForWriteParams{{TenantID: g.tenantID, Ids: ids, DagSteps: steps}})
			s := g.locked

			reads = append(reads, func() error {
				return readMany(res.Query, func(row *sqlcv2.LockActiveRunsForWriteRow) {
					s.tasks[row.ID] = &lockedTask{status: row.Status, attempt: row.Attempt}
				})
			})
		}
	}

	for i, g := range groups {
		if ids := uniq(alls[i].finals); len(ids) > 0 {
			res := r.queries.LockFinalizedRunsForWrite(ctx, p.DB(), []sqlcv2.LockFinalizedRunsForWriteParams{{TenantID: g.tenantID, Ids: ids}})
			s := g.locked

			reads = append(reads, func() error {
				return readMany(res.Query, func(id uuid.UUID) { s.finals[id] = true })
			})
		}
	}

	for i, g := range groups {
		if ids := uniq(alls[i].durables); len(ids) > 0 {
			res := r.queries.LockDurableLogsForWrite(ctx, p.DB(), []sqlcv2.LockDurableLogsForWriteParams{{TenantID: g.tenantID, TaskIds: ids}})
			s := g.locked

			reads = append(reads, func() error {
				return readMany(res.Query, func(row *sqlcv2.LockDurableLogsForWriteRow) {
					s.durables[row.TaskID] = &lockedDurable{invocation: row.InvocationCount, latestNode: row.LatestNodeID, satisfiedOrder: row.LatestSatisfiedOrder}
				})
			})
		}
	}

	return reads
}

// readMany reads a :batchmany result of one batch entry.
func readMany[R any](query func(func(int, []R, error)), f func(R)) error {
	var err error

	query(func(_ int, rows []R, rowErr error) {
		if rowErr != nil {
			err = rowErr
			return
		}

		for _, row := range rows {
			f(row)
		}
	})

	return err
}

func uniq[T comparable](in []T) []T {
	seen := make(map[T]struct{}, len(in))
	out := make([]T, 0, len(in))

	for _, v := range in {
		if _, ok := seen[v]; ok {
			continue
		}

		seen[v] = struct{}{}
		out = append(out, v)
	}

	return slices.Clip(out)
}

// one is a write of a single op whose refusal is the caller's error: a worker's report on a task
// that is no longer active comes back as IsTaskNotActive.
func (r *viewController) one(ctx context.Context, tenantID uuid.UUID, place Placement, op *writeOp) error {
	if err := r.write(ctx, tenantID, place, nil, op); err != nil {
		return err
	}

	return op.err
}
