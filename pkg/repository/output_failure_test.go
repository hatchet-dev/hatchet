//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func cancelledEvent(errorMessage string) *TaskOutputEvent {
	return &TaskOutputEvent{
		EventType:      sqlcv1.V1TaskEventTypeCANCELLED,
		TaskExternalId: uuid.New(),
		StepReadableID: "child",
		ErrorMessage:   errorMessage,
	}
}

func matchDataWith(t *testing.T, event *TaskOutputEvent) []byte {
	t.Helper()

	data, err := json.Marshal(map[string]map[string][]json.RawMessage{
		"CANCELLED": {"child": {event.Bytes()}},
	})
	require.NoError(t, err)

	return data
}

func TestFailureForDurableEntry_CancelledChild(t *testing.T) {
	cases := []struct {
		name         string
		errorMessage string
		want         string
	}{
		{name: "schedule timeout reports its reason", errorMessage: SchedulingTimedOutErrorMessage, want: SchedulingTimedOutErrorMessage},
		{name: "intentional cancel reports the generic cancellation", errorMessage: "", want: TaskCancelledErrorMessage},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			isFailure, message := cancelledEvent(c.errorMessage).FailureForDurableEntry()

			require.True(t, isFailure)
			require.Equal(t, c.want, message)
		})
	}
}

func TestExtractFailureFromMatchData_CancelledChild(t *testing.T) {
	cases := []struct {
		name         string
		errorMessage string
		want         string
	}{
		{name: "schedule timeout reports its reason", errorMessage: SchedulingTimedOutErrorMessage, want: SchedulingTimedOutErrorMessage},
		{name: "intentional cancel reports the generic cancellation", errorMessage: "", want: TaskCancelledErrorMessage},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			isFailure, message, err := ExtractFailureFromMatchData(matchDataWith(t, cancelledEvent(c.errorMessage)))

			require.NoError(t, err)
			require.True(t, isFailure)
			require.NotNil(t, message)
			require.Equal(t, c.want, *message)
		})
	}
}
