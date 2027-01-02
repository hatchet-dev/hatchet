package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	v1 "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
)

// mockDurableTaskStream simulates a bidirectional gRPC stream for testing.
type mockDurableTaskStream struct {
	recvCh  chan *v1.DurableTaskResponse
	recvErr error
	sendCh  chan *v1.DurableTaskRequest
	ctx     context.Context

	v1.V1Dispatcher_DurableTaskClient
}

func newMockStream(ctx context.Context) *mockDurableTaskStream {
	return &mockDurableTaskStream{
		recvCh: make(chan *v1.DurableTaskResponse, 10),
		sendCh: make(chan *v1.DurableTaskRequest, 10),
		ctx:    ctx,
	}
}

func (m *mockDurableTaskStream) Send(req *v1.DurableTaskRequest) error {
	select {
	case m.sendCh <- req:
		return nil
	case <-m.ctx.Done():
		return m.ctx.Err()
	}
}

func (m *mockDurableTaskStream) Recv() (*v1.DurableTaskResponse, error) {
	if m.recvErr != nil {
		return nil, m.recvErr
	}
	select {
	case resp, ok := <-m.recvCh:
		if !ok {
			return nil, io.EOF
		}
		return resp, nil
	case <-m.ctx.Done():
		return nil, m.ctx.Err()
	}
}

type testHarness struct {
	listener  *DurableTaskListener
	streams   []*mockDurableTaskStream
	mu        sync.Mutex
	callCount int
}

func newTestHarness() *testHarness {
	l := zerolog.Nop()
	h := &testHarness{}

	listener := NewDurableTaskListener(
		"test-worker",
		func(ctx context.Context) (v1.V1Dispatcher_DurableTaskClient, error) {
			h.mu.Lock()
			idx := h.callCount
			if idx >= len(h.streams) {
				idx = len(h.streams) - 1
			}
			h.callCount++
			h.mu.Unlock()

			if idx < 0 {
				return nil, io.EOF
			}
			return h.streams[idx], nil
		},
		&l,
		WithReconnectInterval(10*time.Millisecond),
	)

	h.listener = listener
	return h
}

func (h *testHarness) addEOFStream(ctx context.Context) *mockDurableTaskStream {
	s := newMockStream(ctx)
	close(s.recvCh)
	h.streams = append(h.streams, s)
	return s
}

func (h *testHarness) addHangingStream(ctx context.Context) *mockDurableTaskStream {
	s := newMockStream(ctx)
	h.streams = append(h.streams, s)
	return s
}

func (h *testHarness) addErrorStream(ctx context.Context, err error) *mockDurableTaskStream {
	s := newMockStream(ctx)
	s.recvErr = err
	h.streams = append(h.streams, s)
	return s
}

func (h *testHarness) getCallCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.callCount
}

func awaitRequest(t *testing.T, stream *mockDurableTaskStream) *v1.DurableTaskRequest {
	t.Helper()

	select {
	case req := <-stream.sendCh:
		return req
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for durable task request")
		return nil
	}
}

// --- Reconnection on stream EOF ---

func TestOpensNewStreamAfterEOF(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	h.addEOFStream(ctx)
	h.addHangingStream(ctx)

	h.listener.Start(ctx)
	defer h.listener.Stop()

	time.Sleep(150 * time.Millisecond)
	assert.GreaterOrEqual(t, h.getCallCount(), 2)
}

func TestMultipleEOFReconnects(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	for i := 0; i < 3; i++ {
		h.addEOFStream(ctx)
	}
	h.addHangingStream(ctx)

	h.listener.Start(ctx)
	defer h.listener.Stop()

	time.Sleep(300 * time.Millisecond)
	assert.GreaterOrEqual(t, h.getCallCount(), 4)
}

// --- Reconnection on gRPC error ---

func TestReconnectsOnUnavailable(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	h.addErrorStream(ctx, status.Error(codes.Unavailable, "server unavailable"))
	h.addHangingStream(ctx)

	h.listener.Start(ctx)
	defer h.listener.Stop()

	time.Sleep(150 * time.Millisecond)
	assert.GreaterOrEqual(t, h.getCallCount(), 2)
}

func TestReconnectsOnInternalError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	h.addErrorStream(ctx, status.Error(codes.Internal, "internal"))
	h.addHangingStream(ctx)

	h.listener.Start(ctx)
	defer h.listener.Stop()

	time.Sleep(150 * time.Millisecond)
	assert.GreaterOrEqual(t, h.getCallCount(), 2)
}

// --- Does NOT reconnect on CANCELLED ---

func TestBreaksOutOnGRPCCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	h.addErrorStream(ctx, status.Error(codes.Canceled, "cancelled"))
	h.addHangingStream(ctx)

	h.listener.Start(ctx)
	defer h.listener.Stop()

	time.Sleep(150 * time.Millisecond)
	assert.Equal(t, 1, h.getCallCount())
}

// --- Does NOT reconnect after stop ---

func TestNoReconnectAfterStop(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	h.addHangingStream(ctx)

	h.listener.Start(ctx)
	time.Sleep(50 * time.Millisecond)
	h.listener.Stop()
	time.Sleep(150 * time.Millisecond)

	assert.Equal(t, 1, h.getCallCount())
}

// --- Pending acks cleared on disconnect ---

func TestFailPendingAcksClearsEventAcks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	h.addHangingStream(ctx)

	h.listener.Start(ctx)
	defer h.listener.Stop()
	time.Sleep(50 * time.Millisecond)

	ackKey := PendingAckKey{TaskID: "task1", SignalKey: 1}
	ch := h.listener.AddPendingEventAck(ackKey)

	h.listener.failPendingAcks(io.ErrUnexpectedEOF)

	select {
	case res := <-ch:
		require.Error(t, res.Err)
	case <-time.After(time.Second):
		t.Fatal("expected pending event ack to be failed")
	}

	assert.Equal(t, 0, h.listener.PendingEventAckCount())
}

func TestConnectFailurePreservesPendingAcksAndQueuedRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	l := zerolog.Nop()
	stream := newMockStream(ctx)
	firstDialFailed := make(chan struct{})
	attempts := 0
	listener := NewDurableTaskListener(
		"test-worker",
		func(ctx context.Context) (v1.V1Dispatcher_DurableTaskClient, error) {
			attempts++
			if attempts == 1 {
				close(firstDialFailed)
				return nil, status.Error(codes.Unavailable, "down")
			}
			return stream, nil
		},
		&l,
		WithReconnectInterval(100*time.Millisecond),
	)

	key := PendingAckKey{TaskID: "task1", SignalKey: 1}
	ackCh := listener.AddPendingEventAck(key)
	require.NoError(t, listener.SendRequest(ctx, &v1.DurableTaskRequest{
		Message: &v1.DurableTaskRequest_TriggerRuns{
			TriggerRuns: &v1.DurableTaskTriggerRunsRequest{
				DurableTaskExternalId: key.TaskID,
				InvocationCount:       int32(key.SignalKey),
			},
		},
	}))

	listener.Start(ctx)
	defer listener.Stop()
	<-firstDialFailed

	select {
	case result := <-ackCh:
		t.Fatalf("pending ack failed before its request was sent: %v", result.Err)
	case <-time.After(50 * time.Millisecond):
	}

	require.NotNil(t, awaitRequest(t, stream).GetRegisterWorker())
	sent := awaitRequest(t, stream).GetTriggerRuns()
	require.NotNil(t, sent)
	assert.Equal(t, key.TaskID, sent.GetDurableTaskExternalId())
	assert.Equal(t, int32(key.SignalKey), sent.GetInvocationCount())

	stream.recvCh <- &v1.DurableTaskResponse{
		Message: &v1.DurableTaskResponse_TriggerRunsAck{
			TriggerRunsAck: &v1.DurableTaskEventTriggerRunsAckResponse{
				DurableTaskExternalId: key.TaskID,
				InvocationCount:       int32(key.SignalKey),
			},
		},
	}

	select {
	case result := <-ackCh:
		require.NoError(t, result.Err)
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for ack after reconnect")
	}
}

// --- Pending callbacks survive disconnect ---

func TestPendingCallbacksSurviveDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	h.addEOFStream(ctx)
	h.addHangingStream(ctx)

	h.listener.Start(ctx)
	defer h.listener.Stop()

	cbKey := PendingCallbackKey{TaskID: "task1", SignalKey: 1, NodeID: 0, BranchID: 1}
	ch := h.listener.AddPendingCallback(cbKey)

	time.Sleep(150 * time.Millisecond)

	// Channel should NOT have a value - callbacks survive disconnect
	select {
	case <-ch:
		t.Fatal("pending callbacks should survive disconnect")
	default:
	}

	assert.Equal(t, 1, h.listener.PendingCallbackCount())
}

