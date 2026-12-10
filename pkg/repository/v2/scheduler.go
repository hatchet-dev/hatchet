package v2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The scheduling half of the repository: the snapshot a partition's owner starts from, the batched
// cursor read of its namespaces' logs, the per-namespace checkpoint and the fenced batch its decisions are written in
// (event-sourced scheduler design 3.1, 3.3, 4.4; from the prototype's LoadNamespace,
// QueueAssignments and QueueRequeues).

// NamespaceWorker is an UP worker as the scheduler rebuilds it from the views.
type NamespaceWorker struct {
	ID               uuid.UUID
	ProcessID        uuid.UUID
	DurableProcessID *uuid.UUID
	Actions          []string
	Slots            map[string]int32
	LastEventID      int64
}

// NamespaceSnapshot is everything a namespace's scheduler holds in memory, read from the views.
type NamespaceSnapshot struct {
	Runs    []*sqlcv2.ListActiveRunsByNamespaceRow
	Workers []*NamespaceWorker
	Waits   []*sqlcv2.ListWaitConditionsByNamespaceRow
}

// PartitionSnapshot is one repeatable-read snapshot of a partition's namespaces, with the positions
// their cursors start from: Horizon is the partition sequence's last_value inside the snapshot, so
// every committed event with id <= Horizon is either in the views or in flight; Starts holds, by
// namespace, the position a predecessor's OWNER row left for it (absent when none: the cursor then
// starts a bounded distance below the horizon).
type PartitionSnapshot struct {
	Horizon int64
	Starts  map[int64]int64
	// Namespaces by v2_tenant_namespace.id
	Namespaces map[int64]*NamespaceSnapshot
}

// LoadSnapshot reads the horizon, each namespace's checkpoint and the views of the given namespaces
// of the partition in one REPEATABLE READ transaction (design 4.4, steps 1 to 4).
func (r *schedulerRepository) LoadSnapshot(ctx context.Context, partitionID int16, namespaces []Namespace) (*PartitionSnapshot, error) {
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})

	if err != nil {
		return nil, err
	}

	defer tx.Rollback(ctx) // nolint:errcheck

	snap := &PartitionSnapshot{Starts: make(map[int64]int64, len(namespaces)), Namespaces: make(map[int64]*NamespaceSnapshot, len(namespaces))}

	// the sequence name is derived from the partition id, never from input
	if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT last_value FROM %s", sqlcv2.EventSequenceName(partitionID))).Scan(&snap.Horizon); err != nil {
		return nil, fmt.Errorf("could not read event sequence of partition %d: %w", partitionID, err)
	}

	starts, err := r.queries.ListNamespaceStarts(ctx, tx, partitionID)

	if err != nil {
		return nil, fmt.Errorf("could not read the checkpoints of partition %d: %w", partitionID, err)
	}

	for _, row := range starts {
		snap.Starts[row.TenantNamespaceID.Int64] = row.AppliedEventID
	}

	for _, ns := range namespaces {
		state, err := r.loadNamespace(ctx, tx, ns)

		if err != nil {
			return nil, fmt.Errorf("could not load namespace %s/%s: %w", ns.TenantID, ns.Namespace, err)
		}

		snap.Namespaces[ns.ID] = state
	}

	return snap, tx.Commit(ctx)
}

