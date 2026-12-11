//go:build !e2e && !load && !rampup && !integration

package v2

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// The decide functions need no database: each case is a command, the state of the rows it
// touches, and the events and view changes it must return, or the refusal.

var (
	now     = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)
	startAt = now.Add(-time.Second)

	taskID   = uuid.MustParse("01900000-0000-7000-8000-000000000001")
	parentID = uuid.MustParse("01900000-0000-7000-8000-000000000002")
	childID  = uuid.MustParse("01900000-0000-7000-8000-000000000003")
	child2ID = uuid.MustParse("01900000-0000-7000-8000-000000000004")
	eventID  = uuid.MustParse("01900000-0000-7000-8000-000000000005")
	process  = uuid.MustParse("01900000-0000-7000-8000-000000000006")

	plainConfig   = &TaskConfig{ID: uuid.MustParse("00000000-0000-4000-8000-000000000001"), Name: "plain", Kind: sqlcv2.V2TaskVersionKindTASK, ActionID: "plain", Priority: 1, ScheduleTimeout: time.Minute, Sticky: sqlcv2.V2StickyStrategyNONE, Revision: 1}
	durableConfig = &TaskConfig{ID: uuid.MustParse("00000000-0000-4000-8000-000000000002"), Name: "durable", Kind: sqlcv2.V2TaskVersionKindDURABLETASK, ActionID: "durable", Priority: 1, ScheduleTimeout: time.Minute, Sticky: sqlcv2.V2StickyStrategyNONE, Revision: 1}
)

func ptr[T any](v T) *T { return &v }

func started(id uuid.UUID, attempt *int32, at time.Time) appendOp {
	return appendOp{TopicID: id, Kind: EventKindTaskStarted, Header: reportHeader{Attempt: attempt, At: at}, Views: []viewChange{runStarted{TaskID: id, StartedAt: at}}}
}

func TestDecideStart(t *testing.T) {
	cases := []struct {
		name    string
		attempt *int32
		run     *activeRun
		want    []appendOp
		wantErr error
	}{
		{
			name: "active, no attempt named",
			run:  &activeRun{Attempt: 0},
			want: []appendOp{started(taskID, nil, now)},
		},
		{
			name:    "active, on the worker's attempt",
			attempt: ptr[int32](2),
			run:     &activeRun{Attempt: 2},
			want:    []appendOp{started(taskID, ptr[int32](2), now)},
		},
		{
			name:    "already final",
			run:     nil,
			wantErr: errTaskNotActive,
		},
		{
			name:    "requeued since the worker got it",
			attempt: ptr[int32](1),
			run:     &activeRun{Attempt: 2},
			wantErr: errTaskOtherAttempt,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := decideStart(taskID, c.attempt, c.run, now)

			if c.wantErr != nil {
				require.ErrorIs(t, err, c.wantErr)
				assert.True(t, IsTaskNotActive(err))
				assert.Nil(t, got)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, c.want, got)
		})
	}
}