func TestPendingCallbackRecoveredFromWorkerStatusAfterReconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	first := h.addHangingStream(ctx)
	second := h.addHangingStream(ctx)
	key := PendingCallbackKey{TaskID: "task1", SignalKey: 2, BranchID: 3, NodeID: 4}
	// Pending callbacks must survive stream generation so waits can be reconciled after reconnect.
	callbackCh := h.listener.AddPendingCallback(key)

	h.listener.Start(ctx)
	defer h.listener.Stop()

	require.NotNil(t, awaitRequest(t, first).GetRegisterWorker())
	// EOF drops the old stream's direct-delivery mapping; the wait must not be lost with it.
	close(first.recvCh)

	require.NotNil(t, awaitRequest(t, second).GetRegisterWorker())
	// Replacement stream reports the exact wait key so the engine can replay a persisted completion.
	statusReq := awaitRequest(t, second).GetWorkerStatus()
	require.NotNil(t, statusReq)
	require.Len(t, statusReq.GetWaitingEntries(), 1)
	waiting := statusReq.GetWaitingEntries()[0]
	assert.Equal(t, key.TaskID, waiting.GetDurableTaskExternalId())
	assert.Equal(t, int32(key.SignalKey), waiting.GetInvocationCount())
	assert.Equal(t, key.BranchID, waiting.GetBranchId())
	assert.Equal(t, key.NodeID, waiting.GetNodeId())

	// Injected EntryCompleted models the engine recovery path after WorkerStatus reconciliation.
	second.recvCh <- &v1.DurableTaskResponse{
		Message: &v1.DurableTaskResponse_EntryCompleted{
			EntryCompleted: &v1.DurableTaskEventLogEntryCompletedResponse{
				Ref: &v1.DurableEventLogEntryRef{
					DurableTaskExternalId: waiting.GetDurableTaskExternalId(),
					InvocationCount:       waiting.GetInvocationCount(),
					BranchId:              waiting.GetBranchId(),
					NodeId:                waiting.GetNodeId(),
				},
				Payload: []byte("recovered"),
			},
		},
	}

	select {
	case result := <-callbackCh:
		require.NoError(t, result.Err)
		assert.Equal(t, []byte("recovered"), result.Resp.GetEntryCompleted().GetPayload())
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for completion recovered after reconnect")
	}
}

// --- Pending eviction acks cleared on disconnect ---

func TestFailPendingEvictionAcksOnDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	h.addEOFStream(ctx)
	h.addHangingStream(ctx)

	ackKey := PendingAckKey{TaskID: "task1", SignalKey: 1}
	ch := h.listener.AddPendingEvictionAck(ackKey)

	h.listener.Start(ctx)
	defer h.listener.Stop()

	time.Sleep(150 * time.Millisecond)

	select {
	case err := <-ch:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("expected pending eviction ack to be failed on disconnect")
	}

	assert.Equal(t, 0, h.listener.PendingEvictionAckCount())
}

// --- Still running after reconnect ---

func TestStillRunningAfterReconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	h.addEOFStream(ctx)
	h.addHangingStream(ctx)

	h.listener.Start(ctx)
	defer h.listener.Stop()

	time.Sleep(150 * time.Millisecond)
	assert.True(t, h.listener.IsRunning())
}

func TestNewStreamAfterReconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	h.addEOFStream(ctx)
	h.addHangingStream(ctx)

	h.listener.Start(ctx)
	defer h.listener.Stop()

	time.Sleep(150 * time.Millisecond)
	assert.GreaterOrEqual(t, h.listener.StreamSeq(), 2)
}

func TestDispatchErrorDeliversNonDeterminismError(t *testing.T) {
	l := zerolog.Nop()
	listener := NewDurableTaskListener(
		"test-worker",
		func(ctx context.Context) (v1.V1Dispatcher_DurableTaskClient, error) { return nil, io.EOF },
		&l,
	)

	ackKey := PendingAckKey{TaskID: "task-x", SignalKey: 7}
	ackCh := listener.AddPendingEventAck(ackKey)

	listener.dispatchResponse(&v1.DurableTaskResponse{
		Message: &v1.DurableTaskResponse_Error{
			Error: &v1.DurableTaskErrorResponse{
				Ref: &v1.DurableEventLogEntryRef{
					DurableTaskExternalId: "task-x",
					InvocationCount:       7,
					NodeId:                3,
				},
				ErrorType:    v1.DurableTaskErrorType_DURABLE_TASK_ERROR_TYPE_NONDETERMINISM,
				ErrorMessage: "branch drift",
			},
		},
	})

	select {
	case res := <-ackCh:
		require.Error(t, res.Err)
		nde, ok := res.Err.(*NonDeterminismError)
		require.True(t, ok, "expected NonDeterminismError, got %T", res.Err)
		assert.Equal(t, "task-x", nde.TaskExternalID)
		assert.Equal(t, int32(7), nde.InvocationCount)
		assert.Equal(t, int64(3), nde.NodeID)
	case <-time.After(time.Second):
		t.Fatal("expected error to be dispatched to pending event ack")
	}
}