func (r *schedulerRepository) loadNamespace(ctx context.Context, tx pgx.Tx, ns Namespace) (*NamespaceSnapshot, error) {
	runs, err := r.queries.ListActiveRunsByNamespace(ctx, tx, sqlcv2.ListActiveRunsByNamespaceParams{TenantID: ns.TenantID, Namespace: ns.Namespace})

	if err != nil {
		return nil, fmt.Errorf("could not list active runs: %w", err)
	}

	waits, err := r.queries.ListWaitConditionsByNamespace(ctx, tx, sqlcv2.ListWaitConditionsByNamespaceParams{TenantID: ns.TenantID, Namespace: ns.Namespace})

	if err != nil {
		return nil, fmt.Errorf("could not list wait conditions: %w", err)
	}

	workerRows, err := r.queries.ListActiveWorkersByNamespace(ctx, tx, sqlcv2.ListActiveWorkersByNamespaceParams{TenantID: ns.TenantID, Namespace: ns.Namespace})

	if err != nil {
		return nil, fmt.Errorf("could not list workers: %w", err)
	}

	workers := make(map[uuid.UUID]*NamespaceWorker, len(workerRows))
	ids := make([]uuid.UUID, 0, len(workerRows))

	for _, row := range workerRows {
		workers[row.ID] = &NamespaceWorker{ID: row.ID, ProcessID: *row.ProcessID, DurableProcessID: row.DurableProcessID, Slots: make(map[string]int32), LastEventID: row.LastEventID.Int64}
		ids = append(ids, row.ID)
	}

	if len(ids) > 0 {
		actions, err := r.queries.ListWorkerActions(ctx, tx, sqlcv2.ListWorkerActionsParams{TenantID: ns.TenantID, Namespace: ns.Namespace, WorkerIds: ids})

		if err != nil {
			return nil, err
		}

		for _, a := range actions {
			workers[a.WorkerID].Actions = append(workers[a.WorkerID].Actions, a.ActionID)
		}

		slots, err := r.queries.ListWorkerSlotConfigs(ctx, tx, sqlcv2.ListWorkerSlotConfigsParams{TenantID: ns.TenantID, Namespace: ns.Namespace, WorkerIds: ids})

		if err != nil {
			return nil, err
		}

		for _, s := range slots {
			workers[s.WorkerID].Slots[s.SlotType] = s.MaxUnits
		}
	}

	state := &NamespaceSnapshot{Runs: runs, Waits: waits}

	for _, id := range ids {
		state.Workers = append(state.Workers, workers[id])
	}

	return state, nil
}

// NamespaceCursor is one namespace's positions going into a poll: Applied and ReadPos bound the
// window (Applied, ReadPos] that is re-read when it is not empty; the new-row read starts at ReadPos.
type NamespaceCursor struct {
	TenantNamespaceID int64
	Applied, ReadPos  int64
}

// NamespaceRows is what one poll returned for one namespace: Range is the re-read of its window,
// New the rows above its read position, one page at most; each merged by id over the chunks read.
type NamespaceRows struct {
	Range, New []EventRow
}

// PollResult is what one poll returned, in the order the statements ran.
type PollResult struct {
	// Xmin of the clearing snapshot, taken before any read
	Xmin uint64
	// Rows by namespace; a namespace that returned nothing has no entry
	Rows map[int64]*NamespaceRows
	// Bound is the reader's own xid, taken after the reads
	Bound uint64
	// Chunks is the list for the next poll
	Chunks []int64
}

