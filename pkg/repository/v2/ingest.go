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
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// UserEvent is an event pushed by a client. It is a topic of its own in the log.
type UserEvent struct {
	ID                 uuid.UUID
	Key                string
	Payload            []byte
	AdditionalMetadata []byte
}

// DurableSpawn ties a new task to the durable log entry of the parent that spawned it.
type DurableSpawn struct {
	ParentTaskID    uuid.UUID
	InvocationCount int32
	NodeID          int64
	// ParentStartedAt is set when the parent's start report has not been written yet (it is
	// being held back, see the dispatcher's start linger): the spawn appends TASK_STARTED to the
	// parent's topic, which is also the worker's acknowledgement of the assignment.
	ParentStartedAt *time.Time
	// ParentAttempt is the attempt the parent's worker was given; with ParentStartedAt.
	ParentAttempt *int32
	// ParentDelivered is the parent's assignment message, if this is the first write for it.
	ParentDelivered *DeliveredMessage
}

type CreateTaskOpts struct {
	ID                 uuid.UUID
	Config             *TaskConfig
	Input              []byte
	RootTaskID         uuid.UUID
	ParentTaskID       *uuid.UUID
	ChildIndex         *int32
	ChildKey           *string
	TriggeringEventID  *uuid.UUID
	AdditionalMetadata []byte
	Spawn              *DurableSpawn
}

type FinalizeTaskOpts struct {
	TaskID       uuid.UUID
	Status       TaskFinalStatus
	Payload      []byte
	ErrorMessage *string
	// Waiter is the durable log entry waiting on the task, satisfied in the same transaction while
	// the waiting task is active.
	Waiter *Waiter
	// Attempt, when the worker named one, must be the task's current attempt.
	Attempt *int32
	// StartedAt is set when the worker's start report has not been written yet (it arrived just
	// ahead of this one and was held back for it): the finalize appends TASK_STARTED ahead of the
	// final event.
	StartedAt *time.Time
	// Delivered is the assignment message that brought the task to this process, if it has not
	// been deleted yet: the first write for the task deletes it.
	Delivered *DeliveredMessage
	// DeliversLocally reports, once the waiter's entry is known to be satisfied, whether the
	// caller holds the waiting task's durable stream and will deliver it itself. When it returns
	// false the delivery is handed to the scheduler to route.
	DeliversLocally func(waiterTaskID uuid.UUID) bool
}

// SatisfiedEntry is a durable log entry whose DURABLE_ENTRY_SATISFIED event is written and that
// is ready to be sent to its worker.
type SatisfiedEntry struct {
	Waiter
	TenantID        uuid.UUID
	InvocationCount int32
	// SatisfiedOrder is the entry's place in the order its task's entries were satisfied; zero
	// when the deliverer could not know it.
	SatisfiedOrder int64
	Status         string
	Payload        []byte
	Trace          map[string]string
}

// DeliveredMessage names an assignment message a dispatcher has delivered and still has to
// delete. It is deleted by the transaction that writes the first thing the worker says about the
// task, instead of in a transaction of its own.
type DeliveredMessage struct {
	Topic string
	ID    int64
}

// TaskInfo routes a worker's event for a task.
type TaskInfo struct {
	Namespace  string
	IsDurable  bool
	ConfigName string
	Waiter     *Waiter
	// durable tasks: the current invocation and the last node of its log
	InvocationCount int32
	LatestNodeID    int64
}

func nullInt4(i *int32) pgtype.Int4 {
	if i == nil {
		return pgtype.Int4{}
	}

	return pgtype.Int4{Int32: *i, Valid: true}
}

// nilIfEmpty: an absent JSON value is nil in a payload, so that it is left out of the event and NULL
// in the view.
func nilIfEmpty(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}

	return b
}

func nullTextPtr(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}

	return pgtype.Text{String: *s, Valid: true}
}

// A command is one transaction: it locks the rows of the existing topics it writes, appends its
// events, projects them onto the views from their payloads alone, and hands the namespace's
// scheduler its messages.
//
// Locks are taken before any event id is allocated, so a topic's events get ids in the order their
// transactions commit, and nothing lands on a task's topic after its final event. The order is a
// task's active row, then its parent's active row, then the parent's durable log row: a task before
// its parent, so the locks of two commands cannot form a cycle.