func TestServerEvictInvokesCallbackAndCleansState(t *testing.T) {
	l := zerolog.Nop()
	listener := NewDurableTaskListener(
		"test-worker",
		func(ctx context.Context) (v1.V1Dispatcher_DurableTaskClient, error) { return nil, io.EOF },
		&l,
	)

	var mu sync.Mutex
	var calls []string

	listener.SetServerEvictCallback(func(taskID string, invocation int32, reason string) {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, taskID)
	})

	staleKey := PendingCallbackKey{TaskID: "task-y", SignalKey: 1, BranchID: 0, NodeID: 1}
	cbCh := listener.AddPendingCallback(staleKey)

	ackKey := PendingAckKey{TaskID: "task-y", SignalKey: 1}
	ackCh := listener.AddPendingEventAck(ackKey)

	listener.dispatchResponse(&v1.DurableTaskResponse{
		Message: &v1.DurableTaskResponse_ServerEvict{
			ServerEvict: &v1.DurableTaskServerEvictNotice{
				DurableTaskExternalId: "task-y",
				InvocationCount:       1,
				Reason:                "capacity",
			},
		},
	})

	mu.Lock()
	gotCalls := append([]string{}, calls...)
	mu.Unlock()
	require.Equal(t, []string{"task-y"}, gotCalls)

	select {
	case res := <-cbCh:
		require.Error(t, res.Err)
	case <-time.After(time.Second):
		t.Fatal("expected stale pending callback to be cancelled")
	}

	select {
	case res := <-ackCh:
		require.Error(t, res.Err)
	case <-time.After(time.Second):
		t.Fatal("expected stale pending event ack to be cancelled")
	}

	assert.Equal(t, 0, listener.PendingCallbackCount())
	assert.Equal(t, 0, listener.PendingEventAckCount())
}

func TestSendEvictionRequestTimesOut(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	l := zerolog.Nop()
	listener := NewDurableTaskListener(
		"test-worker",
		func(ctx context.Context) (v1.V1Dispatcher_DurableTaskClient, error) {
			s := newMockStream(ctx)
			return s, nil
		},
		&l,
		WithReconnectInterval(10*time.Millisecond),
		WithEvictionAckTimeout(50*time.Millisecond),
	)

	listener.Start(ctx)
	defer listener.Stop()

	err := listener.SendEvictionRequest(ctx, "task-z", 1)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timed out")
	assert.Equal(t, 0, listener.PendingEvictionAckCount())
}

func TestBufferedCompletionDeliveredToLateConsumer(t *testing.T) {
	l := zerolog.Nop()
	listener := NewDurableTaskListener(
		"test-worker",
		func(ctx context.Context) (v1.V1Dispatcher_DurableTaskClient, error) { return nil, io.EOF },
		&l,
	)

	listener.dispatchResponse(&v1.DurableTaskResponse{
		Message: &v1.DurableTaskResponse_EntryCompleted{
			EntryCompleted: &v1.DurableTaskEventLogEntryCompletedResponse{
				Ref: &v1.DurableEventLogEntryRef{
					DurableTaskExternalId: "task-q",
					InvocationCount:       2,
					BranchId:              1,
					NodeId:                4,
				},
				Payload: []byte("hello"),
			},
		},
	})

	assert.Equal(t, 1, listener.BufferedCompletionCount())

	key := PendingCallbackKey{TaskID: "task-q", SignalKey: 2, BranchID: 1, NodeID: 4}
	ch := listener.AddPendingCallback(key)

	select {
	case res := <-ch:
		require.NoError(t, res.Err)
		require.NotNil(t, res.Resp)
	case <-time.After(time.Second):
		t.Fatal("expected buffered completion to be delivered")
	}

	assert.Equal(t, 0, listener.BufferedCompletionCount())
}

func TestDurableTaskListenerCancellationDuringSleep(t *testing.T) {
	l := zerolog.Nop()
	connectCh := make(chan struct{})

	listener := NewDurableTaskListener(
		"test-worker",
		func(ctx context.Context) (v1.V1Dispatcher_DurableTaskClient, error) {
			close(connectCh)
			return nil, status.Error(codes.Unavailable, "down")
		},
		&l,
		WithReconnectInterval(time.Second),
	)

	ctx, cancel := context.WithCancel(context.Background())
	listener.Start(ctx)

	require.Eventually(t, func() bool {
		select {
		case <-connectCh:
			return true
		default:
			return false
		}
	}, 2*time.Second, 10*time.Millisecond)

	cancel()

	require.Eventually(t, func() bool {
		return !listener.IsRunning()
	}, 2*time.Second, 10*time.Millisecond)
}