// PollNamespaces runs one poll of a partition owner's reader as one batch (design 3.3, rev 6; the
// tail POC's cmd/nskey, nsReader.Poll): the clearing snapshot, then per namespace the re-read of
// its window and the read of its new rows on every tail chunk, then the xid bound, then the chunk
// list for the next poll. The order is the correctness argument of the POC (A, B3): a snapshot taken
// after the re-read lost events, and so did a bound read from the snapshot instead of the reader's
// own xid. Every read is per namespace through (tenant_namespace_id, id); the batch is an implicit
// transaction that writes nothing: one xid and one small commit record.
func (r *schedulerRepository) PollNamespaces(ctx context.Context, partitionID int16, chunks []int64, cursors []NamespaceCursor, page int32) (*PollResult, error) {
	p := NewPipeline()
	snapshot := queueText(ctx, p, "SELECT pg_current_snapshot()::text")

	type read struct {
		tenantNamespaceID int64
		chunkID           int64
		rng               *sqlcv2.ReadNamespaceEventRangeBatchResults
		fresh             *sqlcv2.ReadNewNamespaceEventsBatchResults
	}

	reads := make([]read, 0, 2*len(cursors)*len(chunks))

	for _, c := range cursors {
		for _, chunkID := range chunks {
			rd := read{tenantNamespaceID: c.TenantNamespaceID, chunkID: chunkID}

			if c.Applied < c.ReadPos {
				rd.rng = r.queries.ReadNamespaceEventRange(ctx, p.Chunk(chunkID), []sqlcv2.ReadNamespaceEventRangeParams{{TenantNamespaceID: c.TenantNamespaceID, AfterID: c.Applied, ThroughID: c.ReadPos}})
			}

			rd.fresh = r.queries.ReadNewNamespaceEvents(ctx, p.Chunk(chunkID), []sqlcv2.ReadNewNamespaceEventsParams{{TenantNamespaceID: c.TenantNamespaceID, AfterID: c.ReadPos, Page: page}})
			reads = append(reads, rd)
		}
	}

	bound := queueText(ctx, p, "SELECT pg_current_xact_id()::text")
	tailChunks := r.queries.ListTailChunks(ctx, p.DB(), []int16{partitionID})

	if err := p.Send(ctx, r.pool); err != nil {
		return nil, err
	}

	res := &PollResult{Rows: make(map[int64]*NamespaceRows)}

	var readErr error

	snapshotText, err := snapshot()

	if err != nil {
		readErr = fmt.Errorf("clearing snapshot: %w", err)
	} else if res.Xmin, err = snapshotXmin(snapshotText); err != nil {
		readErr = err
	}

	rowsOf := func(tenantNamespaceID int64) *NamespaceRows {
		nr, ok := res.Rows[tenantNamespaceID]

		if !ok {
			nr = &NamespaceRows{}
			res.Rows[tenantNamespaceID] = nr
		}

		return nr
	}

	for _, rd := range reads {
		if rd.rng != nil {
			rd.rng.Query(func(_ int, rows []*sqlcv2.ReadNamespaceEventRangeRow, err error) {
				if err != nil && readErr == nil {
					readErr = fmt.Errorf("namespace %d re-read: %w", rd.tenantNamespaceID, err)
				}

				for _, row := range rows {
					nr := rowsOf(rd.tenantNamespaceID)
					nr.Range = append(nr.Range, eventRowOf(row.ID, row.TenantNamespaceID, row.TopicID, row.Kind, row.InsertedAt.Time, row.Header, rd.chunkID))
				}
			})
		}

		rd.fresh.Query(func(_ int, rows []*sqlcv2.ReadNewNamespaceEventsRow, err error) {
			if err != nil && readErr == nil {
				readErr = fmt.Errorf("namespace %d new rows: %w", rd.tenantNamespaceID, err)
			}

			for _, row := range rows {
				nr := rowsOf(rd.tenantNamespaceID)
				nr.New = append(nr.New, eventRowOf(row.ID, row.TenantNamespaceID, row.TopicID, row.Kind, row.InsertedAt.Time, row.Header, rd.chunkID))
			}
		})
	}

	boundText, err := bound()

	if err != nil && readErr == nil {
		readErr = fmt.Errorf("xid bound: %w", err)
	} else if err == nil {
		if res.Bound, err = strconv.ParseUint(boundText, 10, 64); err != nil && readErr == nil {
			readErr = err
		}
	}

	tailChunks.Query(func(_ int, ids []int64, err error) {
		if err != nil && readErr == nil {
			readErr = fmt.Errorf("tail chunks: %w", err)
		}

		res.Chunks = ids
	})

	if err := p.Close(); err != nil {
		return nil, err
	}

	if readErr != nil {
		return nil, readErr
	}

	// the chunks' ids interleave: per namespace, one page in id order over all of them
	byID := func(a, b EventRow) int { return int(a.ID - b.ID) }

	for _, nr := range res.Rows {
		slices.SortFunc(nr.Range, byID)
		slices.SortFunc(nr.New, byID)

		if len(nr.New) > int(page) {
			nr.New = nr.New[:page]
		}
	}

	return res, nil
}

// queueText queues a parameterless statement returning one text column onto the pipeline and
// returns the reader of its result.
func queueText(ctx context.Context, p *Pipeline, sql string) func() (string, error) {
	b := &pgx.Batch{}
	b.Queue(sql)
	res := p.DB().SendBatch(ctx, b)

	return func() (string, error) {
		var s string
		err := res.QueryRow().Scan(&s)
		return s, err
	}
}

// snapshotXmin parses the xmin of a pg_snapshot (xmin:xmax:xip).
func snapshotXmin(s string) (uint64, error) {
	xmin, _, ok := strings.Cut(s, ":")

	if !ok {
		return 0, fmt.Errorf("bad snapshot %q", s)
	}

	return strconv.ParseUint(xmin, 10, 64)
}