// event is one event a command appends to the log.
type event struct {
	topic   uuid.UUID
	payload EventPayload
	// id is set once the event is in the log
	id int64
}

type lockRequest struct {
	taskID uuid.UUID
	// durable also locks the task's durable log row
	durable bool
}

type lockedTask struct {
	active  bool
	attempt int32
	// log is the durable log row, for a durable request of an active task
	log *sqlcv2.LockDurableLogRow
}

// lock locks the rows of the requests, in order, in one round trip.
func (r *viewController) lock(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, reqs ...lockRequest) ([]lockedTask, error) {
	p := NewPipeline()
	res := make([]lockedTask, len(reqs))
	reads := make([]func() error, 0, 2*len(reqs))

	for i, req := range reqs {
		l := &res[i]
		active := r.queries.LockActiveTask(ctx, p.DB(), []sqlcv2.LockActiveTaskParams{{TaskID: req.taskID, TenantID: tenantID}})

		reads = append(reads, func() (err error) {
			active.QueryRow(func(_ int, attempt int32, rowErr error) {
				switch {
				case rowErr == nil:
					l.active, l.attempt = true, attempt
				case !errors.Is(rowErr, pgx.ErrNoRows):
					err = rowErr
				}
			})

			return err
		})

		if req.durable {
			log := r.queries.LockDurableLog(ctx, p.DB(), []sqlcv2.LockDurableLogParams{{TaskID: req.taskID, TenantID: tenantID}})

			reads = append(reads, func() (err error) {
				log.QueryRow(func(_ int, row *sqlcv2.LockDurableLogRow, rowErr error) {
					switch {
					case rowErr == nil:
						l.log = row
					// the log row is created and deleted with the active row
					case l.active || !errors.Is(rowErr, pgx.ErrNoRows):
						err = fmt.Errorf("could not lock the durable log of task %s: %w", req.taskID, rowErr)
					}
				})

				return err
			})
		}
	}

	if err := p.Send(ctx, tx); err != nil {
		return nil, err
	}

	for _, read := range reads {
		if err := read(); err != nil {
			_ = p.Close()
			return nil, err
		}
	}

	return res, p.Close()
}

// checkAttempt: a write for a task applies while it is active, and only to the attempt the worker
// named, when it named one.
func checkAttempt(taskID uuid.UUID, l lockedTask, attempt *int32) error {
	if !l.active {
		return fmt.Errorf("task %s: %w", taskID, errTaskNotActive)
	}

	if attempt != nil && *attempt != l.attempt {
		return fmt.Errorf("task %s is on attempt %d, not %d: %w", taskID, l.attempt, *attempt, errTaskNotActive)
	}

	return nil
}

// appendEvents inserts the events into the log, in order and in one round trip, and sets their ids.
func (r *viewController) appendEvents(ctx context.Context, tx pgx.Tx, place Placement, tenantID uuid.UUID, events ...*event) error {
	params := make([]sqlcv2.InsertEventParams, len(events))

	for i, e := range events {
		payload, err := EncodePayload(e.payload)

		if err != nil {
			return err
		}

		params[i] = sqlcv2.InsertEventParams{TenantID: tenantID, TopicID: e.topic, Kind: int16(e.payload.EventKind()), Payload: payload}
	}

	var err error

	r.queries.InsertEvent(ctx, sqlcv2.ChunkDB(tx, place.ChunkID), params).QueryRow(func(i int, id int64, rowErr error) {
		if rowErr != nil {
			if err == nil {
				err = rowErr
			}

			return
		}

		events[i].id = id
	})

	return err
}

