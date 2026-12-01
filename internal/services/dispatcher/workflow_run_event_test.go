package dispatcher

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func finishedRunResult(t *testing.T, event *v1.TaskOutputEvent) *contracts.StepRunResult {
	t.Helper()

	d := &DispatcherImpl{}

	events, err := d.taskEventsToWorkflowRunEvent(context.Background(), uuid.New(), []*v1.ListFinalizedWorkflowRunsResponse{
		{
			WorkflowRunId: event.TaskExternalId,
			OutputEvents:  []*v1.TaskOutputEvent{event},
		},
	})
	require.NoError(t, err)
	require.Len(t, events, 1)
	require.Equal(t, contracts.WorkflowRunEventType_WORKFLOW_RUN_EVENT_TYPE_FINISHED, events[0].EventType)
	require.Len(t, events[0].Results, 1)

	return events[0].Results[0]
}

func TestTaskEventsToWorkflowRunEvent_CancelledWithReasonReportsError(t *testing.T) {
	result := finishedRunResult(t, &v1.TaskOutputEvent{
		EventType:      sqlcv1.V1TaskEventTypeCANCELLED,
		TaskExternalId: uuid.New(),
		StepReadableID: "schedule-timeout",
		ErrorMessage:   "Scheduling timed out",
	})

	require.Equal(t, "schedule-timeout", result.TaskName)
	require.NotNil(t, result.Error)
	require.Equal(t, "Scheduling timed out", *result.Error)
	require.Nil(t, result.Output)
}

func TestTaskEventsToWorkflowRunEvent_CancelledWithoutReasonReportsEmptyError(t *testing.T) {
	result := finishedRunResult(t, &v1.TaskOutputEvent{
		EventType:      sqlcv1.V1TaskEventTypeCANCELLED,
		TaskExternalId: uuid.New(),
		StepReadableID: "cancelled",
	})

	// SDKs tell a cancellation apart from a success by the error field being set but empty.
	require.NotNil(t, result.Error)
	require.Empty(t, *result.Error)
	require.Nil(t, result.Output)
}