func TestDecideFinalize(t *testing.T) {
	const chunkID = 42

	waiter := &Waiter{TaskID: parentID, NodeID: 3}
	errMsg := "boom\x00!"

	final := func(kind EventKind, header reportHeader, body []byte, views ...viewChange) appendOp {
		return appendOp{TopicID: childID, Kind: kind, Header: header, Body: body, Views: views}
	}

	completed := runFinalized{TaskID: childID, Status: TaskFinalStatusCompleted, FinalizedAt: now}

	satisfied := appendOp{
		TopicID: parentID,
		Kind:    EventKindDurableEntrySatisfied,
		Header:  durableEntryHeader{NodeID: 3, TaskID: childID, Status: "COMPLETED", ChunkID: chunkID},
		Views: []viewChange{
			durableEntrySatisfied{TaskID: parentID},
			waitDeleted{TaskID: parentID, NodeID: 3, WaitForTaskID: childID},
		},
	}

	cases := []struct {
		name          string
		opts          FinalizeTaskOpts
		run           *activeRun
		own, waiter   *durableLog
		want          []appendOp
		wantSatisfied *SatisfiedEntry
		wantErr       error
	}{
		{
			name: "plain task completes",
			opts: FinalizeTaskOpts{TaskID: childID, Status: TaskFinalStatusCompleted, Payload: []byte("out")},
			run:  &activeRun{},
			want: []appendOp{
				final(EventKindTaskCompleted, reportHeader{At: now, Reason: "worker_report"}, []byte("out"), completed),
			},
		},
		{
			name: "held start is written ahead of the final event; the finalized row takes its time",
			opts: FinalizeTaskOpts{TaskID: childID, Status: TaskFinalStatusCompleted, Attempt: ptr[int32](0), StartedAt: &startAt},
			run:  &activeRun{},
			want: []appendOp{
				{TopicID: childID, Kind: EventKindTaskStarted, Header: reportHeader{Attempt: ptr[int32](0), At: startAt}},
				final(EventKindTaskCompleted, reportHeader{Attempt: ptr[int32](0), At: now, Reason: "worker_report"}, nil,
					runFinalized{TaskID: childID, Status: TaskFinalStatusCompleted, StartedAt: &startAt, FinalizedAt: now}),
			},
		},
		{
			name: "failure strips NUL from the error message",
			opts: FinalizeTaskOpts{TaskID: childID, Status: TaskFinalStatusFailed, ErrorMessage: &errMsg},
			run:  &activeRun{},
			want: []appendOp{
				final(EventKindTaskFailed, reportHeader{At: now, Reason: "worker_report", Error: ptr("boom!")}, nil,
					runFinalized{TaskID: childID, Status: TaskFinalStatusFailed, FinalizedAt: now, ErrorMessage: ptr("boom!")}),
			},
		},
		{
			name: "durable task closes its own log",
			opts: FinalizeTaskOpts{TaskID: childID, Status: TaskFinalStatusCompleted},
			run:  &activeRun{},
			own:  &durableLog{InvocationCount: 1, LatestNodeID: 4},
			want: []appendOp{
				final(EventKindTaskCompleted, reportHeader{At: now, Reason: "worker_report"}, nil, completed, durableLogClosed{TaskID: childID}),
			},
		},
		{
			name:   "child satisfies its live durable parent; the scheduler routes the entry",
			opts:   FinalizeTaskOpts{TaskID: childID, Status: TaskFinalStatusCompleted, Waiter: waiter},
			run:    &activeRun{},
			waiter: &durableLog{InvocationCount: 2, LatestNodeID: 3, LatestSatisfiedOrder: 1},
			want: []appendOp{
				final(EventKindTaskCompleted, reportHeader{At: now, Reason: "worker_report", SatisfiedWaiter: &satisfiedWaiter{Waiter: *waiter}}, nil, completed),
				satisfied,
			},
		},
		{
			name:   "child satisfies its live durable parent and delivers the entry itself",
			opts:   FinalizeTaskOpts{TaskID: childID, Status: TaskFinalStatusCompleted, Payload: []byte("out"), Waiter: waiter, DeliveredBy: &process},
			run:    &activeRun{},
			waiter: &durableLog{InvocationCount: 2, LatestNodeID: 3, LatestSatisfiedOrder: 1},
			want: []appendOp{
				final(EventKindTaskCompleted, reportHeader{At: now, Reason: "worker_report", SatisfiedWaiter: &satisfiedWaiter{Waiter: *waiter, DeliveredBy: &process}}, []byte("out"), completed),
				satisfied,
			},
			wantSatisfied: &SatisfiedEntry{Waiter: *waiter, InvocationCount: 2, SatisfiedOrder: 2, Status: "COMPLETED", Payload: []byte("out")},
		},
		{
			name:   "child ends after its durable parent is final: nothing on the parent's topic",
			opts:   FinalizeTaskOpts{TaskID: childID, Status: TaskFinalStatusCompleted, Waiter: waiter, DeliveredBy: &process},
			run:    &activeRun{},
			waiter: nil,
			want: []appendOp{
				final(EventKindTaskCompleted, reportHeader{At: now, Reason: "worker_report"}, nil, completed),
			},
		},
		{
			name:    "already final",
			opts:    FinalizeTaskOpts{TaskID: childID, Status: TaskFinalStatusCompleted, Waiter: waiter},
			run:     nil,
			waiter:  &durableLog{},
			wantErr: errTaskNotActive,
		},
		{
			name:    "requeued since the worker got it",
			opts:    FinalizeTaskOpts{TaskID: childID, Status: TaskFinalStatusCompleted, Attempt: ptr[int32](0)},
			run:     &activeRun{Attempt: 1},
			wantErr: errTaskOtherAttempt,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, gotSatisfied, err := decideFinalize(c.opts, c.run, c.own, c.waiter, now, chunkID)

			if c.wantErr != nil {
				require.ErrorIs(t, err, c.wantErr)
				assert.True(t, IsTaskNotActive(err))
				assert.Nil(t, got)
				assert.Nil(t, gotSatisfied)

				return
			}

			require.NoError(t, err)
			assert.Equal(t, c.want, got)
			assert.Equal(t, c.wantSatisfied, gotSatisfied)
		})
	}
}

