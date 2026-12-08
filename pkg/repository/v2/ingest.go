package v2

import (
	"context"
	"encoding/json"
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
	ID      uuid.UUID
	Key     string
	Payload []byte
}

// DurableSpawn ties a new task to the durable log entry of the parent that spawned it.
type DurableSpawn struct {
	ParentTaskID    uuid.UUID
	InvocationCount int32
	NodeID          int64
	// ParentStartedAt is set when the parent's start report has not been written yet (it is
	// being held back, see the dispatcher's start linger): TASK_STARTED is appended to the
	// parent's topic in this batch, which is also the worker's acknowledgement of the assignment.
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
	IsDurable    bool
	// Waiter is the durable log entry waiting on the task, satisfied in the same batch.
	Waiter *Waiter
	// Attempt, when the worker named one, must be the task's current attempt.
	Attempt *int32
	// StartedAt is set when the worker's start report has not been written yet (it arrived just
	// ahead of this one and was held back for it): TASK_STARTED is appended in this batch,
	// ahead of the final event.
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
// delete. It is deleted in the batch that writes the first thing the worker says about the task,
// instead of in a transaction of its own.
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

// finalEventKinds is the lifecycle event that carries each final status.
var finalEventKinds = map[TaskFinalStatus]EventKind{
	sqlcv2.V2TaskFinalStatusCOMPLETED: EventKindTaskCompleted,
	sqlcv2.V2TaskFinalStatusFAILED:    EventKindTaskFailed,
	sqlcv2.V2TaskFinalStatusCANCELLED: EventKindTaskCancelled,
}

type durableEntryPayload struct {
	NodeID          int64     `json:"node_id"`
	InvocationCount int32     `json:"invocation_count,omitempty"`
	Kind            string    `json:"kind,omitempty"`
	TaskID          uuid.UUID `json:"task_id"`
	Status          string    `json:"status,omitempty"`
	ChunkID         int64     `json:"chunk_id,omitempty"`
	EventID         int64     `json:"event_id,omitempty"`
}

func nullInt4(i *int32) pgtype.Int4 {
	if i == nil {
		return pgtype.Int4{}
	}

	return pgtype.Int4{Int32: *i, Valid: true}
}

func nullTextPtr(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}

	return pgtype.Text{String: *s, Valid: true}
}

func nullTimestamptz(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}

	return pgtype.Timestamptz{Time: *t, Valid: true}
}

