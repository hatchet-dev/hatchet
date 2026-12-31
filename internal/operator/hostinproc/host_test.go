//go:build !e2e && !load && !rampup && !integration

package hostinproc_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/operator/hostinproc"
	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	"github.com/hatchet-dev/hatchet/internal/services/operatorsvc"
	"github.com/hatchet-dev/hatchet/internal/services/operatorsvc/operatorsvctest"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/internal/services/shared/routing"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/operator/operatortest"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

const eventually = 5 * time.Second

// testHost is a Host over in-memory doubles, with the doubles kept for assertions.
type testHost struct {
	*hostinproc.Host

	tenant     *sqlcv1.Tenant
	operators  *operatorsvctest.OperatorStore
	workers    *operatorsvctest.WorkerStore
	dispatcher *operatorsvctest.Dispatcher
	workflows  *operatorsvctest.WorkflowStore
}

type hostOpts struct {
	svcOpts   []operatorsvc.Opt
	hostOpts  []hostinproc.Opt
	workflows bool
}

func newTestHost(t *testing.T, o hostOpts) *testHost {
	t.Helper()

	l := zerolog.Nop()
	tenant := &sqlcv1.Tenant{ID: uuid.New()}
	operators := operatorsvctest.NewOperatorStore()
	workers := operatorsvctest.NewWorkerStore()
	d := operatorsvctest.NewDispatcher()

	svc, err := operatorsvc.New(
		append([]operatorsvc.Opt{
			operatorsvc.WithOperatorStore(operators),
			operatorsvc.WithWorkerStore(workers),
			operatorsvc.WithDispatcherBackend(d),
			operatorsvc.WithDispatcherId(uuid.New()),
			operatorsvc.WithLogger(&l),
		}, o.svcOpts...)...,
	)
	require.NoError(t, err)

	t.Cleanup(func() { _ = svc.Cleanup() })

	hostOpts := []hostinproc.Opt{
		hostinproc.WithService(svc),
		hostinproc.WithTenantStore(operatorsvctest.NewTenantStore(tenant)),
		hostinproc.WithHeartbeatStore(workers),
		hostinproc.WithLogger(&l),
		hostinproc.WithHeartbeatInterval(time.Hour),
	}

	th := &testHost{tenant: tenant, operators: operators, workers: workers, dispatcher: d}

	if o.workflows {
		th.workflows = operatorsvctest.NewWorkflowStore()
		hostOpts = append(hostOpts, hostinproc.WithAdminService(th.workflows), hostinproc.WithWorkflowStore(th.workflows))
	}

	host, err := hostinproc.New(append(hostOpts, o.hostOpts...)...)
	require.NoError(t, err)

	t.Cleanup(host.Close)

	th.Host = host

	return th
}

// claimedRow seeds an operator row the way the REST API creates a DAG operator.
func (h *testHost) claimedRow() *sqlcv1.V1Operator {
	return h.operators.Put(&sqlcv1.V1Operator{ID: uuid.New(), TenantID: h.tenant.ID, Name: "dag", Kind: sqlcv1.V1OperatorKindDAG, LeasingManager: sqlcv1.V1OperatorLeasingManagerDISPATCHER, Config: []byte(`{}`)})
}

type nopHandler struct{}

func (nopHandler) HandleAction(context.Context, *contracts.AssignedAction) error { return nil }

func startAction(payload string) *contracts.AssignedAction {
	return &contracts.AssignedAction{
		ActionType:        contracts.ActionType_START_STEP_RUN,
		TaskId:            "task-1",
		TaskRunExternalId: uuid.NewString(),
		ActionId:          "echo:run",
		ActionPayload:     payload,
	}
}