// project queues onto p the view writes of the events: what a replay of each event's payload gives.
func (r *viewController) project(ctx context.Context, p *Pipeline, tenantID uuid.UUID, namespace string, chunkID int64, events ...*event) {
	for _, e := range events {
		switch pl := e.payload.(type) {
		case *TaskCreatedPayload:
			r.queries.InsertActiveTask(ctx, p.DB(), []sqlcv2.InsertActiveTaskParams{{
				ID:                 e.topic,
				TenantID:           tenantID,
				Namespace:          pl.Namespace,
				ConfigID:           pl.ConfigID,
				RootTaskID:         pl.RootTaskID,
				ParentTaskID:       pl.ParentTaskID,
				ChildIndex:         nullInt4(pl.ChildIndex),
				ChildKey:           nullTextPtr(pl.ChildKey),
				DisplayName:        pl.DisplayName,
				ActionID:           pl.ActionID,
				Queue:              pl.Queue,
				Priority:           pl.Priority,
				ScheduleTimeoutAt:  pgtype.Timestamptz{Time: pl.ScheduleTimeoutAt, Valid: true},
				TriggeringEventID:  pl.TriggeringEventID,
				AdditionalMetadata: pl.AdditionalMetadata,
				EventID:            e.id,
				ChunkID:            chunkID,
			}})

			if pl.IsDurable {
				r.queries.InsertDurableLogView(ctx, p.DB(), []sqlcv2.InsertDurableLogViewParams{{
					TaskID:    e.topic,
					TenantID:  tenantID,
					Namespace: pl.Namespace,
					EventID:   e.id,
					ChunkID:   chunkID,
				}})
			}

		case *TaskStartedPayload:
			r.queries.UpdateActiveTaskStarted(ctx, p.DB(), []sqlcv2.UpdateActiveTaskStartedParams{{
				StartedAt: pgtype.Timestamptz{Time: pl.StartedAt, Valid: true},
				EventID:   e.id,
				ChunkID:   chunkID,
				ID:        e.topic,
			}})

		case *TaskCompletedPayload:
			r.projectFinal(ctx, p, e, chunkID, sqlcv2.V2TaskFinalStatusCOMPLETED, nil)

		case *TaskFailedPayload:
			r.projectFinal(ctx, p, e, chunkID, sqlcv2.V2TaskFinalStatusFAILED, &pl.ErrorMessage)

		case *DurableEntryCreatedPayload:
			r.queries.UpdateDurableLogViewEntryCreated(ctx, p.DB(), []sqlcv2.UpdateDurableLogViewEntryCreatedParams{{
				NodeID:          pl.NodeID,
				InvocationCount: pl.InvocationCount,
				EventID:         e.id,
				ChunkID:         chunkID,
				TaskID:          e.topic,
			}})

			r.queries.InsertWaitCondition(ctx, p.DB(), []sqlcv2.InsertWaitConditionParams{{
				TenantID:        tenantID,
				Namespace:       namespace,
				TaskID:          e.topic,
				DurableNodeID:   pl.NodeID,
				OrGroupID:       pl.OrGroupID,
				ReadableDataKey: pl.ReadableDataKey,
				WaitForTaskID:   pl.ChildTaskID,
			}})

		case *DurableEntrySatisfiedPayload:
			r.queries.UpdateDurableLogViewEntrySatisfied(ctx, p.DB(), []sqlcv2.UpdateDurableLogViewEntrySatisfiedParams{{
				SatisfiedOrder: pl.SatisfiedOrder,
				EventID:        e.id,
				ChunkID:        chunkID,
				TaskID:         e.topic,
			}})

			r.queries.DeleteWaitCondition(ctx, p.DB(), []sqlcv2.DeleteWaitConditionParams{{
				TaskID:        e.topic,
				DurableNodeID: pl.NodeID,
				WaitForTaskID: pl.ChildTaskID,
			}})

		case *UserEventReceivedPayload:
			// no view row
		}
	}
}

// projectFinal moves the task's active row to the finalized view and drops its durable log row and
// wait conditions, if it has any.
func (r *viewController) projectFinal(ctx context.Context, p *Pipeline, e *event, chunkID int64, status sqlcv2.V2TaskFinalStatus, errorMessage *string) {
	r.queries.FinalizeTask(ctx, p.DB(), []sqlcv2.FinalizeTaskParams{{
		ID:           e.topic,
		Status:       status,
		ErrorMessage: nullTextPtr(errorMessage),
		EventID:      e.id,
		ChunkID:      chunkID,
	}})

	r.queries.DeleteDurableLogView(ctx, p.DB(), []uuid.UUID{e.topic})
	r.queries.DeleteWaitConditionsForTask(ctx, p.DB(), []uuid.UUID{e.topic})
}