// SendRequest returns when its context ends or the listener is stopped, so a caller is never
// held on a stopped listener's full queue.
func TestSendRequestReturnsOnContextOrStop(t *testing.T) {
	l := zerolog.Nop()
	listener := NewDurableTaskListener("test-worker", func(context.Context) (v1.V1Dispatcher_DurableTaskClient, error) {
		return nil, status.Error(codes.Unavailable, "down")
	}, &l)

	req := &v1.DurableTaskRequest{Message: &v1.DurableTaskRequest_WaitFor{WaitFor: &v1.DurableTaskWaitForRequest{DurableTaskExternalId: "task"}}}

	// fill the bounded queue; the listener is not started so nothing drains it
	for i := 0; i < cap(listener.requestQueue); i++ {
		require.NoError(t, listener.SendRequest(context.Background(), req))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, listener.SendRequest(ctx, req), context.DeadlineExceeded)

	blocked := make(chan error, 1)
	go func() { blocked <- listener.SendRequest(context.Background(), req) }()

	select {
	case err := <-blocked:
		t.Fatalf("send returned early: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	listener.Stop()

	select {
	case err := <-blocked:
		require.ErrorIs(t, err, errDurableTaskListenerStopped)
	case <-time.After(time.Second):
		t.Fatal("send stayed blocked after Stop")
	}

	require.ErrorIs(t, listener.SendRequest(context.Background(), req), errDurableTaskListenerStopped)
}

func awaitWaitingEntries(t *testing.T, stream *mockDurableTaskStream, expectedCount int) []*v1.DurableTaskAwaitedCompletedEntry {
	t.Helper()

	entries := make([]*v1.DurableTaskAwaitedCompletedEntry, 0, expectedCount)
	for len(entries) < expectedCount {
		statusReq := awaitRequest(t, stream).GetWorkerStatus()
		require.NotNil(t, statusReq)
		entries = append(entries, statusReq.GetWaitingEntries()...)
	}

	return entries
}

func TestWorkerStatusListsOnlyNewlyPendingCallbacks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	stream := h.addHangingStream(ctx)
	h.listener.Start(ctx)
	defer h.listener.Stop()

	require.NotNil(t, awaitRequest(t, stream).GetRegisterWorker())

	for nodeID := range 300 {
		h.listener.AddPendingCallback(PendingCallbackKey{TaskID: "task1", SignalKey: 1, NodeID: int64(nodeID)})
	}
	require.Len(t, awaitWaitingEntries(t, stream, 300), 300)

	for nodeID := range 50 {
		h.listener.AddPendingCallback(PendingCallbackKey{TaskID: "task2", SignalKey: 1, NodeID: int64(nodeID)})
	}
	entries := awaitWaitingEntries(t, stream, 50)

	require.Len(t, entries, 50)
	for _, entry := range entries {
		assert.Equal(t, "task2", entry.GetDurableTaskExternalId())
	}
}

func TestPeriodicWorkerStatusSkipsRecentlyRegisteredCallbacks(t *testing.T) {
	h := newTestHarness()
	registeredAt := time.Now()

	completedKey := PendingCallbackKey{TaskID: "task1", SignalKey: 1, NodeID: 1}
	pendingKey := PendingCallbackKey{TaskID: "task1", SignalKey: 1, NodeID: 2}
	h.listener.AddPendingCallback(completedKey)
	h.listener.AddPendingCallback(pendingKey)

	assert.Empty(t, h.listener.longPendingCallbackKeys(registeredAt))

	h.listener.removePendingCallback(completedKey)

	assert.Equal(
		t,
		[]PendingCallbackKey{pendingKey},
		h.listener.longPendingCallbackKeys(registeredAt.Add(time.Minute)),
	)

	h.listener.removePendingCallback(pendingKey)

	assert.Empty(t, h.listener.pendingCallbackRegisteredAt)
	assert.Empty(t, h.listener.newlyPendingCallbackKeys)
}

func TestWorkerStatusRequestsAreSplitByMaxEntries(t *testing.T) {
	keys := make([]PendingCallbackKey, 25)
	for nodeID := range keys {
		keys[nodeID] = PendingCallbackKey{TaskID: "task1", SignalKey: 1, NodeID: int64(nodeID)}
	}

	requests := workerStatusRequests("test-worker", keys, nil, 10)

	require.Len(t, requests, 3)
	assert.Len(t, requests[0].GetWorkerStatus().GetWaitingEntries(), 10)
	assert.Len(t, requests[1].GetWorkerStatus().GetWaitingEntries(), 10)
	assert.Len(t, requests[2].GetWorkerStatus().GetWaitingEntries(), 5)
	assert.Empty(t, workerStatusRequests("test-worker", nil, nil, 10))
}

// --- Trigger runs ---

func TestSendTriggerRunsRequestSplitsChildrenAcrossRequests(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	stream := h.addHangingStream(ctx)
	h.listener.Start(ctx)
	defer h.listener.Stop()

	require.NotNil(t, awaitRequest(t, stream).GetRegisterWorker())

	childCount := 2*triggerRunsMaxChildrenPerRequest + 50
	triggerOpts := make([]*v1.TriggerWorkflowRequest, childCount)
	for i := range triggerOpts {
		triggerOpts[i] = &v1.TriggerWorkflowRequest{Name: fmt.Sprintf("child-%d", i)}
	}

	requestSizes := make(chan int, 3)
	go func() {
		nextNodeID := int64(0)
		for range 3 {
			var triggerRuns *v1.DurableTaskTriggerRunsRequest
			select {
			case req := <-stream.sendCh:
				triggerRuns = req.GetTriggerRuns()
			case <-ctx.Done():
				return
			}

			runEntries := make([]*v1.DurableTaskRunAckEntry, len(triggerRuns.GetTriggerOpts()))
			for i, opt := range triggerRuns.GetTriggerOpts() {
				runEntries[i] = &v1.DurableTaskRunAckEntry{NodeId: nextNodeID, WorkflowRunExternalId: opt.GetName()}
				nextNodeID++
			}
			requestSizes <- len(runEntries)

			stream.recvCh <- &v1.DurableTaskResponse{
				Message: &v1.DurableTaskResponse_TriggerRunsAck{
					TriggerRunsAck: &v1.DurableTaskEventTriggerRunsAckResponse{
						DurableTaskExternalId: triggerRuns.GetDurableTaskExternalId(),
						InvocationCount:       triggerRuns.GetInvocationCount(),
						RunEntries:            runEntries,
					},
				},
			}
		}
	}()

	entries, err := h.listener.SendTriggerRunsRequest(ctx, "task1", 1, triggerOpts)
	require.NoError(t, err)

	assert.Equal(t, triggerRunsMaxChildrenPerRequest, <-requestSizes)
	assert.Equal(t, triggerRunsMaxChildrenPerRequest, <-requestSizes)
	assert.Equal(t, 50, <-requestSizes)

	require.Len(t, entries, childCount)
	for i, entry := range entries {
		assert.Equal(t, int64(i), entry.NodeID)
		assert.Equal(t, fmt.Sprintf("child-%d", i), entry.WorkflowRunID)
	}
}

func TestSendTriggerRunsRequestAppliesDefaultAckCeiling(t *testing.T) {
	t.Run("caps context without deadline", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		h := newTestHarness()
		h.listener.triggerAckTTL = 50 * time.Millisecond
		stream := h.addHangingStream(ctx)
		h.listener.Start(ctx)
		defer h.listener.Stop()

		require.NotNil(t, awaitRequest(t, stream).GetRegisterWorker())

		entries, err := h.listener.SendTriggerRunsRequest(
			context.WithoutCancel(ctx),
			"task1",
			1,
			[]*v1.TriggerWorkflowRequest{{Name: "child-0"}},
		)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Nil(t, entries)
		assert.Zero(t, h.listener.PendingEventAckCount())
	})

	t.Run("preserves caller explicit deadline", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		h := newTestHarness()
		h.listener.triggerAckTTL = 20 * time.Millisecond
		stream := h.addHangingStream(ctx)
		h.listener.Start(ctx)
		defer h.listener.Stop()

		require.NotNil(t, awaitRequest(t, stream).GetRegisterWorker())

		go func() {
			req := awaitRequest(t, stream)
			tr := req.GetTriggerRuns()
			if tr == nil {
				return
			}
			time.Sleep(60 * time.Millisecond)
			stream.recvCh <- &v1.DurableTaskResponse{
				Message: &v1.DurableTaskResponse_TriggerRunsAck{
					TriggerRunsAck: &v1.DurableTaskEventTriggerRunsAckResponse{
						DurableTaskExternalId: tr.GetDurableTaskExternalId(),
						InvocationCount:       tr.GetInvocationCount(),
						RunEntries: []*v1.DurableTaskRunAckEntry{
							{NodeId: 1, WorkflowRunExternalId: "child-run-1"},
						},
					},
				},
			}
		}()

		explicitCtx, cancelExplicit := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancelExplicit()

		entries, err := h.listener.SendTriggerRunsRequest(
			explicitCtx,
			"task1",
			1,
			[]*v1.TriggerWorkflowRequest{{Name: "child-0"}},
		)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		assert.Equal(t, "child-run-1", entries[0].WorkflowRunID)
	})
}

