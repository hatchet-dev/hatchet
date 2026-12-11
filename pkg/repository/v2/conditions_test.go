package v2

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

func parentCond(action sqlcv2.V2WaitAction, group uuid.UUID, expr string) WaitConditionOpts {
	parent := "start"

	return WaitConditionOpts{Kind: sqlcv2.V2TaskVersionWaitKindPARENTOVERRIDE, Action: action, OrGroupID: group, Expression: &expr, ParentReadableID: &parent}
}

func sleepCond(action sqlcv2.V2WaitAction, group uuid.UUID, d time.Duration) WaitConditionOpts {
	return WaitConditionOpts{Kind: sqlcv2.V2TaskVersionWaitKindSLEEP, Action: action, OrGroupID: group, SleepDuration: &d}
}

func eventCond(action sqlcv2.V2WaitAction, group uuid.UUID, key string) WaitConditionOpts {
	return WaitConditionOpts{Kind: sqlcv2.V2TaskVersionWaitKindUSEREVENT, Action: action, OrGroupID: group, EventKey: &key}
}

func startCompleted(output string) map[string]*DurableLogEntry {
	return map[string]*DurableLogEntry{"start": {Satisfied: true, Status: string(TaskFinalStatusCompleted), Payload: wrapStepOutput("start", []byte(output))}}
}

func TestStepGateDecidesParentConditionsAtOnce(t *testing.T) {
	now := time.Now()
	matched := parentMatched(context.Background(), startCompleted(`{"random_number": 2}`))

	action, waits := stepGate([]WaitConditionOpts{parentCond(sqlcv2.V2WaitActionCANCEL, uuid.New(), "output.random_number > 1")}, matched, now)
	assert.Equal(t, GateCancel, action)
	assert.Empty(t, waits)

	group := uuid.New()
	action, _ = stepGate([]WaitConditionOpts{
		parentCond(sqlcv2.V2WaitActionSKIP, group, "output.random_number >= 1"),
		parentCond(sqlcv2.V2WaitActionSKIP, group, "output.random_number > 1000"),
	}, matched, now)
	assert.Equal(t, GateSkip, action, "one condition of the or-group holds")

	action, _ = stepGate([]WaitConditionOpts{parentCond(sqlcv2.V2WaitActionSKIP, uuid.New(), "output.random_number > 50")}, matched, now)
	assert.Equal(t, GateQueue, action, "a skip_if that does not hold runs the step")

	action, _ = stepGate([]WaitConditionOpts{parentCond(sqlcv2.V2WaitActionSKIP, uuid.New(), "output.missing > 1")}, matched, now)
	assert.Equal(t, GateQueue, action, "an expression that fails on the output does not hold")
}

func TestStepGateWaitsOnSleepsAndEventsOfItsWaitFor(t *testing.T) {
	now := time.Now()
	matched := parentMatched(context.Background(), startCompleted(`{}`))

	action, waits := stepGate([]WaitConditionOpts{
		sleepCond(sqlcv2.V2WaitActionQUEUE, uuid.New(), 30*time.Second),
		eventCond(sqlcv2.V2WaitActionSKIP, uuid.New(), "skip"),
	}, matched, now)

	assert.Empty(t, action)
	require.Len(t, waits, 2, "in the conditions' order")
	assert.Equal(t, GateQueue, waits[0].Action)
	assert.Equal(t, now.Add(30*time.Second), *waits[0].SleepUntil)
	assert.Equal(t, "30s", waits[0].SleepFor)
	assert.Equal(t, GateSkip, waits[1].Action)
	assert.Equal(t, "skip", waits[1].EventKey)

	action, waits = stepGate([]WaitConditionOpts{eventCond(sqlcv2.V2WaitActionCANCEL, uuid.New(), "abort")}, matched, now)
	assert.Equal(t, GateQueue, action, "a cancel_if decides only a step that waits")
	assert.Empty(t, waits)

	group := uuid.New()
	action, _ = stepGate([]WaitConditionOpts{
		parentCond(sqlcv2.V2WaitActionQUEUE, group, "true"),
		sleepCond(sqlcv2.V2WaitActionQUEUE, group, time.Minute),
	}, matched, now)
	assert.Equal(t, GateQueue, action, "a satisfied or-group waits on nothing")
}