func (r *viewController) deleteDelivered(ctx context.Context, p *Pipeline, delivered *DeliveredMessage) {
	if delivered != nil {
		r.queries.DeleteOutboxMessageInBatch(ctx, p.DB(), []sqlcv2.DeleteOutboxMessageInBatchParams{{Topic: delivered.Topic, ID: delivered.ID}})
	}
}

// flush sends the writes queued on p, the scheduler messages of pubs among them, in one round trip.
func flush(ctx context.Context, tx pgx.Tx, p *Pipeline, pubs *Publications) error {
	if err := p.Send(ctx, tx); err != nil {
		return err
	}

	readErr := pubs.Read()

	if err := p.Close(); err != nil {
		return err
	}

	return readErr
}

func (r *viewController) CreateTasks(ctx context.Context, tenantID uuid.UUID, namespace string, userEvent *UserEvent, tasks []CreateTaskOpts) error {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-create-tasks")
	defer span.End()

	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "v2.tasks", Value: len(tasks)})

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	now := time.Now()

	err = r.inTx(ctx, func(tx pgx.Tx) (*Publications, error) {
		// The spawns of a request come from one durable task. They apply while it is active, from its
		// current invocation, and each extends its log by one node.
		var parent lockedTask
		var spawner *DurableSpawn

		for i := range tasks {
			s := tasks[i].Spawn

			if s == nil {
				continue
			}

			if spawner == nil {
				spawner = s

				locked, err := r.lock(ctx, tx, tenantID, lockRequest{taskID: s.ParentTaskID, durable: true})

				if err != nil {
					return nil, err
				}

				parent = locked[0]

				if err := checkAttempt(s.ParentTaskID, parent, s.ParentAttempt); err != nil {
					return nil, err
				}
			}

			if s.ParentTaskID != spawner.ParentTaskID {
				return nil, fmt.Errorf("one request spawns from durable tasks %s and %s", spawner.ParentTaskID, s.ParentTaskID)
			}

			if parent.log.InvocationCount != s.InvocationCount {
				return nil, fmt.Errorf("durable task %s is on invocation %d, not %d: %w", s.ParentTaskID, parent.log.InvocationCount, s.InvocationCount, errStaleInvocation)
			}

			if parent.log.LatestNodeID != s.NodeID-1 {
				return nil, fmt.Errorf("durable task %s log is at node %d, not %d: %w", s.ParentTaskID, parent.log.LatestNodeID, s.NodeID-1, errStaleInvocation)
			}

			parent.log.LatestNodeID = s.NodeID
		}

		var events []*event

		if userEvent != nil {
			events = append(events, &event{topic: userEvent.ID, payload: &UserEventReceivedPayload{
				Namespace:          namespace,
				Key:                userEvent.Key,
				Payload:            userEvent.Payload,
				AdditionalMetadata: nilIfEmpty(userEvent.AdditionalMetadata),
			}})
		}

		created := make([]*event, len(tasks))

		for i := range tasks {
			t := &tasks[i]

			var waiter *DurableWaiter

			if s := t.Spawn; s != nil {
				if s.ParentStartedAt != nil {
					events = append(events, &event{topic: s.ParentTaskID, payload: &TaskStartedPayload{
						Attempt:   parent.attempt,
						StartedAt: *s.ParentStartedAt,
					}})
				}

				events = append(events, &event{topic: s.ParentTaskID, payload: &DurableEntryCreatedPayload{
					NodeID:          s.NodeID,
					InvocationCount: s.InvocationCount,
					Kind:            "RUN",
					ChildTaskID:     t.ID,
					ReadableDataKey: t.Config.Name,
					OrGroupID:       t.ID,
				}})

				waiter = &DurableWaiter{ParentTaskID: s.ParentTaskID, NodeID: s.NodeID}
			}

			created[i] = &event{topic: t.ID, payload: &TaskCreatedPayload{
				Namespace:          namespace,
				ConfigID:           t.Config.ID,
				IsDurable:          t.Config.IsDurable(),
				RootTaskID:         t.RootTaskID,
				ParentTaskID:       t.ParentTaskID,
				ChildIndex:         t.ChildIndex,
				ChildKey:           t.ChildKey,
				DisplayName:        t.Config.Name,
				ActionID:           t.Config.ActionID,
				Queue:              t.Config.ActionID,
				Priority:           t.Config.Priority,
				ScheduleTimeoutAt:  now.Add(t.Config.ScheduleTimeout),
				TriggeringEventID:  t.TriggeringEventID,
				AdditionalMetadata: nilIfEmpty(t.AdditionalMetadata),
				Waiter:             waiter,
				Input:              t.Input,
			}}

			events = append(events, created[i])
		}

		if err := r.appendEvents(ctx, tx, place, tenantID, events...); err != nil {
			return nil, err
		}

		p, pubs := NewPipeline(), r.outbox.NewPublications()
		r.project(ctx, p, tenantID, namespace, place.ChunkID, events...)

		for i, t := range tasks {
			msg := &SchedulerMessage{
				Kind:     SchedulerMessageTaskCreated,
				Trace:    telemetry.GetCarrier(ctx),
				EventID:  created[i].id,
				ChunkID:  place.ChunkID,
				TaskID:   t.ID,
				ActionID: t.Config.ActionID,
				Priority: t.Config.Priority,
				SlotType: t.Config.SlotType(),
			}

			if t.Spawn != nil {
				msg.Waiter = &Waiter{TaskID: t.Spawn.ParentTaskID, NodeID: t.Spawn.NodeID}
				r.deleteDelivered(ctx, p, t.Spawn.ParentDelivered)
			}

			if err := pubs.Add(ctx, p, SchedulerTopic(tenantID, namespace), msg); err != nil {
				return nil, err
			}
		}

		return pubs, flush(ctx, tx, p, pubs)
	})

	if err != nil {
		return fmt.Errorf("could not create tasks: %w", err)
	}

	return nil
}

