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

	task, err := dagStepTask(run, uuid.New(), DAGStep{Name: "step"}, step, 0, []byte(`{"input":{}}`), 1)

	require.NoError(t, err)
	require.NotNil(t, task.Final)
	assert.Equal(t, TaskFinalStatusFailed, task.Final.Status)
	assert.Contains(t, *task.Final.Error, "input.missing.key")

	step.Concurrency[0].Expression = `"key"`
	task, err = dagStepTask(run, uuid.New(), DAGStep{Name: "step"}, step, 0, []byte(`{"input":{}}`), 1)

	require.NoError(t, err)
	assert.Nil(t, task.Final, "a step whose policies evaluate is queued")
}