// An event that reached its ack ceiling without an answer leaves the engine's log possibly
// ahead of the task, so nothing else may be recorded under that invocation. A stream reset
// is not such a case: the event is sent again, which
// TestPendingEventIsResentAfterStreamReset covers.
func TestNoEventIsSentAfterAnUnacknowledgedOne(t *testing.T) {
	children := []*v1.TriggerWorkflowRequest{{Name: "child"}}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	h.listener.triggerAckTTL = 50 * time.Millisecond
	firstStream := h.addHangingStream(ctx)
	h.addHangingStream(ctx)
	h.listener.Start(ctx)
	defer h.listener.Stop()
	require.NotNil(t, awaitRequest(t, firstStream).GetRegisterWorker())

	spawnErr := make(chan error, 1)
	go func() {
		_, err := h.listener.SendTriggerRunsRequest(ctx, "task1", 1, children)
		spawnErr <- err
	}()
	require.NotNil(t, awaitRequest(t, firstStream).GetTriggerRuns())
	require.Error(t, <-spawnErr)

	sendCtx, cancelSend := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancelSend()

	_, err := h.listener.SendWaitForRequest(sendCtx, "task1", 1, nil, "")
	require.ErrorContains(t, err, "never acknowledged")
	_, err = h.listener.SendMemoRequest(sendCtx, "task1", 1, []byte("key"))
	require.ErrorContains(t, err, "never acknowledged")
	_, err = h.listener.SendTriggerRunsRequest(sendCtx, "task1", 1, children)
	require.ErrorContains(t, err, "never acknowledged")

	_, err = h.listener.SendMemoRequest(sendCtx, "task1", 2, []byte("key"))
	require.ErrorIs(t, err, context.DeadlineExceeded, "the next invocation can still send events")
}

