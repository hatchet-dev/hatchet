package v2

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDAGStepWhosePoliciesCannotBeEvaluatedIsCreatedFailed(t *testing.T) {
	run := &dagRun{created: TaskCreatedHeader{RootTaskID: uuid.New()}}
	step := &TaskConfig{ActionID: "dag:step", Concurrency: []ConcurrencyConfig{{Expression: "input.missing.key", MaxRuns: 1}}}

	task := dagStepTask(run, uuid.New(), DAGStep{ID: uuid.New(), ActionID: step.ActionID, NodeID: 1}, step, []byte(`{"input":{}}`))

	require.NotNil(t, task.Final)
	assert.Equal(t, TaskFinalStatusFailed, task.Final.Status)
	assert.Contains(t, *task.Final.Error, "input.missing.key")

	step.Concurrency[0].Expression = `"key"`
	task = dagStepTask(run, uuid.New(), DAGStep{ID: uuid.New(), ActionID: step.ActionID, NodeID: 1}, step, []byte(`{"input":{}}`))

	assert.Nil(t, task.Final, "a step whose policies evaluate is queued")
}
