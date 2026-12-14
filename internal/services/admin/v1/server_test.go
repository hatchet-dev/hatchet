package v1

import (
	"testing"

	"github.com/stretchr/testify/require"

	contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/validator"
)

func TestGetCreateTaskOptsPriorityMapping(t *testing.T) {
	high := int32(3)
	low := int32(1)

	steps, err := getCreateTaskOpts([]*contracts.CreateTaskOpts{
		{Action: "exec:high", ReadableId: "high", Priority: &high},
		{Action: "exec:unset", ReadableId: "unset"},
		{Action: "exec:low", ReadableId: "low", Priority: &low},
	}, "DEFAULT")
	require.NoError(t, err)
	require.Len(t, steps, 3)

	require.NotNil(t, steps[0].Priority)
	require.Equal(t, int32(3), *steps[0].Priority)

	require.Nil(t, steps[1].Priority)

	require.NotNil(t, steps[2].Priority)
	require.Equal(t, int32(1), *steps[2].Priority)
}

func TestValidateTaskPriorities(t *testing.T) {
	p := func(v int32) *int32 { return &v }

	valid := &v1.CreateWorkflowVersionOpts{
		Name: "workflow-a",
		Tasks: []v1.CreateStepOpts{
			{ReadableId: "a", Priority: p(1)},
			{ReadableId: "b", Priority: p(3)},
			{ReadableId: "c"},
		},
	}
	require.NoError(t, validateTaskPriorities(valid))

	onFailureValid := &v1.CreateWorkflowVersionOpts{
		Name:      "workflow-b",
		Tasks:     []v1.CreateStepOpts{{ReadableId: "a"}},
		OnFailure: &v1.CreateStepOpts{ReadableId: "on-failure", Priority: p(2)},
	}
	require.NoError(t, validateTaskPriorities(onFailureValid))

	for _, bad := range []int32{0, -1, 4} {
		err := validateTaskPriorities(&v1.CreateWorkflowVersionOpts{
			Name:  "workflow-c",
			Tasks: []v1.CreateStepOpts{{ReadableId: "bad-task", Priority: p(bad)}},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "bad-task")
		require.Contains(t, err.Error(), "priority must be between 1 and 3")
	}

	onFailureBad := &v1.CreateWorkflowVersionOpts{
		Name:      "workflow-d",
		Tasks:     []v1.CreateStepOpts{{ReadableId: "a"}},
		OnFailure: &v1.CreateStepOpts{ReadableId: "bad-on-failure", Priority: p(4)},
	}
	require.Error(t, validateTaskPriorities(onFailureBad))
}

// TestCreateStepOptsPriorityValidationTags confirms the struct tags on CreateStepOpts.Priority
// reject 0 and out-of-range values at registration validation, independently of the explicit
// validateTaskPriorities helper.
func TestCreateStepOptsPriorityValidationTags(t *testing.T) {
	p := func(v int32) *int32 { return &v }
	v := validator.NewDefaultValidator()

	for _, bad := range []int32{0, 4} {
		opts := &v1.CreateWorkflowVersionOpts{
			Name:  "workflow-e",
			Tasks: []v1.CreateStepOpts{{ReadableId: "a", Action: "exec:a", Priority: p(bad)}},
		}
		apiErrors, err := v.ValidateAPI(opts)
		require.NoError(t, err)
		require.NotNil(t, apiErrors)
	}

	good := &v1.CreateWorkflowVersionOpts{
		Name:  "workflow-f",
		Tasks: []v1.CreateStepOpts{{ReadableId: "a", Action: "exec:a", Priority: p(2)}},
	}
	apiErrors, err := v.ValidateAPI(good)
	require.NoError(t, err)
	require.Nil(t, apiErrors)
}