func TestOpenClaimedRow(t *testing.T) {
	h := newTestHost(t, hostOpts{})
	row := h.claimedRow()
	handler := nopHandler{}

	s, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, OperatorId: &row.ID}, operator.OpenOpts{
		Handler:    handler,
		Actions:    []string{"a_orchestrator", "b_orchestrator"},
		SlotConfig: map[string]int32{"durable": 4},
		Labels:     map[string]interface{}{"region": "eu", "rank": 3},
	})
	require.NoError(t, err)

	reg := s.Registration()
	assert.Equal(t, h.tenant.ID, reg.TenantId)
	assert.Equal(t, row.ID, reg.OperatorId)
	assert.False(t, reg.Resumed)
	assert.Equal(t, 1, h.operators.Count(), "a claimed row is not upserted")

	created := h.workers.Created()
	require.Len(t, created, 1)
	assert.Equal(t, "dag", created[0].Name)
	assert.Equal(t, map[string]int32{"durable": 4}, created[0].SlotConfig)
	assert.Len(t, h.workers.Labels(reg.WorkerId), 2)

	// the fence id on the worker row is the dispatcher's session key
	sessionLog := h.workers.SessionLog()
	require.Len(t, sessionLog, 1)
	assert.Equal(t, sessionLog, h.dispatcher.SessionIdLog())
	assert.True(t, h.workers.IsActive(reg.WorkerId))

	require.Len(t, h.dispatcher.Handlers(), 1)
	assert.Equal(t, handler, h.dispatcher.Handlers()[0], "the dispatcher delivers to the handler directly")

	assert.ElementsMatch(t, []string{"a_orchestrator", "b_orchestrator"}, h.workers.ActionSet(reg.WorkerId), "the initial actions are linked before Open returns")
	assert.Equal(t, 1, h.SessionCount())

	require.NoError(t, s.Close(t.Context()))

	assert.Equal(t, []string{"release", "activate", "pause", "deactivate"}, h.workers.Ops(), "Close is pause then deactivate")
	assert.False(t, h.workers.IsActive(reg.WorkerId))
	assert.Equal(t, 1, h.dispatcher.ReleasedCount())
	assert.Zero(t, h.SessionCount())

	require.NoError(t, s.Close(t.Context()), "Close is idempotent")
	assert.ErrorIs(t, s.AddActions(t.Context(), []string{"x"}), operator.ErrSessionClosed)
	assert.ErrorIs(t, s.Flush(t.Context()), operator.ErrSessionClosed)
	assert.ErrorIs(t, s.Pause(t.Context()), operator.ErrSessionClosed)
}

func TestOpenByName(t *testing.T) {
	h := newTestHost(t, hostOpts{})

	s, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, Name: "contract-op"}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	t.Cleanup(func() { _ = s.Close(t.Context()) })

	op, err := h.operators.GetOperatorById(t.Context(), s.Registration().OperatorId)
	require.NoError(t, err)
	assert.Equal(t, "contract-op", op.Name)
	assert.Equal(t, sqlcv1.V1OperatorKindGRPC, op.Kind, "the kind defaults to GRPC")
	assert.Equal(t, sqlcv1.V1OperatorLeasingManagerSELF, op.LeasingManager, "the leasing defaults to SELF")

	created := h.workers.Created()
	require.Len(t, created, 1)
	assert.True(t, created[0].IsExemptFromLimits, "every worker the in-process host creates is engine infrastructure")

	// the same name opens another worker of the same operator
	again, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, Name: "contract-op"}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	t.Cleanup(func() { _ = again.Close(t.Context()) })

	assert.Equal(t, s.Registration().OperatorId, again.Registration().OperatorId)
	assert.NotEqual(t, s.Registration().WorkerId, again.Registration().WorkerId)
	assert.Equal(t, 2, h.SessionCount())
}

func TestOpenRejects(t *testing.T) {
	h := newTestHost(t, hostOpts{})

	_, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, Name: "op"}, operator.OpenOpts{})
	require.Error(t, err, "a handler is required")

	_, err = h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID}, operator.OpenOpts{Handler: nopHandler{}})
	require.Error(t, err, "an operator id or a name is required")

	_, err = h.Open(t.Context(), operator.Identity{TenantId: uuid.New(), Name: "op"}, operator.OpenOpts{Handler: nopHandler{}})
	require.Error(t, err, "an unknown tenant is refused")

	other := h.operators.Put(&sqlcv1.V1Operator{ID: uuid.New(), TenantID: uuid.New(), Name: "dag", Kind: sqlcv1.V1OperatorKindDAG})
	_, err = h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, OperatorId: &other.ID}, operator.OpenOpts{Handler: nopHandler{}})
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "another tenant's row is refused")

	assert.Zero(t, h.SessionCount())
	assert.Zero(t, h.dispatcher.SessionCount())
}