func (r *viewController) CreateTasks(ctx context.Context, tenantID uuid.UUID, namespace string, event *UserEvent, tasks []CreateTaskOpts) error {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-create-tasks")
	defer span.End()

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	p := NewPipeline()
	pubs := r.outbox.NewPublications()
	topic := SchedulerTopic(tenantID, namespace)
	now := time.Now()

	if event != nil {
		r.log.Append(ctx, p, place, tenantID, event.ID, EventKindUserEventReceived, event.Payload)
	}

	for i := range tasks {
		t := &tasks[i]

		if t.Spawn != nil {
			entry, err := json.Marshal(durableEntryPayload{NodeID: t.Spawn.NodeID, InvocationCount: t.Spawn.InvocationCount, Kind: "RUN", TaskID: t.ID})

			if err != nil {
				return err
			}

			if t.Spawn.ParentStartedAt != nil {
				// the active row before the durable log row: the order every writer locks them in
				r.queries.LockTask(ctx, p.DB(), []sqlcv2.LockTaskParams{{TenantID: tenantID, TaskID: t.Spawn.ParentTaskID, Attempt: nullInt4(t.Spawn.ParentAttempt)}})
				r.log.Append(ctx, p, place, tenantID, t.Spawn.ParentTaskID, EventKindTaskStarted, nil)
				r.queries.UpdateActiveTaskStarted(ctx, p.DB(), []sqlcv2.UpdateActiveTaskStartedParams{{
					EventSequence: place.EventSequence,
					ChunkID:       place.ChunkID,
					ID:            t.Spawn.ParentTaskID,
				}})
				r.deleteDelivered(ctx, p, t.Spawn.ParentDelivered)
			}

			// the parent's log row: the current invocation, extending the log at its end
			r.queries.LockDurableTask(ctx, p.DB(), []sqlcv2.LockDurableTaskParams{{
				TenantID:        tenantID,
				TaskID:          t.Spawn.ParentTaskID,
				InvocationCount: t.Spawn.InvocationCount,
				LatestNodeID:    t.Spawn.NodeID - 1,
			}})

			r.log.Append(ctx, p, place, tenantID, t.Spawn.ParentTaskID, EventKindDurableEntryCreated, entry)

			r.queries.UpdateDurableLogViewEntryCreated(ctx, p.DB(), []sqlcv2.UpdateDurableLogViewEntryCreatedParams{{
				NodeID:        t.Spawn.NodeID,
				EventSequence: place.EventSequence,
				ChunkID:       place.ChunkID,
				TaskID:        t.Spawn.ParentTaskID,
			}})

			r.queries.InsertWaitCondition(ctx, p.DB(), []sqlcv2.InsertWaitConditionParams{{
				TenantID:        tenantID,
				Namespace:       namespace,
				TaskID:          t.Spawn.ParentTaskID,
				DurableNodeID:   t.Spawn.NodeID,
				OrGroupID:       t.ID,
				ReadableDataKey: t.Config.Name,
				WaitForTaskID:   t.ID,
			}})
		}

		r.log.Append(ctx, p, place, tenantID, t.ID, EventKindTaskCreated, t.Input)

		actionID := t.Config.ActionID

		r.queries.InsertActiveTask(ctx, p.DB(), []sqlcv2.InsertActiveTaskParams{{
			ID:                 t.ID,
			TenantID:           tenantID,
			Namespace:          namespace,
			ConfigID:           t.Config.ID,
			RootTaskID:         t.RootTaskID,
			ParentTaskID:       t.ParentTaskID,
			ChildIndex:         nullInt4(t.ChildIndex),
			ChildKey:           nullTextPtr(t.ChildKey),
			DisplayName:        t.Config.Name,
			ActionID:           actionID,
			Queue:              actionID,
			Priority:           t.Config.Priority,
			ScheduleTimeoutAt:  pgtype.Timestamptz{Time: now.Add(t.Config.ScheduleTimeout), Valid: true},
			TriggeringEventID:  t.TriggeringEventID,
			AdditionalMetadata: t.AdditionalMetadata,
			EventSequence:      place.EventSequence,
			ChunkID:            place.ChunkID,
		}})

		if t.Config.IsDurable() {
			r.queries.InsertDurableLogView(ctx, p.DB(), []sqlcv2.InsertDurableLogViewParams{{
				TaskID:        t.ID,
				TenantID:      tenantID,
				Namespace:     namespace,
				EventSequence: place.EventSequence,
				ChunkID:       place.ChunkID,
			}})
		}

		msg := &SchedulerMessage{
			Kind:     SchedulerMessageTaskCreated,
			Trace:    telemetry.GetCarrier(ctx),
			ChunkID:  place.ChunkID,
			TaskID:   t.ID,
			ActionID: actionID,
			Priority: t.Config.Priority,
			SlotType: t.Config.SlotType(),
		}

		if t.Spawn != nil {
			msg.Waiter = &Waiter{TaskID: t.Spawn.ParentTaskID, NodeID: t.Spawn.NodeID}
		}

		// directly behind the task's TASK_CREATED insert, so event_id is that event
		if err := pubs.AddForEvent(ctx, p, topic, msg, place.EventSequence); err != nil {
			return err
		}
	}

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "v2.tasks", Value: len(tasks)},
		telemetry.AttributeKV{Key: "v2.statements", Value: p.Len()},
	)

	if err := p.Send(ctx, r.pool); err != nil {
		return fmt.Errorf("could not create tasks: %w", err)
	}

	readErr := pubs.Read()

	if err := p.Close(); err != nil {
		return fmt.Errorf("could not create tasks: %w", err)
	}

	if readErr != nil {
		// committed, but the inserted messages could not be read back: the scheduler finds the
		// rows on its next re-read of the topic
		r.l.Error().Err(readErr).Msg("v2 ingest: tasks created but their wake-ups could not be read")
		return nil
	}

	pubs.Publish(ctx)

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

	return ev.Payload, nil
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
			if err != nil {
				if readErr == nil {
					readErr = fmt.Errorf("could not read the output of task %s: %w", q.msg.SatisfiedByTask, err)
				}

				return
			}

			e.Payload = row.Payload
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

func (r *viewController) deleteDelivered(ctx context.Context, p *Pipeline, delivered *DeliveredMessage) {
	if delivered != nil {
		r.queries.DeleteOutboxMessageInBatch(ctx, p.DB(), []sqlcv2.DeleteOutboxMessageInBatchParams{{Topic: delivered.Topic, ID: delivered.ID}})
	}
}

