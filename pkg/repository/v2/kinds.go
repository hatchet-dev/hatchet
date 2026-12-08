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

// The generated enum values the services name, so that they depend on this package only.
type TaskFinalStatus = sqlcv2.V2TaskFinalStatus

const (
	TaskFinalStatusCompleted = sqlcv2.V2TaskFinalStatusCOMPLETED
	TaskFinalStatusFailed    = sqlcv2.V2TaskFinalStatusFAILED

	ProcessKindDispatcher = sqlcv2.V2ProcessKindDISPATCHER
)