// Deltas larger than one engine delta are chunked; a delta the budget refuses fails the open and
// leaves no half-open worker behind. Reopening a claimed row releases the links of the worker it
// was on, so the budget is the catalog's size, not the catalog times the number of restarts.
func TestOpenInitialActionsChunkedAndBudgeted(t *testing.T) {
	h := newTestHost(t, hostOpts{svcOpts: []operatorsvc.Opt{operatorsvc.WithMaxActionsPerOperator(1500)}})
	row := h.claimedRow()

	actions := make([]string, 0, 1501)

	for i := 0; i < 1501; i++ {
		actions = append(actions, fmt.Sprintf("wf%d_orchestrator", i))
	}

	s, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, OperatorId: &row.ID}, operator.OpenOpts{Handler: nopHandler{}, Actions: actions[:1500]})
	require.NoError(t, err)
	first := s.Registration().WorkerId
	assert.Len(t, h.workers.ActionSet(first), 1500)

	require.NoError(t, s.Close(t.Context()))

	// the first worker held the whole budget; reopening the row frees it for the next worker
	s, err = h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, OperatorId: &row.ID}, operator.OpenOpts{Handler: nopHandler{}, Actions: actions[:1500]})
	require.NoError(t, err)
	assert.Empty(t, h.workers.ActionSet(first), "the closed worker's links are released")
	assert.Len(t, h.workers.ActionSet(s.Registration().WorkerId), 1500)

	require.NoError(t, s.Close(t.Context()))

	// a catalog larger than the budget is refused on its second chunk, whole
	_, err = h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, OperatorId: &row.ID}, operator.OpenOpts{Handler: nopHandler{}, Actions: actions})
	require.Error(t, err)
	assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(errors.Unwrap(err)))

	assert.Zero(t, h.SessionCount())
	assert.Equal(t, 3, h.dispatcher.ReleasedCount(), "the session opened for the refused worker is released")
	assert.Equal(t, []string{
		"release", "activate", "pause", "deactivate",
		"release", "activate", "pause", "deactivate",
		"release", "activate", "pause", "deactivate",
	}, h.workers.Ops(), "the refused worker is closed like any other")
}

func TestDeltasAreSynchronous(t *testing.T) {
	h := newTestHost(t, hostOpts{})
	row := h.claimedRow()

	s, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, OperatorId: &row.ID}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	t.Cleanup(func() { _ = s.Close(t.Context()) })

	workerId := s.Registration().WorkerId

	// a DAG operator's actions are the orchestrator ids of the tenant's DAG workflows, as the
	// engine stores them: lower-cased, without a ":"
	require.NoError(t, s.AddActions(t.Context(), []string{"a_orchestrator", "b_orchestrator"}))
	assert.ElementsMatch(t, []string{"a_orchestrator", "b_orchestrator"}, h.workers.ActionSet(workerId))

	require.NoError(t, s.RemoveActions(t.Context(), []string{"a_orchestrator", "missing_orchestrator"}))
	assert.Equal(t, []string{"b_orchestrator"}, h.workers.ActionSet(workerId))

	require.NoError(t, s.Flush(t.Context()))

	err = s.AddActions(t.Context(), []string{"not an action id"})
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	err = s.AddActions(t.Context(), []string{"svc:a"})
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), "a DAG operator holds no worker action")
}

