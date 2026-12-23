package operator

import (
	"context"
	"encoding/json"
	"fmt"

	v1 "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
)

// Memo with an empty label is not shown in the dashboard.
func Memo[T any](ctx context.Context, durable DurableChannel, key string, label string, compute func() (T, error)) (T, error) {
	var zero T

	err := durable.Send(ctx, &v1.DurableTaskRequest{
		Message: &v1.DurableTaskRequest_Memo{Memo: &v1.DurableTaskMemoRequest{Key: []byte(key), Label: &label}},
	})

	if err != nil {
		return zero, fmt.Errorf("could not send memo request %s: %w", key, err)
	}

	ack, err := receiveMemoAck(ctx, durable)

	if err != nil {
		return zero, fmt.Errorf("could not receive memo ack %s: %w", key, err)
	}

	// Without this the channel holds the entry_completed of every stored memo and fails once it holds too many.
	if err := durable.ExpectEntry(ack.GetRef().GetBranchId(), ack.GetRef().GetNodeId()); err != nil {
		return zero, fmt.Errorf("could not expect memo entry %s: %w", key, err)
	}

	if ack.GetMemoAlreadyExisted() && len(ack.GetMemoResultPayload()) > 0 {
		var stored T

		if err := json.Unmarshal(ack.GetMemoResultPayload(), &stored); err != nil {
			return zero, fmt.Errorf("could not decode memo %s: %w", key, err)
		}

		return stored, nil
	}

	result, err := compute()

	if err != nil {
		return zero, err
	}

	payload, err := json.Marshal(result)

	if err != nil {
		return zero, fmt.Errorf("could not encode memo %s: %w", key, err)
	}

	err = durable.Send(ctx, &v1.DurableTaskRequest{
		Message: &v1.DurableTaskRequest_CompleteMemo{CompleteMemo: &v1.DurableTaskCompleteMemoRequest{
			Ref:     ack.GetRef(),
			MemoKey: []byte(key),
			Payload: payload,
		}},
	})

	if err != nil {
		return zero, fmt.Errorf("could not store memo %s: %w", key, err)
	}

	return result, nil
}

func receiveMemoAck(ctx context.Context, durable DurableChannel) (*v1.DurableTaskEventMemoAckResponse, error) {
	for {
		resp, err := durable.Recv(ctx)

		if err != nil {
			return nil, err
		}

		switch m := resp.GetMessage().(type) {
		case *v1.DurableTaskResponse_MemoAck:
			return m.MemoAck, nil
		case *v1.DurableTaskResponse_Error:
			return nil, fmt.Errorf("durable task error: %s", m.Error.GetErrorMessage())
		case *v1.DurableTaskResponse_ServerEvict:
			return nil, fmt.Errorf("%w: %s", ErrInvocationEvicted, m.ServerEvict.GetReason())
		}
	}
}
