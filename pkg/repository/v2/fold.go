package v2

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// TaskState is a task topic's rows in the four views (v2_active_runs, v2_finalized_runs,
// v2_durable_log_view, v2_wait_condition) as far as the log determines them. A nil row does not
// exist. Every event of a task's topic changes only that task's rows, so a task's state is the
// fold of its own topic and nothing else.
//
// The ingest commands' SQL view updates state the same rules a second time, inside the write
// batch; package foldcheck drives the commands against Postgres and checks the two agree.
//
// Not here: the tenant (the namespace's), chunk_ranges, the columns derived from the task's
// version (display_name, schedule_timeout_at, v2_wait_condition.readable_data_key) and the
// columns only the scheduler writes (worker_id, the retry counts, invocation_count, ...).
type TaskState struct {
	Active    *ActiveRun
	Finalized *FinalizedRun
	Durable   *DurableLog
	// Waits are the task's open wait conditions, in the order their entries were created.
	Waits []WaitCondition
}

type ActiveRun struct {
	LastEventID         int64
	CreatedEventID      int64
	Namespace           string
	TaskVersionID       uuid.UUID
	Status              sqlcv2.V2RunStatus
	RootTaskID          uuid.UUID
	ParentTaskID        *uuid.UUID
	ChildIndex          *int32
	ChildKey            *string
	ActionID            string
	Queue               string
	Priority            int32
	Sticky              sqlcv2.V2StickyStrategy
	DesiredWorkerID     *uuid.UUID
	DesiredWorkerLabels json.RawMessage
	TriggeringEventID   *uuid.UUID
	AdditionalMetadata  json.RawMessage
	StartedAt           *time.Time
}

type FinalizedRun struct {
	LastEventID      int64
	CreatedEventID   int64
	FinalizedEventID int64
	Namespace        string
	TaskVersionID    uuid.UUID
	Status           sqlcv2.V2RunFinalStatus
	RootTaskID       uuid.UUID
	ParentTaskID     *uuid.UUID
	ChildIndex       *int32
	ChildKey         *string
	StartedAt        *time.Time
	FinalizedAt      time.Time
	ErrorMessage     *string
}

type DurableLog struct {
	LastEventID          int64
	LatestNodeID         int64
	LatestSatisfiedOrder int64
}

// WaitCondition is a TASK_COMPLETION wait of a durable task on a child it spawned. Its pointer is
// the DURABLE_ENTRY_CREATED that registered it, on the waiting task's topic.
type WaitCondition struct {
	LastEventID   int64
	DurableNodeID int64
	WaitForTaskID uuid.UUID
}

var finalStatuses = map[EventKind]sqlcv2.V2RunFinalStatus{
	EventKindTaskCompleted: sqlcv2.V2RunFinalStatusCOMPLETED,
	EventKindTaskFailed:    sqlcv2.V2RunFinalStatusFAILED,
	EventKindTaskCancelled: sqlcv2.V2RunFinalStatusCANCELLED,
	EventKindTaskSkipped:   sqlcv2.V2RunFinalStatusSKIPPED,
}