func TestHeartbeatCoversOpenAndDrainingSessions(t *testing.T) {
	h := newTestHost(t, hostOpts{hostOpts: []hostinproc.Opt{hostinproc.WithHeartbeatInterval(5 * time.Millisecond)}})

	first, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, Name: "a"}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	second, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, Name: "b"}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	both := []uuid.UUID{first.Registration().WorkerId, second.Registration().WorkerId}

	require.Eventually(t, func() bool {
		beats := h.workers.BulkHeartbeats()

		if len(beats) == 0 {
			return false
		}

		return assert.ObjectsAreEqual(len(both), len(beats[len(beats)-1])) && containsAll(beats[len(beats)-1], both)
	}, eventually, time.Millisecond, "one bulk heartbeat covers every open session")

	// a paused session is still heartbeated: it is draining, not gone
	require.NoError(t, first.Pause(t.Context()))
	assert.True(t, h.workers.IsPaused(first.Registration().WorkerId))

	require.NoError(t, second.Close(t.Context()))

	require.Eventually(t, func() bool {
		beats := h.workers.BulkHeartbeats()
		last := beats[len(beats)-1]

		return len(last) == 1 && last[0] == first.Registration().WorkerId
	}, eventually, time.Millisecond, "a closed session leaves the heartbeat set")

	require.NoError(t, first.Close(t.Context()))
	assert.Equal(t, []string{"activate", "activate", "pause", "pause", "deactivate", "deactivate"}, h.workers.Ops(), "a session paused before Close is not paused again")

	before := len(h.workers.BulkHeartbeats())
	time.Sleep(20 * time.Millisecond)
	assert.Equal(t, before, len(h.workers.BulkHeartbeats()), "nothing is written with no session open")
}

func containsAll(have []uuid.UUID, want []uuid.UUID) bool {
	set := make(map[uuid.UUID]struct{}, len(have))

	for _, id := range have {
		set[id] = struct{}{}
	}

	for _, id := range want {
		if _, ok := set[id]; !ok {
			return false
		}
	}

	return true
}

func TestSendStepActionEvent(t *testing.T) {
	h := newTestHost(t, hostOpts{})

	s, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, Name: "a"}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	t.Cleanup(func() { _ = s.Close(t.Context()) })

	require.NoError(t, s.SendStepActionEvent(t.Context(), &contracts.StepActionEvent{TaskRunExternalId: "run-1", EventType: contracts.StepActionEventType_STEP_EVENT_TYPE_STARTED}))

	calls := h.dispatcher.StepCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, s.Registration().WorkerId.String(), calls[0].WorkerId, "an empty worker id is the session's")

	err = s.SendStepActionEvent(t.Context(), &contracts.StepActionEvent{WorkerId: uuid.NewString(), TaskRunExternalId: "run-2"})
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "another worker's id is refused")
}

func TestPutWorkflow(t *testing.T) {
	h := newTestHost(t, hostOpts{workflows: true})

	s, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, Name: "a"}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	t.Cleanup(func() { _ = s.Close(t.Context()) })

	wf := &v1contracts.CreateWorkflowVersionRequest{
		Name:          "wf",
		Tasks:         []*v1contracts.CreateTaskOpts{{ReadableId: "a", Action: "svc:a"}, {ReadableId: "b", Action: "svc:b"}, {ReadableId: "c", Action: "svc:a"}},
		OnFailureTask: &v1contracts.CreateTaskOpts{ReadableId: "fail", Action: "svc:fail"},
	}

	actions, err := s.PutWorkflow(t.Context(), wf)
	require.NoError(t, err)
	assert.Equal(t, []string{"svc:a", "svc:b", "svc:fail"}, actions, "the ids are the stored steps', deduplicated, including the on-failure task")
	assert.Equal(t, []*v1contracts.CreateWorkflowVersionRequest{wf}, h.workflows.Puts())
	assert.Empty(t, h.workers.ActionSet(s.Registration().WorkerId), "a put does not touch the action set")

	h.workflows.FailPut(errors.New("invalid workflow"))
	_, err = s.PutWorkflow(t.Context(), wf)
	assert.ErrorContains(t, err, "invalid workflow")

	// a host without an admin service cannot put workflows
	bare := newTestHost(t, hostOpts{})
	bs, err := bare.Open(t.Context(), operator.Identity{TenantId: bare.tenant.ID, Name: "a"}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	t.Cleanup(func() { _ = bs.Close(t.Context()) })

	_, err = bs.PutWorkflow(t.Context(), wf)
	assert.ErrorIs(t, err, operator.ErrNotSupported)
}

type tenantStoreFunc func() *sqlcv1.Tenant