func eventRowOf(id int64, tenantNamespaceID int64, topicID uuid.UUID, kind int16, insertedAt time.Time, header []byte, chunkID int64) EventRow {
	return EventRow{ID: id, TenantNamespaceID: tenantNamespaceID, TopicID: topicID, Kind: EventKind(kind), InsertedAt: insertedAt, Header: header, ChunkID: chunkID}
}

func (r *schedulerRepository) RegisterConsumer(ctx context.Context, ns Namespace, processID uuid.UUID) error {
	return r.queries.UpsertNamespaceConsumer(ctx, r.pool, sqlcv2.UpsertNamespaceConsumerParams{TenantID: ns.TenantID, Namespace: ns.Namespace, ProcessID: processID, Role: sqlcv2.V2ConsumerRoleOWNER})
}

// NamespacePosition is a namespace's applied position, what its consumer row is checkpointed to.
type NamespacePosition struct {
	Namespace Namespace
	Applied   int64
}

func (r *schedulerRepository) Checkpoint(ctx context.Context, positions []NamespacePosition, processID uuid.UUID) error {
	params := make([]sqlcv2.CheckpointNamespaceParams, len(positions))

	for i, pos := range positions {
		params[i] = sqlcv2.CheckpointNamespaceParams{TenantID: pos.Namespace.TenantID, Namespace: pos.Namespace.Namespace, ProcessID: processID, EventID: pos.Applied}
	}

	var err error

	res := r.queries.CheckpointNamespace(ctx, r.pool, params)
	res.Exec(func(_ int, e error) {
		if err == nil {
			err = e
		}
	})

	if closeErr := res.Close(); err == nil {
		err = closeErr
	}

	if guardCode(err) == codeNotConsumer {
		return fmt.Errorf("%w: checkpoint refused", ErrNotOwner)
	}

	return err
}

func (r *schedulerRepository) DeleteDeadConsumers(ctx context.Context, partitionIDs []int16) error {
	return r.queries.DeleteDeadNamespaceConsumers(ctx, r.pool, partitionIDs)
}

func (r *schedulerRepository) DeleteConsumers(ctx context.Context, partitionIDs []int16, processID uuid.UUID) error {
	return r.queries.DeleteNamespaceConsumers(ctx, r.pool, sqlcv2.DeleteNamespaceConsumersParams{PartitionIds: partitionIDs, ProcessID: processID})
}

func (r *schedulerRepository) ListUnacked(ctx context.Context, taskIDs []uuid.UUID) (map[uuid.UUID]int32, error) {
	rows, err := r.queries.ListUnackedTasks(ctx, r.pool, taskIDs)

	if err != nil {
		return nil, err
	}

	unacked := make(map[uuid.UUID]int32, len(rows))

	for _, row := range rows {
		unacked[row.ID] = row.Attempt
	}

	return unacked, nil
}

func (r *schedulerRepository) ListFinalized(ctx context.Context, taskIDs []uuid.UUID) (map[uuid.UUID]struct{}, error) {
	ids, err := r.queries.ListFinalizedRuns(ctx, r.pool, taskIDs)

	if err != nil {
		return nil, err
	}

	finalized := make(map[uuid.UUID]struct{}, len(ids))

	for _, id := range ids {
		finalized[id] = struct{}{}
	}

	return finalized, nil
}

func (r *schedulerRepository) ListLiveProcesses(ctx context.Context) (map[uuid.UUID]struct{}, error) {
	ids, err := r.queries.ListLiveProcesses(ctx, r.pool)

	if err != nil {
		return nil, err
	}

	live := make(map[uuid.UUID]struct{}, len(ids))

	for _, id := range ids {
		live[id] = struct{}{}
	}

	return live, nil
}

// MaxInlineInput is the largest task input that rides in the assignment message; a larger one is
// read from the log by the dispatcher.
const MaxInlineInput = 4096

// Assignment is one scheduling decision: the task goes to the worker, through the process that
// holds the worker's stream.
type Assignment struct {
	TaskID    uuid.UUID
	WorkerID  uuid.UUID
	ProcessID uuid.UUID
	// Attempt is the attempt the task is on; Bump is one when this assignment moves it on by one
	// more (the first assignment of a task found QUEUED in a snapshot, see UpdateActiveRunAssigned)
	Attempt   int32
	Bump      int32
	IsDurable bool
	// InvocationCount is the invocation this assignment starts (durable tasks)
	InvocationCount int32
	// the task's TASK_CREATED event, which holds its input
	CreatedChunkID int64
	CreatedEventID int64
	Waiter         *Waiter
	Trace          map[string]string
}

