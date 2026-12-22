package operator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	v1 "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
)

const waitingEntryReportInterval = 10 * time.Second

func SleepFor(ctx context.Context, durable DurableChannel, duration time.Duration) error {
	err := durable.Send(ctx, &v1.DurableTaskRequest{
		Message: &v1.DurableTaskRequest_WaitFor{WaitFor: &v1.DurableTaskWaitForRequest{
			WaitForConditions: &v1.DurableEventListenerConditions{
				SleepConditions: []*v1.SleepMatchCondition{{
					Base: &v1.BaseMatchCondition{
						ReadableDataKey: "sleep",
						OrGroupId:       uuid.NewString(),
					},
					SleepFor: duration.String(),
				}},
			},
		}},
	})

	if err != nil {
		return fmt.Errorf("could not send sleep request: %w", err)
	}

	var sleepRef *v1.DurableEventLogEntryRef

	for {
		resp, err := receiveOrReportWaitingEntry(ctx, durable, sleepRef)

		if err != nil {
			return fmt.Errorf("could not wait for sleep: %w", err)
		}

		switch m := resp.GetMessage().(type) {
		case *v1.DurableTaskResponse_WaitForAck:
			sleepRef = m.WaitForAck.GetRef()
		case *v1.DurableTaskResponse_EntryCompleted:
			ref := m.EntryCompleted.GetRef()

			if sleepRef != nil && ref.GetNodeId() == sleepRef.GetNodeId() && ref.GetBranchId() == sleepRef.GetBranchId() {
				return nil
			}
		case *v1.DurableTaskResponse_Error:
			return fmt.Errorf("durable task error: %s", m.Error.GetErrorMessage())
		case *v1.DurableTaskResponse_ServerEvict:
			return fmt.Errorf("%w: %s", ErrInvocationEvicted, m.ServerEvict.GetReason())
		}
	}
}

// The engine only redelivers a completed entry whose first delivery was lost once the entry is reported as waiting.
func receiveOrReportWaitingEntry(ctx context.Context, durable DurableChannel, ref *v1.DurableEventLogEntryRef) (*v1.DurableTaskResponse, error) {
	for {
		recvCtx, cancel := context.WithTimeout(ctx, waitingEntryReportInterval)
		resp, err := durable.Recv(recvCtx)
		cancel()

		if err == nil {
			return resp, nil
		}

		if ctx.Err() != nil {
			return nil, ctx.Err()
		}

		if !errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}

		if ref == nil {
			continue
		}

		err = durable.Send(ctx, &v1.DurableTaskRequest{
			Message: &v1.DurableTaskRequest_WorkerStatus{WorkerStatus: &v1.DurableTaskWorkerStatusRequest{
				WaitingEntries: []*v1.DurableTaskAwaitedCompletedEntry{{
					DurableTaskExternalId: ref.GetDurableTaskExternalId(),
					InvocationCount:       ref.GetInvocationCount(),
					BranchId:              ref.GetBranchId(),
					NodeId:                ref.GetNodeId(),
				}},
			}},
		})

		if err != nil {
			return nil, fmt.Errorf("could not report waiting entry: %w", err)
		}
	}
}