// Apply folds one event of the task's topic into the state. It reads the event's kind, id and
// header only: no clock, no I/O, no lookup, so the same events give the same state wherever they
// are folded. An event at or below the pointer of the row it would change is a no-op (the views'
// pointer rule), which makes applying a batch twice, or a wake-up after the tail read it, safe.
//
// A kind without a rule panics: the fold would otherwise drift from the log in silence.
func (s *TaskState) Apply(ev EventRow) {
	switch ev.Kind {
	case EventKindTaskCreated:
		if s.Active != nil || s.Finalized != nil {
			return
		}

		h := decodeHeader[taskCreatedHeader](ev)

		s.Active = &ActiveRun{
			LastEventID:         ev.ID,
			CreatedEventID:      ev.ID,
			Namespace:           h.Namespace,
			TaskVersionID:       h.TaskVersionID,
			Status:              sqlcv2.V2RunStatusQUEUED,
			RootTaskID:          h.RootTaskID,
			ParentTaskID:        h.ParentTaskID,
			ChildIndex:          h.ChildIndex,
			ChildKey:            h.ChildKey,
			ActionID:            h.ActionID,
			Queue:               h.Queue,
			Priority:            h.Priority,
			Sticky:              h.Sticky,
			DesiredWorkerID:     h.DesiredWorker,
			DesiredWorkerLabels: h.DesiredWorkerLabels,
			AdditionalMetadata:  h.AdditionalMetadata,
		}

		if h.Trigger != nil {
			s.Active.TriggeringEventID = &h.Trigger.EventID
		}

		// The header does not say the version is durable; the slot type is a function of the
		// version's kind (TaskConfig.SlotType), so it stands in for it.
		if h.SlotType == SlotTypeDurable {
			s.Durable = &DurableLog{LastEventID: ev.ID}
		}

	case EventKindTaskStarted:
		if s.Active == nil || ev.ID <= s.Active.LastEventID {
			return
		}

		h := decodeHeader[reportHeader](ev)

		s.Active.Status = sqlcv2.V2RunStatusRUNNING
		s.Active.StartedAt = &h.At
		s.Active.LastEventID = ev.ID

	case EventKindTaskCompleted, EventKindTaskFailed, EventKindTaskCancelled, EventKindTaskSkipped:
		if s.Active == nil || ev.ID <= s.Active.LastEventID {
			return
		}

		h := decodeHeader[reportHeader](ev)
		a := s.Active

		s.Finalized = &FinalizedRun{
			LastEventID:      ev.ID,
			CreatedEventID:   a.CreatedEventID,
			FinalizedEventID: ev.ID,
			Namespace:        a.Namespace,
			TaskVersionID:    a.TaskVersionID,
			Status:           finalStatuses[ev.Kind],
			RootTaskID:       a.RootTaskID,
			ParentTaskID:     a.ParentTaskID,
			ChildIndex:       a.ChildIndex,
			ChildKey:         a.ChildKey,
			StartedAt:        a.StartedAt,
			FinalizedAt:      h.At,
			ErrorMessage:     h.Error,
		}

		// a final task has no live rows: its durable log and the waits on its children go with it
		s.Active, s.Durable, s.Waits = nil, nil, nil

	case EventKindDurableEntryCreated:
		if s.Durable == nil || ev.ID <= s.Durable.LastEventID {
			return
		}

		h := decodeHeader[durableEntryHeader](ev)

		if h.Kind != "RUN" {
			panic(fmt.Sprintf("v2 fold: event %d: no rule for durable entry kind %q", ev.ID, h.Kind))
		}

		s.Durable.LatestNodeID = h.NodeID
		s.Durable.LastEventID = ev.ID
		s.Waits = append(s.Waits, WaitCondition{LastEventID: ev.ID, DurableNodeID: h.NodeID, WaitForTaskID: h.TaskID})

	case EventKindDurableEntrySatisfied:
		if s.Durable == nil || ev.ID <= s.Durable.LastEventID {
			return
		}

		h := decodeHeader[durableEntryHeader](ev)

		s.Durable.LatestSatisfiedOrder++
		s.Durable.LastEventID = ev.ID

		for i, w := range s.Waits {
			if w.DurableNodeID == h.NodeID && w.WaitForTaskID == h.TaskID {
				s.Waits = append(s.Waits[:i:i], s.Waits[i+1:]...)
				break
			}
		}

	case EventKindUserEventReceived:
		// a user event's own topic: it has no task rows

	case EventKindTaskAssigned, EventKindTaskRequeued, EventKindTaskAssignmentLost, EventKindDurableInvocationStarted:
		// the scheduler's events: ingest does not write them, so no SQL states a rule to check yet
		panic(fmt.Sprintf("v2 fold: event %d: no rule for kind %d", ev.ID, ev.Kind))

	case EventKindWorkerRegistered, EventKindWorkerUp, EventKindWorkerDown, EventKindWorkerLabelsPut,
		EventKindWorkerSlotsPut, EventKindWorkerActionsPut, EventKindWorkerDeleted, EventKindWorkerHeartbeat:
		panic(fmt.Sprintf("v2 fold: event %d: kind %d is a worker's, not a task's", ev.ID, ev.Kind))

	default:
		panic(fmt.Sprintf("v2 fold: event %d: unknown kind %d", ev.ID, ev.Kind))
	}
}

// decodeHeader reads an event's header as its kind's type. Every header in the log was written
// by this package from the same types, so one that does not decode is a bug and panics.
func decodeHeader[H any](ev EventRow) H {
	var h H

	if err := json.Unmarshal(ev.Header, &h); err != nil {
		panic(fmt.Sprintf("v2 fold: event %d (kind %d): undecodable header %q: %v", ev.ID, ev.Kind, ev.Header, err))
	}

	return h
}
