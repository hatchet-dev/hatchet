package v2

import "github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"

// EventKind is the kind column of a log event. The canonical list lives here (event-sourced
// scheduler design, 7.9); the comment on v2_stream_event in sql/schema/v2.sql is the reference
// copy. Reserved, never written, so a chunk written before the design is still decodable: 2
// (queued; QUEUED is a row status), 9 (retry scheduled), 11 to 17 (timeouts, rate limited,
// concurrency held and released, paused and resumed; all row projections or final-event reasons
// now), 23 and 24 (sleep registered and elapsed; folded into the WAIT_* kinds).
type EventKind int16

const (
	EventKindTaskCreated        EventKind = 1
	EventKindTaskAssigned       EventKind = 3
	EventKindTaskStarted        EventKind = 4
	EventKindTaskCompleted      EventKind = 5
	EventKindTaskFailed         EventKind = 6
	EventKindTaskCancelled      EventKind = 7
	EventKindTaskSkipped        EventKind = 8
	EventKindTaskRequeued       EventKind = 10
	EventKindTaskAssignmentLost EventKind = 18
	// EventKindTaskTimeoutRefreshed moves the current attempt's execution deadline (RefreshTimeout)
	EventKindTaskTimeoutRefreshed EventKind = 19
	// EventKindTaskEvicted: a durable task's worker gave it up while it waits (EvictTask)
	EventKindTaskEvicted EventKind = 20

	EventKindDurableEntryCreated   EventKind = 30
	EventKindDurableEntrySatisfied EventKind = 31
	// EventKindWaitConditionMatched: a user event satisfied a condition of a wait with an or-group
	// still open
	EventKindWaitConditionMatched     EventKind = 32
	EventKindDurableInvocationStarted EventKind = 34

	// EventKindStreamMessage is a durable stream's message (PublishStream)
	EventKindStreamMessage EventKind = 40

	EventKindUserEventReceived EventKind = 50

	EventKindRateLimitPut    EventKind = 60
	EventKindRateLimitPaused EventKind = 61

	// EventKindTaskVersionPaused pauses or resumes a definition's versions (PauseTaskVersions)
	EventKindTaskVersionPaused EventKind = 70

	EventKindWorkerRegistered EventKind = 80
	EventKindWorkerUp         EventKind = 81
	EventKindWorkerDown       EventKind = 82
	EventKindWorkerLabelsPut  EventKind = 83
	EventKindWorkerSlotsPut   EventKind = 84
	EventKindWorkerActionsPut EventKind = 85
	EventKindWorkerDeleted    EventKind = 86
	EventKindWorkerHeartbeat  EventKind = 87
)

// TaskFinalStatus is the status a worker's final report gives a task, as v2_run_final_status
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
