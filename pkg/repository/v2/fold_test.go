package v2

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// event is an event row with its header encoded from the same type the writer encodes.
func event(id int64, kind EventKind, header any) EventRow {
	h, err := json.Marshal(header)

	if err != nil {
		panic(err)
	}

	return EventRow{ID: id, Kind: kind, Header: h}
}

func fold(events ...EventRow) TaskState {
	var s TaskState

	for _, ev := range events {
		s.Apply(ev)
	}

	return s
}

func TestFold(t *testing.T) {
	root := uuid.Must(uuid.NewV7())
	version := uuid.Must(uuid.NewV7())
	trigger := uuid.Must(uuid.NewV7())
	child1, child2 := uuid.Must(uuid.NewV7()), uuid.Must(uuid.NewV7())
	startedAt := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	finalAt := startedAt.Add(time.Second)
	boom := "boom"

	created := event(10, EventKindTaskCreated, taskCreatedHeader{
		Namespace:          "default",
		TaskVersionID:      version,
		ActionID:           "action:plain",
		Queue:              "action:plain",
		Priority:           2,
		SlotType:           SlotTypeDefault,
		Sticky:             sqlcv2.V2StickyStrategyNONE,
		RootTaskID:         root,
		AdditionalMetadata: json.RawMessage(`{"k":"v"}`),
		Trigger:            &taskTrigger{EventID: trigger},
	})
	createdDurable := event(10, EventKindTaskCreated, taskCreatedHeader{
		Namespace:     "default",
		TaskVersionID: version,
		SlotType:      SlotTypeDurable,
		RootTaskID:    root,
	})
	started := event(11, EventKindTaskStarted, reportHeader{At: startedAt})

	active := ActiveRun{
		LastEventID:        10,
		CreatedEventID:     10,
		Namespace:          "default",
		TaskVersionID:      version,
		Status:             sqlcv2.V2RunStatusQUEUED,
		RootTaskID:         root,
		ActionID:           "action:plain",
		Queue:              "action:plain",
		Priority:           2,
		Sticky:             sqlcv2.V2StickyStrategyNONE,
		TriggeringEventID:  &trigger,
		AdditionalMetadata: json.RawMessage(`{"k":"v"}`),
	}

	running := active
	running.Status = sqlcv2.V2RunStatusRUNNING
	running.StartedAt = &startedAt
	running.LastEventID = 11

	cases := []struct {
		name   string
		events []EventRow
		want   TaskState
	}{
		{
			name:   "created",
			events: []EventRow{created},
			want:   TaskState{Active: &active},
		},
		{
			name:   "started",
			events: []EventRow{created, started},
			want:   TaskState{Active: &running},
		},
		{
			name:   "failed after a start",
			events: []EventRow{created, started, event(12, EventKindTaskFailed, reportHeader{At: finalAt, Error: &boom})},
			want: TaskState{Finalized: &FinalizedRun{
				LastEventID:      12,
				CreatedEventID:   10,
				FinalizedEventID: 12,
				Namespace:        "default",
				TaskVersionID:    version,
				Status:           sqlcv2.V2RunFinalStatusFAILED,
				RootTaskID:       root,
				StartedAt:        &startedAt,
				FinalizedAt:      finalAt,
				ErrorMessage:     &boom,
			}},
		},
		{
			name:   "durable task is created with its log",
			events: []EventRow{createdDurable},
			want: TaskState{
				Active:  &ActiveRun{LastEventID: 10, CreatedEventID: 10, Namespace: "default", TaskVersionID: version, Status: sqlcv2.V2RunStatusQUEUED, RootTaskID: root},
				Durable: &DurableLog{LastEventID: 10},
			},
		},
		{
			name: "a satisfied entry closes its own wait only",
			events: []EventRow{
				createdDurable,
				event(11, EventKindDurableEntryCreated, durableEntryHeader{NodeID: 1, Kind: "RUN", TaskID: child1}),
				event(12, EventKindDurableEntryCreated, durableEntryHeader{NodeID: 2, Kind: "RUN", TaskID: child2}),
				event(13, EventKindDurableEntrySatisfied, durableEntryHeader{NodeID: 2, TaskID: child2, Status: "COMPLETED"}),
			},
			want: TaskState{
				Active:  &ActiveRun{LastEventID: 10, CreatedEventID: 10, Namespace: "default", TaskVersionID: version, Status: sqlcv2.V2RunStatusQUEUED, RootTaskID: root},
				Durable: &DurableLog{LastEventID: 13, LatestNodeID: 2, LatestSatisfiedOrder: 1},
				Waits:   []WaitCondition{{LastEventID: 11, DurableNodeID: 1, WaitForTaskID: child1}},
			},
		},
		{
			name: "a final durable task drops its log and its waits",
			events: []EventRow{
				createdDurable,
				event(11, EventKindDurableEntryCreated, durableEntryHeader{NodeID: 1, Kind: "RUN", TaskID: child1}),
				event(12, EventKindTaskCancelled, reportHeader{At: finalAt}),
			},
			want: TaskState{Finalized: &FinalizedRun{
				LastEventID:      12,
				CreatedEventID:   10,
				FinalizedEventID: 12,
				Namespace:        "default",
				TaskVersionID:    version,
				Status:           sqlcv2.V2RunFinalStatusCANCELLED,
				RootTaskID:       root,
				FinalizedAt:      finalAt,
			}},
		},
		{
			name:   "a user event's topic has no task rows",
			events: []EventRow{event(10, EventKindUserEventReceived, userEventHeader{Namespace: "default", Key: "k"})},
			want:   TaskState{},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := fold(c.events...)
			assert.Equal(t, c.want, got)

			// the pointer rule: the whole topic again, or any one event of it again, changes nothing
			for _, ev := range c.events {
				got.Apply(ev)
			}

			assert.Equal(t, c.want, got, "re-applying the topic's events")
		})
	}
}

// The pointer rule makes a repeated event safe, not a reordered one: a topic must be folded in id
// order. An event below the pointer is dropped, so a start folded after its task's final event
// never reaches the finalized row.
func TestFoldNeedsIDOrder(t *testing.T) {
	created := event(10, EventKindTaskCreated, taskCreatedHeader{Namespace: "default", SlotType: SlotTypeDefault})
	started := event(11, EventKindTaskStarted, reportHeader{At: time.Unix(1, 0).UTC()})
	completed := event(12, EventKindTaskCompleted, reportHeader{At: time.Unix(2, 0).UTC()})

	inOrder := fold(created, started, completed)
	reordered := fold(created, completed, started)

	require.NotNil(t, inOrder.Finalized)
	require.NotNil(t, reordered.Finalized)
	assert.NotNil(t, inOrder.Finalized.StartedAt)
	assert.Nil(t, reordered.Finalized.StartedAt)
}

func TestFoldPanicsOnAnUnknownKind(t *testing.T) {
	var s TaskState

	assert.Panics(t, func() { s.Apply(EventRow{ID: 1, Kind: EventKindTaskAssigned, Header: []byte(`{}`)}) })
	assert.Panics(t, func() { s.Apply(EventRow{ID: 1, Kind: EventKindTaskCreated, Header: []byte(`not json`)}) })
}