func TestDecideCreate(t *testing.T) {
	plain := CreateTaskOpts{ID: taskID, Config: plainConfig, Input: []byte("in"), RootTaskID: taskID, TriggeringEventID: &eventID}
	durable := CreateTaskOpts{ID: parentID, Config: durableConfig, RootTaskID: parentID}

	got := decideCreate("default", []*UserEvent{{ID: eventID, Key: "k", Payload: []byte("body")}}, []CreateTaskOpts{plain, durable}, now)

	require.Len(t, got, 3)

	// the event ahead of the tasks it triggered
	assert.Equal(t, appendOp{TopicID: eventID, Kind: EventKindUserEventReceived, Header: userEventHeader{Namespace: "default", Key: "k"}, Body: []byte("body")}, got[0])

	assert.Equal(t, taskID, got[1].TopicID)
	assert.Equal(t, EventKindTaskCreated, got[1].Kind)
	assert.Equal(t, []byte("in"), got[1].Body)
	assert.Equal(t, &taskTrigger{EventID: eventID}, got[1].Header.(taskCreatedHeader).Trigger)
	assert.Equal(t, []viewChange{runCreated{Task: &plain, ScheduleTimeoutAt: now.Add(time.Minute)}}, got[1].Views)

	// a durable task gets its log row with its active row
	assert.Equal(t, []viewChange{runCreated{Task: &durable, ScheduleTimeoutAt: now.Add(time.Minute)}, durableLogCreated{TaskID: parentID}}, got[2].Views)
	assert.Equal(t, SlotTypeDurable, got[2].Header.(taskCreatedHeader).SlotType)
}

