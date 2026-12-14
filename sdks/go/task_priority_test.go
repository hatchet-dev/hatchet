//go:build !e2e && !load && !rampup && !integration

package hatchet

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWithTaskPriority_MapsToTaskOpts(t *testing.T) {
	c := newTestClient()
	task := c.NewStandaloneTask("high", sampleTaskFn, WithTaskPriority(RunPriorityHigh))

	req, _, _, _ := task.Dump()

	require.Len(t, req.Tasks, 1)
	require.NotNil(t, req.Tasks[0].Priority)
	assert.Equal(t, int32(3), *req.Tasks[0].Priority)
}

func TestWithTaskPriority_OmittedStaysUnset(t *testing.T) {
	c := newTestClient()
	task := c.NewStandaloneTask("plain", sampleTaskFn)

	req, _, _, _ := task.Dump()

	require.Len(t, req.Tasks, 1)
	assert.Nil(t, req.Tasks[0].Priority)
}

func TestWithTaskPriority_DurableTask(t *testing.T) {
	c := newTestClient()
	task := c.NewStandaloneDurableTask("durable", sampleDurableFn, WithTaskPriority(RunPriorityLow))

	req, _, _, _ := task.Dump()

	require.Len(t, req.Tasks, 1)
	require.NotNil(t, req.Tasks[0].Priority)
	assert.Equal(t, int32(1), *req.Tasks[0].Priority)
}

func TestWithTaskPriority_RejectsOutOfRange(t *testing.T) {
	c := newTestClient()

	assert.Panics(t, func() {
		c.NewStandaloneTask("zero", sampleTaskFn, WithTaskPriority(RunPriority(0)))
	})
	assert.Panics(t, func() {
		c.NewStandaloneTask("four", sampleTaskFn, WithTaskPriority(RunPriority(4)))
	})
}

func TestWithTaskPriority_BatchTask(t *testing.T) {
	c := newTestClient()
	workflow := c.NewWorkflow("batch-priority")
	workflow.NewBatchTask("batched", sampleBatchTaskFn, BatchConfig{MaxSize: 2}, WithTaskPriority(RunPriorityHigh))

	req, _, _, _ := workflow.Dump()

	require.Len(t, req.Tasks, 1)
	require.NotNil(t, req.Tasks[0].Priority)
	assert.Equal(t, int32(3), *req.Tasks[0].Priority)
}

func TestWithTaskPriority_StandaloneBatchTask(t *testing.T) {
	c := newTestClient()
	task := c.NewStandaloneBatchTask(
		"batched-standalone",
		sampleBatchTaskFn,
		BatchConfig{MaxSize: 2},
		WithTaskPriority(RunPriorityMedium),
	)

	req, _, _, _ := task.Dump()

	require.Len(t, req.Tasks, 1)
	require.NotNil(t, req.Tasks[0].Priority)
	assert.Equal(t, int32(2), *req.Tasks[0].Priority)
}