func (r *viewController) ReadInput(ctx context.Context, msg *DispatchMessage) ([]byte, error) {
	ev, err := r.queries.GetEvent(ctx, sqlcv2.ChunkDB(r.pool, msg.CreatedChunkID), sqlcv2.GetEventParams{
		TenantID: msg.TenantID,
		TopicID:  msg.TaskID,
		ID:       msg.CreatedEventID,
	})

	if err != nil {
		return nil, fmt.Errorf("could not read the input of task %s: %w", msg.TaskID, err)
	}

	pl, err := DecodePayload(EventKind(ev.Kind), ev.Payload)

	if err != nil {
		return nil, fmt.Errorf("could not read the input of task %s: %w", msg.TaskID, err)
	}

	created, ok := pl.(*TaskCreatedPayload)

	if !ok {
		return nil, fmt.Errorf("event %d of task %s is not its TASK_CREATED", msg.CreatedEventID, msg.TaskID)
	}

	return created.Input, nil
}

// finalOutput is what a task's final event gives the entry the task satisfies: its output, or the
// failure's message.
func finalOutput(kind int16, payload []byte) ([]byte, error) {
	pl, err := DecodePayload(EventKind(kind), payload)

	if err != nil {
		return nil, err
	}

	switch pl := pl.(type) {
	case *TaskCompletedPayload:
		return pl.Output, nil
	case *TaskFailedPayload:
		return []byte(pl.ErrorMessage), nil
	default:
		return nil, fmt.Errorf("event kind %d is not a final event", kind)
	}
}