func (f tenantStoreFunc) GetTenantByID(context.Context, uuid.UUID) (*sqlcv1.Tenant, error) {
	return f(), nil
}

type engineRecorder struct {
	*operatorsvctest.WorkflowStore
	v2 bool
}

func (r *engineRecorder) PutWorkflow(ctx context.Context, req *v1contracts.CreateWorkflowVersionRequest) (*v1contracts.CreateWorkflowVersionResponse, error) {
	r.v2 = routing.IsV2(ctx)

	return r.WorkflowStore.PutWorkflow(ctx, req)
}

func TestOpenSessionFollowsOptIn(t *testing.T) {
	tenant := &sqlcv1.Tenant{ID: uuid.New()}
	engine := &engineRecorder{WorkflowStore: operatorsvctest.NewWorkflowStore()}

	h := newTestHost(t, hostOpts{hostOpts: []hostinproc.Opt{
		hostinproc.WithTenantStore(tenantStoreFunc(func() *sqlcv1.Tenant { return tenant })),
		hostinproc.WithAdminService(engine),
		hostinproc.WithWorkflowStore(engine),
	}})

	s, err := h.Open(t.Context(), operator.Identity{TenantId: tenant.ID, Name: "a"}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	t.Cleanup(func() { _ = s.Close(t.Context()) })

	// a new row: the session still holds the one it opened with
	tenant = &sqlcv1.Tenant{ID: tenant.ID, V2OptedInAt: pgtype.Timestamptz{Valid: true}}

	_, err = s.PutWorkflow(t.Context(), &v1contracts.CreateWorkflowVersionRequest{Name: "wf", Tasks: []*v1contracts.CreateTaskOpts{{ReadableId: "a", Action: "svc:a"}}})
	require.NoError(t, err)
	assert.True(t, engine.v2)
}

// OpenDurable is the engine session's: the handshake names the session's worker and Recv only
// sees invocation traffic.
func TestOpenDurable(t *testing.T) {
	h := newTestHost(t, hostOpts{})

	s, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, Name: "a"}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	t.Cleanup(func() { _ = s.Close(t.Context()) })

	workerId := s.Registration().WorkerId
	taskId := uuid.New()

	go func() {
		require.Eventually(t, func() bool { return len(h.dispatcher.Durables()) > 0 }, eventually, time.Millisecond)

		inv := h.dispatcher.Durables()[0]
		req := <-inv.Requests
		assert.Equal(t, workerId.String(), req.GetRegisterWorker().GetWorkerId())

		inv.Responses <- &v1contracts.DurableTaskResponse{Message: &v1contracts.DurableTaskResponse_RegisterWorker{
			RegisterWorker: &v1contracts.DurableTaskResponseRegisterWorker{WorkerId: workerId.String()},
		}}
	}()

	ch, err := s.OpenDurable(t.Context(), taskId, 2)
	require.NoError(t, err)

	t.Cleanup(func() { _ = ch.Close() })

	inv := h.dispatcher.Durables()[0]
	assert.Equal(t, taskId, inv.ExternalId)

	require.NoError(t, ch.Send(t.Context(), &v1contracts.DurableTaskRequest{Message: &v1contracts.DurableTaskRequest_Memo{
		Memo: &v1contracts.DurableTaskMemoRequest{Key: []byte("k")},
	}}))

	sent := <-inv.Requests
	assert.Equal(t, taskId.String(), sent.GetMemo().GetDurableTaskExternalId())
	assert.Equal(t, int32(2), sent.GetMemo().GetInvocationCount())

	inv.Responses <- &v1contracts.DurableTaskResponse{Message: &v1contracts.DurableTaskResponse_MemoAck{
		MemoAck: &v1contracts.DurableTaskEventMemoAckResponse{Ref: &v1contracts.DurableEventLogEntryRef{NodeId: 1}},
	}}

	resp, err := ch.Recv(t.Context())
	require.NoError(t, err)
	assert.NotNil(t, resp.GetMemoAck())
}