func TestDecideSpawn(t *testing.T) {
	children := func() []CreateTaskOpts {
		return []CreateTaskOpts{
			{ID: childID, Config: plainConfig, RootTaskID: childID, ParentTaskID: &parentID, NodeID: 5},
			{ID: child2ID, Config: durableConfig, RootTaskID: child2ID, ParentTaskID: &parentID, NodeID: 6},
		}
	}

	entry := func(child uuid.UUID, node int64, name string) appendOp {
		return appendOp{
			TopicID: parentID,
			Kind:    EventKindDurableEntryCreated,
			Header:  durableEntryHeader{NodeID: node, InvocationCount: 2, Kind: "RUN", TaskID: child},
			Views: []viewChange{
				durableEntryCreated{TaskID: parentID, NodeID: node},
				waitRegistered{TaskID: parentID, NodeID: node, WaitForTaskID: child, ReadableDataKey: name},
			},
		}
	}

	cases := []struct {
		name      string
		spawn     DurableSpawn
		parentRun *activeRun
		parentLog *durableLog
		// wantKinds is the kind and topic of each event, in order
		wantKinds []EventKind
		wantErr   error
		stale     bool
	}{
		{
			name:      "two children extend the log at its end",
			spawn:     DurableSpawn{TaskID: parentID, InvocationCount: 2},
			parentLog: &durableLog{InvocationCount: 2, LatestNodeID: 4},
			wantKinds: []EventKind{EventKindDurableEntryCreated, EventKindTaskCreated, EventKindDurableEntryCreated, EventKindTaskCreated},
		},
		{
			name:      "the parent's held start goes first",
			spawn:     DurableSpawn{TaskID: parentID, InvocationCount: 2, StartedAt: &startAt, Attempt: ptr[int32](0)},
			parentRun: &activeRun{Attempt: 0},
			parentLog: &durableLog{InvocationCount: 2, LatestNodeID: 4},
			wantKinds: []EventKind{EventKindTaskStarted, EventKindDurableEntryCreated, EventKindTaskCreated, EventKindDurableEntryCreated, EventKindTaskCreated},
		},
		{
			name:      "parent is final",
			spawn:     DurableSpawn{TaskID: parentID, InvocationCount: 2},
			parentLog: nil,
			wantErr:   errTaskNotActive,
		},
		{
			name:      "parent was invoked again",
			spawn:     DurableSpawn{TaskID: parentID, InvocationCount: 2},
			parentLog: &durableLog{InvocationCount: 3, LatestNodeID: 4},
			wantErr:   errStaleInvocation,
			stale:     true,
		},
		{
			name:      "another spawn extended the log first",
			spawn:     DurableSpawn{TaskID: parentID, InvocationCount: 2},
			parentLog: &durableLog{InvocationCount: 2, LatestNodeID: 5},
			wantErr:   errDurableLogMoved,
			stale:     true,
		},
		{
			name:      "held start of an attempt that was requeued",
			spawn:     DurableSpawn{TaskID: parentID, InvocationCount: 2, StartedAt: &startAt, Attempt: ptr[int32](0)},
			parentRun: &activeRun{Attempt: 1},
			parentLog: &durableLog{InvocationCount: 2, LatestNodeID: 4},
			wantErr:   errTaskOtherAttempt,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tasks := children()
			got, err := decideSpawn("default", c.spawn, tasks, c.parentRun, c.parentLog, now)

			if c.wantErr != nil {
				require.ErrorIs(t, err, c.wantErr)
				assert.Equal(t, c.stale, IsStaleInvocation(err))
				assert.Equal(t, !c.stale, IsTaskNotActive(err))
				assert.Nil(t, got)

				return
			}

			require.NoError(t, err)

			kinds := make([]EventKind, len(got))

			for i, op := range got {
				kinds[i] = op.Kind
			}

			require.Equal(t, c.wantKinds, kinds)

			if c.spawn.StartedAt != nil {
				assert.Equal(t, started(parentID, c.spawn.Attempt, startAt), got[0])
				got = got[1:]
			}

			assert.Equal(t, entry(childID, 5, "plain"), got[0])
			assert.Equal(t, &Waiter{TaskID: parentID, NodeID: 5}, got[1].Header.(taskCreatedHeader).Waiter)
			assert.Equal(t, []viewChange{runCreated{Task: &tasks[0], ScheduleTimeoutAt: now.Add(time.Minute)}}, got[1].Views)

			assert.Equal(t, entry(child2ID, 6, "durable"), got[2])
			assert.Equal(t, []viewChange{runCreated{Task: &tasks[1], ScheduleTimeoutAt: now.Add(time.Minute)}, durableLogCreated{TaskID: child2ID}}, got[3].Views)
		})
	}
}