// A durable wait reports the context's cancellation cause, so a task body can tell an
// eviction (the run resumes on a worker later) from a genuine cancellation or failure. The
// error still matches ctx.Err(), which callers check for context.Canceled.
func TestDurableWaitReturnsContextCause(t *testing.T) {
	errCause := errors.New("wait interrupted")

	testCases := []struct {
		name string
		// sendsRequest is true when the call queues a request before waiting for an ack,
		// so the test must drain the queue before cancelling.
		sendsRequest bool
		// fillQueue leaves no room in the request queue, so the call blocks on the send
		// rather than on an ack.
		fillQueue bool
		call      func(ctx context.Context, listener *DurableTaskListener) error
	}{
		{
			name: "WaitForCallback",
			call: func(ctx context.Context, listener *DurableTaskListener) error {
				_, err := listener.WaitForCallback(ctx, "task1", 1, 0, 3)
				return err
			},
		},
		{
			name:         "SendWaitForRequest",
			sendsRequest: true,
			call: func(ctx context.Context, listener *DurableTaskListener) error {
				_, err := listener.SendWaitForRequest(ctx, "task1", 1, &v1.DurableEventListenerConditions{}, "")
				return err
			},
		},
		{
			name:         "SendMemoRequest",
			sendsRequest: true,
			call: func(ctx context.Context, listener *DurableTaskListener) error {
				_, err := listener.SendMemoRequest(ctx, "task1", 1, []byte("key"))
				return err
			},
		},
		{
			name:      "SendRequest",
			fillQueue: true,
			call: func(ctx context.Context, listener *DurableTaskListener) error {
				return listener.SendRequest(ctx, &v1.DurableTaskRequest{Message: &v1.DurableTaskRequest_Memo{
					Memo: &v1.DurableTaskMemoRequest{DurableTaskExternalId: "task1"},
				}})
			},
		},
		{
			name:         "SendTriggerRunsRequest",
			sendsRequest: true,
			call: func(ctx context.Context, listener *DurableTaskListener) error {
				_, err := listener.SendTriggerRunsRequest(ctx, "task1", 1, []*v1.TriggerWorkflowRequest{{Name: "child"}})
				return err
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			l := zerolog.Nop()
			listener := NewDurableTaskListener(
				"test-worker",
				func(context.Context) (v1.V1Dispatcher_DurableTaskClient, error) { return nil, io.EOF },
				&l,
			)

			if tc.fillQueue {
				req := &v1.DurableTaskRequest{Message: &v1.DurableTaskRequest_Memo{Memo: &v1.DurableTaskMemoRequest{}}}
				for len(listener.requestQueue) < cap(listener.requestQueue) {
					require.NoError(t, listener.SendRequest(context.Background(), req))
				}
			}

			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)

			errCh := make(chan error, 1)
			go func() { errCh <- tc.call(ctx, listener) }()

			if tc.sendsRequest {
				// the listener is not started, so the request stays queued; receiving it
				// means the send has returned and only the ack wait is left to cancel
				select {
				case <-listener.requestQueue:
				case <-time.After(time.Second):
					t.Fatal("request was never queued")
				}
			}

			cancel(errCause)

			select {
			case err := <-errCh:
				require.ErrorIs(t, err, errCause)
				require.ErrorIs(t, err, context.Canceled, "callers still match on context.Canceled")
			case <-time.After(time.Second):
				t.Fatal("durable wait did not return after cancellation")
			}
		})
	}
}