// Requeue gives up on a task's assignment: the attempt it abandons and why.
type Requeue struct {
	TaskID  uuid.UUID
	Attempt int32
	Reason  string
}

// WorkerDown is the scheduler's liveness verdict on a worker UP on the process.
type WorkerDown struct {
	WorkerID  uuid.UUID
	ProcessID uuid.UUID
	Reason    WorkerDownReason
	// LastHeartbeatAt is set for a heartbeat_timeout verdict
	LastHeartbeatAt time.Time
}

// The headers of the events this file appends (design 2.1, 2.2).

type assignedHeader struct {
	WorkerID        uuid.UUID `json:"worker_id"`
	ProcessID       uuid.UUID `json:"process_id"`
	Attempt         int32     `json:"attempt"`
	At              time.Time `json:"at"`
	InvocationCount int32     `json:"invocation_count,omitempty"`
	// the slots held and the units admitted by this assignment (design 2.3); both empty until
	// concurrency strategies and rate limits land
	ConcurrencyHeld []heldSlot      `json:"concurrency_held"`
	RateLimits      []admittedUnits `json:"rate_limits"`
}

type heldSlot struct {
	Key      string `json:"key"`
	Position int32  `json:"position"`
}

type admittedUnits struct {
	Key         string    `json:"key"`
	Units       int32     `json:"units"`
	WindowStart time.Time `json:"window_start"`
}

type requeuedHeader struct {
	AbandonedAttempt int32     `json:"abandoned_attempt"`
	Reason           string    `json:"reason"`
	At               time.Time `json:"at"`
}

type lostHeader struct {
	Attempt   int32     `json:"attempt"`
	WorkerID  uuid.UUID `json:"worker_id"`
	ProcessID uuid.UUID `json:"process_id"`
	At        time.Time `json:"at"`
}

type verdictHeader struct {
	At              time.Time        `json:"at"`
	ProcessID       uuid.UUID        `json:"process_id"`
	Reason          WorkerDownReason `json:"reason"`
	LastHeartbeatAt *time.Time       `json:"last_heartbeat_at,omitempty"`
}

// DecisionError is a decision the database refused: the task is no longer in the state the decision
// was made for (IsObsoleteDecision). Nothing in the pass applied.
type DecisionError struct {
	TaskID uuid.UUID
	Err    error
}

func (e *DecisionError) Error() string {
	return fmt.Sprintf("decision on task %s refused: %v", e.TaskID, e.Err)
}
func (e *DecisionError) Unwrap() error { return e.Err }

// Pass is one fenced batch of a namespace loop's decisions (design 3.1): the ownership assertion,
// then per decision the task's lock (the guard that doubles as the dedup key), its event and the
// projection. Everything queued commits together or not at all. A pass that only assigns commits
// without waiting for its WAL flush (design 3.4: the worker's first report flushes it; lost in a
// crash before that, the task is QUEUED again and reassigned under a new attempt); a pass that
// requeues, marks a delivery lost or downs a worker waits for the flush.
type Pass struct {
	r        *schedulerRepository
	p        *Pipeline
	place    Placement
	ns       Namespace
	tenantID uuid.UUID
	now      time.Time
	durable  bool
	// steps read the results in queue order once the batch is sent; a step's error names the
	// decision it belongs to
	steps    []func() error
	events   []EventRow
	messages map[uuid.UUID][]*DispatchMessage
}

func (r *schedulerRepository) NewPass(ctx context.Context, place Placement, ns Namespace, processID uuid.UUID) *Pass {
	ps := &Pass{r: r, p: NewPipeline(), place: place, ns: ns, tenantID: ns.TenantID, now: time.Now(), messages: make(map[uuid.UUID][]*DispatchMessage)}

	// the first statement locks the partition row FOR SHARE, which also assigns the batch its xid
	// ahead of its first nextval (tail POC A.5)
	fence := r.queries.AssertPartitionOwner(ctx, ps.p.DB(), []sqlcv2.AssertPartitionOwnerParams{{PartitionID: place.PartitionID, ProcessID: processID}})
	ps.steps = append(ps.steps, func() error {
		return execStep(fence.Exec)
	})

	return ps
}