func (r *viewController) StartTask(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, attempt *int32, delivered *DeliveredMessage) error {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-start-task")
	defer span.End()

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	p := NewPipeline()

	r.queries.LockTask(ctx, p.DB(), []sqlcv2.LockTaskParams{{TenantID: tenantID, TaskID: taskID, Attempt: nullInt4(attempt)}})

	r.log.Append(ctx, p, place, tenantID, taskID, EventKindTaskStarted, nil)

	r.queries.UpdateActiveTaskStarted(ctx, p.DB(), []sqlcv2.UpdateActiveTaskStartedParams{{
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
		ID:            taskID,
	}})

	r.deleteDelivered(ctx, p, delivered)

	err = p.Run(ctx, r.pool)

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

	kind, ok := finalEventKinds[opts.Status]

	if !ok {
		return nil, fmt.Errorf("no event kind for final status %s", opts.Status)
	}

	p := NewPipeline()
	pubs := r.outbox.NewPublications()
	topic := SchedulerTopic(tenantID, namespace)

	// a task is finalized once: a second attempt finds no active row and the batch fails whole
	r.queries.LockTask(ctx, p.DB(), []sqlcv2.LockTaskParams{{TenantID: tenantID, TaskID: opts.TaskID, Attempt: nullInt4(opts.Attempt)}})

	if opts.StartedAt != nil {
		r.log.Append(ctx, p, place, tenantID, opts.TaskID, EventKindTaskStarted, nil)
	}

	r.deleteDelivered(ctx, p, opts.Delivered)

	r.log.Append(ctx, p, place, tenantID, opts.TaskID, kind, opts.Payload)

	r.queries.FinalizeTask(ctx, p.DB(), []sqlcv2.FinalizeTaskParams{{
		ID:            opts.TaskID,
		Status:        opts.Status,
		StartedAt:     nullTimestamptz(opts.StartedAt),
		ErrorMessage:  nullTextPtr(opts.ErrorMessage),
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
	}})

	if opts.IsDurable {
		// the durable log row before its wait conditions: the order every writer locks them in
		r.queries.DeleteDurableLogView(ctx, p.DB(), []uuid.UUID{opts.TaskID})
		r.queries.DeleteWaitConditionsForTask(ctx, p.DB(), []uuid.UUID{opts.TaskID})
	}

	msg := &SchedulerMessage{
		Kind:    SchedulerMessageTaskFinalized,
		Trace:   telemetry.GetCarrier(ctx),
		ChunkID: place.ChunkID,
		TaskID:  opts.TaskID,
		Status:  string(opts.Status),
	}

	if opts.Waiter == nil {
		// directly behind the final event (the statements in between take nothing from the
		// sequence), so the message's event_id is that event
		if err := pubs.AddForEvent(ctx, p, topic, msg, place.EventSequence); err != nil {
			return nil, err
		}

		if err := p.Send(ctx, r.pool); err != nil {
			return nil, err
		}

		readErr := pubs.Read()

		if err := p.Close(); err != nil {
			if IsTaskNotActive(err) {
				return nil, nil
			}

			return nil, fmt.Errorf("could not finalize task %s: %w", opts.TaskID, err)
		}

		if readErr == nil {
			pubs.Publish(ctx)
		}

		return nil, nil
	}

	// The task's end satisfies the entry of the task that waits on it. Both events commit
	// together, so there is no state in which the child is final and the parent's entry is not.
	if opts.DeliversLocally == nil || !opts.DeliversLocally(opts.Waiter.TaskID) {
		// the caller does not hold the waiter's durable stream: the scheduler routes the delivery
		msg.Undelivered = opts.Waiter
	}

	// before the next insert into the log, so that the message's event_id is the final event's
	if err := pubs.AddForEvent(ctx, p, topic, msg, place.EventSequence); err != nil {
		return nil, err
	}

	// the entry references the task that satisfied it; the body is not copied
	entry, err := json.Marshal(durableEntryPayload{
		NodeID:  opts.Waiter.NodeID,
		TaskID:  opts.TaskID,
		Status:  string(opts.Status),
		ChunkID: place.ChunkID,
	})

	if err != nil {
		return nil, err
	}

	r.log.Append(ctx, p, place, tenantID, opts.Waiter.TaskID, EventKindDurableEntrySatisfied, entry)

	satisfied := r.queries.UpdateDurableLogViewEntrySatisfied(ctx, p.DB(), []sqlcv2.UpdateDurableLogViewEntrySatisfiedParams{{
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
		TaskID:        opts.Waiter.TaskID,
	}})

	r.queries.DeleteWaitCondition(ctx, p.DB(), []sqlcv2.DeleteWaitConditionParams{{
		TaskID:        opts.Waiter.TaskID,
		DurableNodeID: opts.Waiter.NodeID,
		WaitForTaskID: opts.TaskID,
	}})

	if err := p.Send(ctx, r.pool); err != nil {
		return nil, err
	}

	var (
		res     *SatisfiedEntry
		readErr error
	)

	// in queue order: the message insert comes before the satisfied update
	pubsErr := pubs.Read()

	satisfied.QueryRow(func(_ int, row *sqlcv2.UpdateDurableLogViewEntrySatisfiedRow, err error) {
		if err != nil {
			// no row: the waiting task is already final and nobody is left to tell
			if !errors.Is(err, pgx.ErrNoRows) {
				readErr = err
			}

			return
		}

		res = &SatisfiedEntry{
			Waiter:          *opts.Waiter,
			TenantID:        tenantID,
			InvocationCount: row.InvocationCount,
			SatisfiedOrder:  row.LatestSatisfiedOrder,
			Status:          string(opts.Status),
			Payload:         opts.Payload,
			Trace:           msg.Trace,
		}
	})

	if err := p.Close(); err != nil {
		if IsTaskNotActive(err) {
			return nil, nil
		}

		return nil, fmt.Errorf("could not finalize task %s: %w", opts.TaskID, err)
	}

	if pubsErr == nil {
		pubs.Publish(ctx)
	}

	if readErr != nil {
		return nil, fmt.Errorf("could not finalize task %s: %w", opts.TaskID, readErr)
	}

	if msg.Undelivered != nil {
		// handed to the scheduler
		return nil, nil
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
