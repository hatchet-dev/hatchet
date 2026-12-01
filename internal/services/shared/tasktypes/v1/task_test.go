package v1

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/pkg/enums"
)

func TestCancelledTaskMessage_CarriesErrorMessage(t *testing.T) {
	msg, err := CancelledTaskMessage(uuid.New(), CancelledTaskPayload{
		TaskId:        1,
		ExternalId:    uuid.New(),
		WorkflowRunId: uuid.New(),
		EventType:     enums.V1EventTypeOlapSCHEDULINGTIMEDOUT,
		ErrorMessage:  "Scheduling timed out",
	})
	require.NoError(t, err)

	payloads := msgqueue.JSONConvert[CancelledTaskPayload](msg.Payloads)
	require.Len(t, payloads, 1)
	require.Equal(t, "Scheduling timed out", payloads[0].ErrorMessage)
}

// During a rolling deploy a task controller can receive a cancellation written by an engine that
// predates ErrorMessage. It must decode as an intentional cancel, never as a failure.
func TestCancelledTaskPayload_DecodesMessageWithoutErrorMessage(t *testing.T) {
	written := []byte(`{
		"TaskId": 1,
		"ExternalId": "4a0c8b5e-7a0e-4c55-9d1a-0f6f2f7a9a11",
		"WorkflowRunId": "4a0c8b5e-7a0e-4c55-9d1a-0f6f2f7a9a11",
		"RetryCount": 0,
		"EventMessage": "",
		"EventType": "SCHEDULING_TIMED_OUT",
		"ShouldNotify": false
	}`)

	payloads := msgqueue.JSONConvert[CancelledTaskPayload]([][]byte{written})
	require.Len(t, payloads, 1)
	require.Equal(t, int64(1), payloads[0].TaskId)
	require.Empty(t, payloads[0].ErrorMessage)
}