func execStep(exec func(func(int, error))) error {
	var err error
	exec(func(_ int, e error) { err = e })
	return err
}

// decision wraps the error of a step with the task it belongs to.
func decision(taskID uuid.UUID, step func() error) func() error {
	return func() error {
		if err := step(); err != nil {
			return &DecisionError{TaskID: taskID, Err: err}
		}

		return nil
	}
}

// event queues the framed event and the read-back of its row.
func (ps *Pass) event(ctx context.Context, topicID uuid.UUID, kind EventKind, header any, taskID uuid.UUID) error {
	payload, err := Frame(header, nil)

	if err != nil {
		return err
	}

	appended := ps.r.log.Append(ctx, ps.p, ps.place, topicID, kind, payload)
	ps.steps = append(ps.steps, decision(taskID, func() error {
		if err := appended.Read(); err != nil {
			return err
		}

		ps.events = append(ps.events, appended.EventRow)

		return nil
	}))

	return nil
}

func (ps *Pass) Assign(ctx context.Context, a Assignment) error {
	lock := ps.r.queries.LockTask(ctx, ps.p.DB(), []sqlcv2.LockTaskParams{{
		TenantID: ps.tenantID,
		TaskID:   a.TaskID,
		Statuses: []string{string(sqlcv2.V2RunStatusQUEUED)},
		Attempt:  nullInt4(&a.Attempt),
	}})
	ps.steps = append(ps.steps, decision(a.TaskID, func() error { return execStep(lock.Exec) }))

	header := assignedHeader{WorkerID: a.WorkerID, ProcessID: a.ProcessID, Attempt: a.Attempt + a.Bump, At: ps.now, InvocationCount: a.InvocationCount, ConcurrencyHeld: []heldSlot{}, RateLimits: []admittedUnits{}}

	if err := ps.event(ctx, a.TaskID, EventKindTaskAssigned, header, a.TaskID); err != nil {
		return err
	}

	update := ps.r.queries.UpdateActiveRunAssigned(ctx, ps.p.DB(), []sqlcv2.UpdateActiveRunAssignedParams{{
		WorkerID:      a.WorkerID,
		Bump:          a.Bump,
		EventSequence: ps.place.EventSequence,
		ChunkID:       ps.place.ChunkID,
		ID:            a.TaskID,
	}})
	ps.steps = append(ps.steps, decision(a.TaskID, func() error { return execStep(update.Exec) }))

	if a.IsDurable {
		invocation := ps.r.queries.StartDurableInvocation(ctx, ps.p.DB(), []sqlcv2.StartDurableInvocationParams{{
			EventSequence: ps.place.EventSequence,
			ChunkID:       ps.place.ChunkID,
			TaskID:        a.TaskID,
		}})
		ps.steps = append(ps.steps, decision(a.TaskID, func() error { return execStep(invocation.Exec) }))
	}

	ps.message(ctx, a)

	return nil
}

// message queues the read that builds the assignment's dispatch message: the row as the statements
// before it left it, and the input from the chunk that holds the task's TASK_CREATED event, read by
// its key (tenant_namespace_id, task id, created_event_id).
func (ps *Pass) message(ctx context.Context, a Assignment) {
	build := ps.r.queries.BuildDispatchMessage(ctx, ps.p.Chunk(a.CreatedChunkID), []sqlcv2.BuildDispatchMessageParams{{TenantNamespaceID: ps.place.TenantNamespaceID, MaxInlineInput: MaxInlineInput, TaskID: a.TaskID}})
	ps.steps = append(ps.steps, decision(a.TaskID, func() error {
		var err error

		build.QueryRow(func(_ int, row *sqlcv2.BuildDispatchMessageRow, rowErr error) {
			if rowErr != nil {
				err = rowErr
				return
			}

			msg := &DispatchMessage{
				Kind:              DispatchMessageAssign,
				Trace:             a.Trace,
				TenantID:          ps.tenantID,
				Namespace:         ps.ns.Namespace,
				TenantNamespaceID: ps.place.TenantNamespaceID,
				TaskID:            a.TaskID,
				WorkerID:          a.WorkerID,
				IsDurable:         a.IsDurable,
				CreatedChunkID:    a.CreatedChunkID,
				CreatedEventID:    a.CreatedEventID,
				Attempt:           a.Attempt + a.Bump,
				Waiter:            a.Waiter,
				Task:              &AssignedRow{},
			}

			if err = json.Unmarshal(row.Task, msg.Task); err != nil {
				return
			}

			if row.Input != nil {
				body, bodyErr := BodyOf(row.Input)

				if bodyErr != nil {
					err = bodyErr
					return
				}

				input := base64.StdEncoding.EncodeToString(body)
				msg.Input = &input
			}

			if row.InvocationCount.Valid {
				msg.InvocationCount = &row.InvocationCount.Int32
				msg.LatestNodeID = &row.LatestNodeID.Int64
			}

			ps.messages[a.ProcessID] = append(ps.messages[a.ProcessID], msg)
		})

		return err
	}))
}