// OpenRunStream is the engine session's channel-backed stream: sends reach the dispatcher's
// entry and the engine's responses come back; a closed session opens nothing.
func TestOpenRunStream(t *testing.T) {
	h := newTestHost(t, hostOpts{})

	s, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, Name: "a"}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	rs, err := s.OpenRunStream(t.Context(), operator.RunStreamDurableEvents, nil)
	require.NoError(t, err)

	t.Cleanup(func() { _ = rs.Close() })

	streams := h.dispatcher.RunStreams()
	require.Len(t, streams, 1)
	assert.Equal(t, operator.RunStreamDurableEvents, streams[0].Kind)

	require.NoError(t, rs.Send(t.Context(), &v1contracts.ListenForDurableEventRequest{TaskId: "t", SignalKey: "k"}))

	sent := <-streams[0].Requests
	assert.Equal(t, "k", sent.(*v1contracts.ListenForDurableEventRequest).SignalKey)

	streams[0].Responses <- &v1contracts.DurableEvent{TaskId: "t", SignalKey: "k", Data: []byte("1")}

	got, err := rs.Recv(t.Context())
	require.NoError(t, err)
	assert.Equal(t, []byte("1"), got.(*v1contracts.DurableEvent).Data)

	require.NoError(t, s.Close(t.Context()))

	_, err = s.OpenRunStream(t.Context(), operator.RunStreamDurableEvents, nil)
	assert.ErrorIs(t, err, operator.ErrSessionClosed)
}

// A topic subscription is served by the streams service, with the session's tenant on the
// context, and the engine's messages come back; the engine refusing it, as it does for a
// tenant without the durable streams entitlement, is what Recv reports once the stream ended.
// A host without a streams service refuses the kind as unimplemented.
func TestOpenRunStreamDurableStreams(t *testing.T) {
	streams := operatorsvctest.NewStreams()
	h := newTestHost(t, hostOpts{svcOpts: []operatorsvc.Opt{operatorsvc.WithStreamsBackend(streams)}})

	s, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, Name: "a"}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	_, err = s.OpenRunStream(t.Context(), operator.RunStreamDurableStreams, nil)
	require.Error(t, err, "a server stream needs its request")

	req := &v1contracts.SubscribeStreamRequest{Namespace: "ns", Topic: "orders"}
	rs, err := s.OpenRunStream(t.Context(), operator.RunStreamDurableStreams, req)
	require.NoError(t, err)

	t.Cleanup(func() { _ = rs.Close() })

	subscriptions := streams.Subscriptions()
	require.Len(t, subscriptions, 1)
	assert.Same(t, req, subscriptions[0].First)
	assert.Nil(t, subscriptions[0].Requests, "Subscribe is a server stream")
	require.NotNil(t, subscriptions[0].Tenant, "the session's tenant is on the context")
	assert.Equal(t, h.tenant.ID, subscriptions[0].Tenant.ID)
	assert.Empty(t, h.dispatcher.RunStreams(), "the dispatcher serves no topic subscription")

	assert.ErrorIs(t, rs.Send(t.Context(), req), operator.ErrNotSupported)

	subscriptions[0].Responses <- &v1contracts.StreamMessage{Cursor: "c1", Entries: []*v1contracts.StreamEntry{{Payload: []byte("1"), Cursor: "c1"}}}
	subscriptions[0].EndWith(connect.NewError(connect.CodePermissionDenied, errors.New("durable streams are not enabled for this tenant")))

	got, err := rs.Recv(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "c1", got.(*v1contracts.StreamMessage).Cursor)

	_, err = rs.Recv(t.Context())
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), "the engine's refusal keeps its code: %v", err)

	bare := newTestHost(t, hostOpts{})

	s, err = bare.Open(t.Context(), operator.Identity{TenantId: bare.tenant.ID, Name: "b"}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	_, err = s.OpenRunStream(t.Context(), operator.RunStreamDurableStreams, req)
	assert.Equal(t, connect.CodeUnimplemented, connect.CodeOf(err), "%v", err)
}