// awaitEventRequest returns the next request on the stream that is not a worker status,
// which the listener sends of its own accord whenever a callback becomes pending.
func awaitEventRequest(t *testing.T, stream *mockDurableTaskStream) *v1.DurableTaskRequest {
	t.Helper()

	for {
		if req := awaitRequest(t, stream); req.GetWorkerStatus() == nil {
			return req
		}
	}
}

// A registration that was in flight when the stream reset is sent again on the next stream,
// so the wait survives a reconnect instead of failing the task.
func TestPendingEventIsResentAfterStreamReset(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := newTestHarness()
	first := h.addHangingStream(ctx)
	second := h.addHangingStream(ctx)
	h.listener.Start(ctx)
	defer h.listener.Stop()

	require.NotNil(t, awaitRequest(t, first).GetRegisterWorker())

	type waitResult struct {
		payload []byte
		err     error
	}
	results := make(chan waitResult, 1)
	go func() {
		payload, err := h.listener.SendWaitForRequest(ctx, "task1", 1, nil, "")
		results <- waitResult{payload: payload, err: err}
	}()

	require.NotNil(t, awaitEventRequest(t, first).GetWaitFor())

	// the stream resets with the ack still outstanding
	close(first.recvCh)

	require.NotNil(t, awaitRequest(t, second).GetRegisterWorker())
	require.NotNil(t, awaitEventRequest(t, second).GetWaitFor(), "the registration is sent again")

	ref := &v1.DurableEventLogEntryRef{
		DurableTaskExternalId: "task1",
		InvocationCount:       1,
		BranchId:              2,
		NodeId:                3,
	}
	second.recvCh <- &v1.DurableTaskResponse{
		Message: &v1.DurableTaskResponse_WaitForAck{
			WaitForAck: &v1.DurableTaskEventWaitForAckResponse{Ref: ref},
		},
	}
	second.recvCh <- &v1.DurableTaskResponse{
		Message: &v1.DurableTaskResponse_EntryCompleted{
			EntryCompleted: &v1.DurableTaskEventLogEntryCompletedResponse{Ref: ref, Payload: []byte("completed")},
		},
	}

	select {
	case res := <-results:
		require.NoError(t, res.err)
		assert.Equal(t, []byte("completed"), res.payload)
	case <-time.After(2 * time.Second):
		t.Fatal("the durable wait never completed after the reconnect")
	}
}

// A pending event that cannot be queued again on a reset still fails its caller, and its
// invocation stays closed to further events.
func TestPendingEventFailsWhenItCannotBeResentAfterStreamReset(t *testing.T) {
	l := zerolog.Nop()
	listener := NewDurableTaskListener("test-worker", func(context.Context) (v1.V1Dispatcher_DurableTaskClient, error) {
		return nil, io.EOF
	}, &l)

	req := &v1.DurableTaskRequest{Message: &v1.DurableTaskRequest_WaitFor{WaitFor: &v1.DurableTaskWaitForRequest{
		DurableTaskExternalId: "task1",
		InvocationCount:       1,
	}}}

	key := PendingAckKey{TaskID: "task1", SignalKey: 1}
	ackCh := listener.AddPendingEventAck(key)
	require.NoError(t, listener.sendEventRequest(context.Background(), key, req))

	// the listener is not started, so nothing drains the queue and the reset finds no room
	for len(listener.requestQueue) < cap(listener.requestQueue) {
		require.NoError(t, listener.SendRequest(context.Background(), req))
	}

	resetErr := errors.New("connection reset: stream ended")
	listener.resendPendingEventsAfterReset(resetErr)

	select {
	case res := <-ackCh:
		require.ErrorIs(t, res.Err, resetErr)
	default:
		t.Fatal("expected the pending event to fail when it could not be sent again")
	}

	require.ErrorContains(t, listener.errorIfEarlierEventUnacknowledged(key), "never acknowledged")
}