func (ps *Pass) Requeue(ctx context.Context, q Requeue) error {
	ps.durable = true

	lock := ps.r.queries.LockTask(ctx, ps.p.DB(), []sqlcv2.LockTaskParams{{
		TenantID: ps.tenantID,
		TaskID:   q.TaskID,
		Statuses: []string{string(sqlcv2.V2RunStatusASSIGNED)},
		Attempt:  nullInt4(&q.Attempt),
	}})
	ps.steps = append(ps.steps, decision(q.TaskID, func() error { return execStep(lock.Exec) }))

	if err := ps.event(ctx, q.TaskID, EventKindTaskRequeued, requeuedHeader{AbandonedAttempt: q.Attempt, Reason: q.Reason, At: ps.now}, q.TaskID); err != nil {
		return err
	}

	update := ps.r.queries.RequeueTask(ctx, ps.p.DB(), []sqlcv2.RequeueTaskParams{{
		EventSequence: ps.place.EventSequence,
		ChunkID:       ps.place.ChunkID,
		ID:            q.TaskID,
	}})
	ps.steps = append(ps.steps, decision(q.TaskID, func() error { return execStep(update.Exec) }))

	return nil
}

// AssignmentLost records that the delivery of the assignment is in doubt and pushes it once more.
func (ps *Pass) AssignmentLost(ctx context.Context, a Assignment) error {
	ps.durable = true

	lock := ps.r.queries.LockTask(ctx, ps.p.DB(), []sqlcv2.LockTaskParams{{
		TenantID: ps.tenantID,
		TaskID:   a.TaskID,
		Statuses: []string{string(sqlcv2.V2RunStatusASSIGNED)},
		Attempt:  nullInt4(&a.Attempt),
	}})
	ps.steps = append(ps.steps, decision(a.TaskID, func() error { return execStep(lock.Exec) }))

	if err := ps.event(ctx, a.TaskID, EventKindTaskAssignmentLost, lostHeader{Attempt: a.Attempt, WorkerID: a.WorkerID, ProcessID: a.ProcessID, At: ps.now}, a.TaskID); err != nil {
		return err
	}

	update := ps.r.queries.MarkAssignmentLost(ctx, ps.p.DB(), []sqlcv2.MarkAssignmentLostParams{{
		EventSequence: ps.place.EventSequence,
		ChunkID:       ps.place.ChunkID,
		ID:            a.TaskID,
	}})
	ps.steps = append(ps.steps, decision(a.TaskID, func() error { return execStep(update.Exec) }))
	ps.message(ctx, a)

	return nil
}