func (r *viewController) ReadSatisfiedEntries(ctx context.Context, msgs []*DispatchMessage) ([]*SatisfiedEntry, error) {
	type queued struct {
		msg        *DispatchMessage
		invocation *sqlcv2.GetDurableInvocationBatchResults
		payload    *sqlcv2.GetEventPayloadBatchResults
	}

	p := NewPipeline()
	qs := make([]queued, 0, len(msgs))

	for _, msg := range msgs {
		qs = append(qs, queued{
			msg:        msg,
			invocation: r.queries.GetDurableInvocation(ctx, p.DB(), []uuid.UUID{msg.TaskID}),
			payload: r.queries.GetEventPayload(ctx, p.Chunk(msg.SatisfiedChunkID), []sqlcv2.GetEventPayloadParams{{
				TenantID: msg.TenantID,
				TopicID:  msg.SatisfiedByTask,
				ID:       msg.SatisfiedEventID,
			}}),
		})
	}

	if err := p.Send(ctx, r.pool); err != nil {
		return nil, err
	}

	res := make([]*SatisfiedEntry, 0, len(qs))

	var readErr error

	for _, q := range qs {
		e := &SatisfiedEntry{
			Waiter:   Waiter{TaskID: q.msg.TaskID, NodeID: q.msg.NodeID},
			TenantID: q.msg.TenantID,
			Status:   q.msg.SatisfiedStatus,
			Trace:    q.msg.Trace,
		}

		found := false

		q.invocation.QueryRow(func(_ int, row *sqlcv2.GetDurableInvocationRow, err error) {
			if err != nil {
				if !errors.Is(err, pgx.ErrNoRows) && readErr == nil {
					readErr = err
				}

				return
			}

			found = true
			e.InvocationCount = row.InvocationCount
		})

		q.payload.QueryRow(func(_ int, row *sqlcv2.GetEventPayloadRow, err error) {
			if err == nil {
				e.Payload, err = finalOutput(row.Kind, row.Payload)
			}

			if err != nil && readErr == nil {
				readErr = fmt.Errorf("could not read the output of task %s: %w", q.msg.SatisfiedByTask, err)
			}
		})

		// no durable log row: the waiting task is already final
		if found {
			res = append(res, e)
		}
	}

	if err := p.Close(); err != nil {
		return nil, err
	}

	if readErr != nil {
		return nil, readErr
	}

	return res, nil
}

func (r *viewController) StartTask(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, attempt *int32, delivered *DeliveredMessage) error {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-start-task")
	defer span.End()

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	err = r.inTx(ctx, func(tx pgx.Tx) (*Publications, error) {
		locked, err := r.lock(ctx, tx, tenantID, lockRequest{taskID: taskID})

		if err != nil {
			return nil, err
		}

		if err := checkAttempt(taskID, locked[0], attempt); err != nil {
			return nil, err
		}

		started := &event{topic: taskID, payload: &TaskStartedPayload{Attempt: locked[0].attempt, StartedAt: time.Now()}}

		if err := r.appendEvents(ctx, tx, place, tenantID, started); err != nil {
			return nil, err
		}

		p := NewPipeline()
		r.project(ctx, p, tenantID, namespace, place.ChunkID, started)
		r.deleteDelivered(ctx, p, delivered)

		return nil, p.Run(ctx, tx)
	})

	// the task finished before its start was recorded: nothing to add
	if IsTaskNotActive(err) {
		return nil
	}

	return err
}