// The same handler the gRPC end-to-end suite hosts over OperatorService runs here unchanged:
// the dispatcher hands it actions directly and its reports land on the dispatcher.
func TestEchoThroughHost(t *testing.T) {
	h := newTestHost(t, hostOpts{})
	echo := &operatortest.Echo{}

	s, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, Name: "echo"}, operator.OpenOpts{
		Handler: echo,
		Actions: []string{"echo:run"},
	})
	require.NoError(t, err)
	require.NoError(t, echo.Start(t.Context(), s))

	require.Len(t, h.dispatcher.Handlers(), 1)
	handler := h.dispatcher.Handlers()[0]

	action := startAction(`{"input":{"message":"hello"}}`)
	require.NoError(t, handler.HandleAction(t.Context(), action))
	require.NoError(t, handler.HandleAction(t.Context(), &contracts.AssignedAction{ActionType: contracts.ActionType_CANCEL_STEP_RUN, TaskRunExternalId: action.TaskRunExternalId}))

	require.Eventually(t, func() bool { return len(h.dispatcher.StepCalls()) == 2 }, eventually, time.Millisecond)

	calls := h.dispatcher.StepCalls()
	assert.Equal(t, contracts.StepActionEventType_STEP_EVENT_TYPE_STARTED, calls[0].EventType)
	assert.Equal(t, contracts.StepActionEventType_STEP_EVENT_TYPE_COMPLETED, calls[1].EventType)
	assert.Equal(t, `{"message":"hello"}`, calls[1].EventPayload)
	assert.Equal(t, s.Registration().WorkerId.String(), calls[1].WorkerId)
	assert.Equal(t, action.TaskRunExternalId, calls[1].TaskRunExternalId)
	assert.Equal(t, 1, echo.Handled())

	// the host's teardown order: pause, the operator's drain, close
	require.NoError(t, s.Pause(t.Context()))
	echo.Drain(t.Context())
	require.NoError(t, s.Close(t.Context()))

	assert.Equal(t, []string{"activate", "pause", "deactivate"}, h.workers.Ops())
	assert.False(t, h.workers.IsActive(s.Registration().WorkerId))
}

// Session methods are safe to call concurrently: callers that add actions at once end with
// exactly the union of what they added, and the budget bookkeeping does not race.
func TestConcurrentDeltasThroughHost(t *testing.T) {
	h := newTestHost(t, hostOpts{})

	s, err := h.Open(t.Context(), operator.Identity{TenantId: h.tenant.ID, Name: "concurrent"}, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	t.Cleanup(func() { _ = s.Close(t.Context()) })

	const callers, perCaller = 12, 40

	var wg sync.WaitGroup
	start := make(chan struct{})
	want := make([]string, 0, callers*perCaller)

	for i := 0; i < callers; i++ {
		for j := 0; j < perCaller; j++ {
			want = append(want, fmt.Sprintf("svc:a%d-%d", i, j))
		}

		wg.Add(1)

		go func(i int) {
			defer wg.Done()
			<-start

			for j := 0; j < perCaller; j++ {
				if err := s.AddActions(t.Context(), []string{fmt.Sprintf("svc:a%d-%d", i, j)}); err != nil {
					t.Error(err)
					return
				}
			}
		}(i)
	}

	close(start)
	wg.Wait()

	assert.ElementsMatch(t, want, h.workers.ActionSet(s.Registration().WorkerId))
}

// A session superseded by a resume of its worker is closed on the default path (with the
// pause): the successor stays active and assignable.
func TestSupersededCloseLeavesSuccessorAssignable(t *testing.T) {
	h := newTestHost(t, hostOpts{})
	id := operator.Identity{TenantId: h.tenant.ID, Name: "fence"}

	first, err := h.Open(t.Context(), id, operator.OpenOpts{Handler: nopHandler{}})
	require.NoError(t, err)

	worker := first.Registration().WorkerId

	second, err := h.Open(t.Context(), id, operator.OpenOpts{Handler: nopHandler{}, ResumeWorkerId: &worker})
	require.NoError(t, err)
	require.True(t, second.Registration().Resumed)

	t.Cleanup(func() { _ = second.Close(t.Context()) })

	require.NoError(t, first.Close(t.Context()))

	assert.True(t, h.workers.IsActive(worker), "the successor owns the worker's active flag")
	assert.False(t, h.workers.IsPaused(worker), "the superseded close must not pause the successor's worker")
}