// WorkerDown queues the verdict. Its statement writes nothing when the worker is no longer UP on
// the process; the pass goes on.
func (ps *Pass) WorkerDown(ctx context.Context, w WorkerDown) error {
	ps.durable = true

	header := verdictHeader{At: ps.now, ProcessID: w.ProcessID, Reason: w.Reason}

	if !w.LastHeartbeatAt.IsZero() {
		header.LastHeartbeatAt = &w.LastHeartbeatAt
	}

	payload, err := Frame(header, nil)

	if err != nil {
		return err
	}

	res := ps.r.queries.DeactivateWorkerGuarded(ctx, ps.p.Chunk(ps.place.ChunkID), []sqlcv2.DeactivateWorkerGuardedParams{{
		ID:                w.WorkerID,
		TenantID:          ps.tenantID,
		ProcessID:         w.ProcessID,
		TenantNamespaceID: ps.place.TenantNamespaceID,
		Kind:              int16(EventKindWorkerDown),
		Payload:           payload,
		ChunkID:           ps.place.ChunkID,
	}})
	ps.steps = append(ps.steps, func() error {
		var err error

		res.QueryRow(func(_ int, row *sqlcv2.DeactivateWorkerGuardedRow, rowErr error) {
			if rowErr != nil {
				if !errors.Is(rowErr, pgx.ErrNoRows) {
					err = rowErr
				}

				return
			}

			ps.events = append(ps.events, EventRow{ID: row.ID, TenantNamespaceID: ps.place.TenantNamespaceID, TopicID: w.WorkerID, Kind: EventKindWorkerDown, InsertedAt: row.InsertedAt.Time, Header: mustHeader(payload), ChunkID: ps.place.ChunkID})
			// the dispatcher holding the stream closes it, unless the stream is newer than the verdict
			ps.messages[w.ProcessID] = append(ps.messages[w.ProcessID], &DispatchMessage{Kind: DispatchMessageWorkerDown, TenantID: ps.tenantID, Namespace: ps.ns.Namespace, TenantNamespaceID: ps.place.TenantNamespaceID, WorkerID: w.WorkerID, At: &ps.now})
		})

		return err
	})

	return nil
}

func mustHeader(payload []byte) json.RawMessage {
	header, _ := HeaderOf(payload)
	return header
}

// Commit sends the pass and, once it has committed, pushes its dispatch messages. It returns the
// events written, for the loop's pointers. A refused decision comes back as a DecisionError and
// nothing in the pass applied.
func (ps *Pass) Commit(ctx context.Context) ([]EventRow, error) {
	if !ps.durable {
		// local to the batch's implicit transaction; the setting is read at commit, so its place
		// in the batch does not matter
		async := ps.r.queries.SetSynchronousCommit(ctx, ps.p.DB(), []string{"off"})
		ps.steps = append(ps.steps, func() error { return execStep(async.Exec) })
	}

	if err := ps.p.Send(ctx, ps.r.pool); err != nil {
		return nil, err
	}

	var stepErr error

	for _, step := range ps.steps {
		if stepErr = step(); stepErr != nil {
			break
		}
	}

	// Close is the batch's verdict: the implicit transaction committed if and only if it is nil
	if err := ps.p.Close(); err != nil {
		if stepErr != nil {
			return nil, stepErr
		}

		return nil, err
	}

	if stepErr != nil {
		// committed, but a result could not be decoded: a bug in a query or its reader, never a
		// transient condition. The decisions are in the log; the dispatcher hears of an assignment
		// whose message is missing through the acknowledgement timeout.
		ps.r.l.Error().Err(stepErr).Msg("v2 scheduler: pass committed but its results could not be read")
	}

	for processID, msgs := range ps.messages {
		ps.r.push(ctx, processID, ps.tenantID, msgs)
	}

	return ps.events, nil
}

// Push sends dispatch messages to the process holding the worker streams they are for; the
// events behind them are already committed.
func (r *schedulerRepository) Push(ctx context.Context, processID, tenantID uuid.UUID, msgs []*DispatchMessage) {
	r.push(ctx, processID, tenantID, msgs)
}

func (r *schedulerRepository) push(ctx context.Context, processID, tenantID uuid.UUID, msgs []*DispatchMessage) {
	if r.pubsub == nil || len(msgs) == 0 {
		return
	}

	msg, err := msgqueue.NewTenantMessage(tenantID, msgqueue.MsgIDV2Dispatch, true, false, msgs...)

	if err != nil {
		r.l.Error().Err(err).Msg("v2 scheduler: could not encode dispatch message")
		return
	}

	// best effort: a lost assignment is requeued by the acknowledgement timeout, a lost satisfied
	// entry is replayed when the durable stream reconnects
	if err := r.pubsub.Pub(ctx, msgqueue.V2DispatchTopic(processID), msg); err != nil {
		r.l.Warn().Err(err).Str("process_id", processID.String()).Msg("v2 scheduler: could not push to the dispatcher")
	}
}
