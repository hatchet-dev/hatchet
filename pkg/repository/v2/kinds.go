package v2

import "github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"

// EventKind is the kind column of a log event. The canonical list lives here; the comment on
// v2_stream_event in sql/schema/v2.sql is the reference copy.
type EventKind int16

const (
	EventKindTaskCreated   EventKind = 1
	EventKindTaskQueued    EventKind = 2
	EventKindTaskAssigned  EventKind = 3
	EventKindTaskStarted   EventKind = 4
	EventKindTaskCompleted EventKind = 5
	EventKindTaskFailed    EventKind = 6
	EventKindTaskCancelled EventKind = 7
	EventKindTaskRequeued  EventKind = 10

	EventKindDurableEntryCreated      EventKind = 30
	EventKindDurableEntrySatisfied    EventKind = 31
	EventKindDurableInvocationStarted EventKind = 34

	EventKindUserEventReceived EventKind = 50
)

// TaskFinalStatus is the status a worker's final report gives a task, as v2_task_final_status
// spells it.
type TaskFinalStatus string

const (
	TaskFinalStatusCompleted TaskFinalStatus = "COMPLETED"
	TaskFinalStatusFailed    TaskFinalStatus = "FAILED"
	TaskFinalStatusCancelled TaskFinalStatus = "CANCELLED"
)

// ProcessKindDispatcher is the process kind the gRPC layer heartbeats as (the ownership
// repository takes the generated type).
const ProcessKindDispatcher = sqlcv2.V2ProcessKindDISPATCHER