func (r *viewController) FinalizeTask(ctx context.Context, tenantID uuid.UUID, namespace string, opts FinalizeTaskOpts) (*SatisfiedEntry, error) {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-finalize-task")
	defer span.End()

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return nil, err
	}

	var res *SatisfiedEntry

	err = r.inTx(ctx, func(tx pgx.Tx) (*Publications, error) {
		reqs := []lockRequest{{taskID: opts.TaskID}}

		if opts.Waiter != nil {
			reqs = append(reqs, lockRequest{taskID: opts.Waiter.TaskID, durable: true})
		}

		locked, err := r.lock(ctx, tx, tenantID, reqs...)

		if err != nil {
			return nil, err
		}

		// a task is finalized once: a second report finds no active row
		if err := checkAttempt(opts.TaskID, locked[0], opts.Attempt); err != nil {
			return nil, err
		}

		attempt := locked[0].attempt

		var final EventPayload

		switch opts.Status {
		case TaskFinalStatusCompleted:
			final = &TaskCompletedPayload{Attempt: attempt, Output: opts.Payload}
		case TaskFinalStatusFailed:
			failed := &TaskFailedPayload{Attempt: attempt}

			if opts.ErrorMessage != nil {
				failed.ErrorMessage = *opts.ErrorMessage
			}

			final = failed
		default:
			// cancelling is the scheduler's write, not a worker's report
			return nil, fmt.Errorf("a worker cannot finalize a task as %q", opts.Status)
		}

		var events []*event

		if opts.StartedAt != nil {
			events = append(events, &event{topic: opts.TaskID, payload: &TaskStartedPayload{Attempt: attempt, StartedAt: *opts.StartedAt}})
		}

		finalEvent := &event{topic: opts.TaskID, payload: final}
		events = append(events, finalEvent)

		if err := r.appendEvents(ctx, tx, place, tenantID, events...); err != nil {
			return nil, err
		}

		msg := &SchedulerMessage{
			Kind:    SchedulerMessageTaskFinalized,
			Trace:   telemetry.GetCarrier(ctx),
			EventID: finalEvent.id,
			ChunkID: place.ChunkID,
			TaskID:  opts.TaskID,
			Status:  string(opts.Status),
		}

		// The task's end satisfies the entry of the task that waits on it, in this transaction, so
		// there is no state in which the task is final and the entry is not. A waiting task that is
		// already final takes no event after its final one, and has nobody left to tell.
		if opts.Waiter != nil && locked[1].active {
			parent := locked[1]

			satisfied := &DurableEntrySatisfiedPayload{
				NodeID:          opts.Waiter.NodeID,
				SatisfiedOrder:  parent.log.LatestSatisfiedOrder + 1,
				ChildTaskID:     opts.TaskID,
				Status:          string(opts.Status),
				ChildFinalEvent: EventRef{ChunkID: place.ChunkID, EventID: finalEvent.id},
			}

			satisfiedEvent := &event{topic: opts.Waiter.TaskID, payload: satisfied}

			if err := r.appendEvents(ctx, tx, place, tenantID, satisfiedEvent); err != nil {
				return nil, err
			}

			events = append(events, satisfiedEvent)

			if opts.DeliversLocally != nil && opts.DeliversLocally(opts.Waiter.TaskID) {
				res = &SatisfiedEntry{
					Waiter:          *opts.Waiter,
					TenantID:        tenantID,
					InvocationCount: parent.log.InvocationCount,
					SatisfiedOrder:  satisfied.SatisfiedOrder,
					Status:          string(opts.Status),
					Payload:         opts.Payload,
					Trace:           msg.Trace,
				}
			} else {
				// the caller does not hold the waiter's durable stream: the scheduler routes the delivery
				msg.Undelivered = opts.Waiter
			}
		}

		p, pubs := NewPipeline(), r.outbox.NewPublications()
		r.project(ctx, p, tenantID, namespace, place.ChunkID, events...)
		r.deleteDelivered(ctx, p, opts.Delivered)

		if err := pubs.Add(ctx, p, SchedulerTopic(tenantID, namespace), msg); err != nil {
			return nil, err
		}

		return pubs, flush(ctx, tx, p, pubs)
	})

	if IsTaskNotActive(err) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("could not finalize task %s: %w", opts.TaskID, err)
	}

	return res, nil
}

func (r *viewController) GetTaskInfo(ctx context.Context, tenantID, taskID uuid.UUID) (*TaskInfo, error) {
	row, err := r.queries.GetActiveTaskInfo(ctx, r.pool, sqlcv2.GetActiveTaskInfoParams{ID: taskID, TenantID: tenantID})

	if err != nil {
		return nil, err
	}

	info := &TaskInfo{
		Namespace:       row.Namespace,
		IsDurable:       row.IsDurable,
		ConfigName:      row.ConfigName,
		InvocationCount: row.InvocationCount.Int32,
		LatestNodeID:    row.LatestNodeID.Int64,
	}

	waiter, err := r.queries.GetTaskWaiter(ctx, r.pool, sqlcv2.GetTaskWaiterParams{WaitForTaskID: taskID, TenantID: tenantID})

	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	if err == nil && waiter.DurableNodeID.Valid {
		info.Waiter = &Waiter{TaskID: waiter.TaskID, NodeID: waiter.DurableNodeID.Int64}
	}

	return info, nil
}
