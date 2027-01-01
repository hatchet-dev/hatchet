package task

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/services/controllers/olap/signal"
	tasktypes "github.com/hatchet-dev/hatchet/internal/services/shared/tasktypes/v1"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// errNilDispatcherQueue is the Postgres MQ failure from inserting into a queue
// that nothing consumes, so the queue row has already been deleted.
var errNilDispatcherQueue = fmt.Errorf(`ERROR: insert or update on table "MessageQueueItem" violates foreign key constraint "MessageQueueItem_queueId_fkey" (SQLSTATE 23503)`)

type recordedSend struct {
	queue string
	msg   *msgqueue.Message
}

// cancelMQ records every send. Sends to the all-zero dispatcher queue fail the
// way the Postgres message queue does after that queue is auto-deleted.
type cancelMQ struct {
	mu    sync.Mutex
	sends []recordedSend
}

func (m *cancelMQ) SendMessage(_ context.Context, q msgqueue.Queue, msg *msgqueue.Message) error {
	name := q.Name()

	m.mu.Lock()
	m.sends = append(m.sends, recordedSend{queue: name, msg: msg})
	m.mu.Unlock()

	if name == msgqueue.QueueTypeFromDispatcherID(uuid.Nil).Name() {
		return errNilDispatcherQueue
	}

	return nil
}

func (m *cancelMQ) snapshot() []recordedSend {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]recordedSend, len(m.sends))
	copy(out, m.sends)

	return out
}

func (m *cancelMQ) Clone() (func() error, msgqueue.MessageQueue, error) { return nil, nil, nil }
func (m *cancelMQ) SetQOS(_ int)                                        {}
func (m *cancelMQ) Subscribe(_ msgqueue.Queue, _, _ msgqueue.MsgHandler) (func() error, error) {
	return nil, nil
}
func (m *cancelMQ) IsReady() bool { return true }

type cancelTaskRepo struct {
	v1.TaskRepository
	res *v1.FinalizedTaskResponse
}

func (r *cancelTaskRepo) CancelTasks(context.Context, uuid.UUID, []v1.TaskIdInsertedAtRetryCount) (*v1.FinalizedTaskResponse, error) {
	return r.res, nil
}

type cancelWorkerRepo struct {
	v1.WorkerRepository
	ids map[uuid.UUID]uuid.UUID
}

func (r *cancelWorkerRepo) GetDispatcherIdsForWorkers(context.Context, uuid.UUID, []uuid.UUID) (map[uuid.UUID]uuid.UUID, map[uuid.UUID]struct{}, error) {
	return r.ids, map[uuid.UUID]struct{}{}, nil
}

type cancelTenantRepo struct {
	v1.TenantRepository
	tenant *sqlcv1.Tenant
}

func (r *cancelTenantRepo) GetTenantByID(context.Context, uuid.UUID) (*sqlcv1.Tenant, error) {
	return r.tenant, nil
}

type cancelWebhookRepo struct {
	v1.OutboundWebhookRepository
}

func (r *cancelWebhookRepo) TenantHasOutboundWebhooks(context.Context, uuid.UUID) (bool, error) {
	return false, nil
}

type cancelRepo struct {
	v1.Repository
	tasks    *cancelTaskRepo
	workers  *cancelWorkerRepo
	tenant   *cancelTenantRepo
	webhooks *cancelWebhookRepo
}

func (r *cancelRepo) Tasks() v1.TaskRepository                       { return r.tasks }
func (r *cancelRepo) Workers() v1.WorkerRepository                   { return r.workers }
func (r *cancelRepo) Tenant() v1.TenantRepository                    { return r.tenant }
func (r *cancelRepo) OutboundWebhooks() v1.OutboundWebhookRepository { return r.webhooks }

func newCancelController(mq msgqueue.MessageQueue, repo v1.Repository, pubsub msgqueue.PubSub, signaler *signal.OLAPSignaler) *TasksControllerImpl {
	l := zerolog.Nop()
	pubBuffer := msgqueue.NewMQPubBuffer(mq)

	return &TasksControllerImpl{
		l:         &l,
		mq:        mq,
		pubsub:    pubsub,
		pubBuffer: pubBuffer,
		repov1:    repo,
		signaler:  signaler,
	}
}

func TestSendTaskCancellationsToDispatcherSkipsTasksWithNoDispatcher(t *testing.T) {
	tenantId := uuid.New()
	dispatcherId := uuid.New()
	assignedWorker := uuid.New()
	goneWorker := uuid.New()
	nilQueue := msgqueue.QueueTypeFromDispatcherID(uuid.Nil).Name()

	mq := &cancelMQ{}
	c := newCancelController(mq, &cancelRepo{
		workers: &cancelWorkerRepo{ids: map[uuid.UUID]uuid.UUID{
			assignedWorker: dispatcherId,
		}},
	}, nil, nil)
	t.Cleanup(c.pubBuffer.Stop)

	err := c.sendTaskCancellationsToDispatcher(context.Background(), tenantId, []tasktypes.SignalTaskCancelledPayload{
		{TaskId: 1, WorkerId: uuid.Nil},
		{TaskId: 2, WorkerId: goneWorker},
		{TaskId: 3, WorkerId: assignedWorker, RetryCount: 1},
	})

	require.NoError(t, err)

	for _, send := range mq.snapshot() {
		assert.NotEqual(t, nilQueue, send.queue)
	}

	var assigned []recordedSend

	for _, send := range mq.snapshot() {
		if send.queue == msgqueue.QueueTypeFromDispatcherID(dispatcherId).Name() {
			assigned = append(assigned, send)
		}
	}

	require.Len(t, assigned, 1)

	payloads := msgqueue.JSONConvert[tasktypes.SignalTaskCancelledPayload](assigned[0].msg.Payloads)
	require.Len(t, payloads, 1)
	assert.Equal(t, int64(3), payloads[0].TaskId)
	assert.Equal(t, assignedWorker, payloads[0].WorkerId)
}

func TestSendTaskCancellationsToDispatcherNoTasksToSignal(t *testing.T) {
	mq := &cancelMQ{}
	c := newCancelController(mq, &cancelRepo{
		workers: &cancelWorkerRepo{ids: map[uuid.UUID]uuid.UUID{}},
	}, nil, nil)
	t.Cleanup(c.pubBuffer.Stop)

	err := c.sendTaskCancellationsToDispatcher(context.Background(), uuid.New(), []tasktypes.SignalTaskCancelledPayload{
		{TaskId: 1, WorkerId: uuid.Nil},
		{TaskId: 2, WorkerId: uuid.New()},
	})

	require.NoError(t, err)
	assert.Empty(t, mq.snapshot())
}

func TestHandleTaskCancelledUnassignedTaskStillSendsInternalEvents(t *testing.T) {
	tenantId := uuid.New()
	taskExternalId := uuid.New()
	nilQueue := msgqueue.QueueTypeFromDispatcherID(uuid.Nil).Name()

	mq := &cancelMQ{}
	pubsub := &recordingPubSub{}
	repo := &cancelRepo{
		tasks: &cancelTaskRepo{res: &v1.FinalizedTaskResponse{
			ReleasedTasks: []*sqlcv1.ReleaseTasksRow{{
				ID:             42,
				ExternalID:     taskExternalId,
				WorkerID:       uuid.Nil,
				RetryCount:     0,
				IsCurrentRetry: true,
				WorkflowRunID:  uuid.New(),
			}},
			InternalEvents: []v1.InternalTaskEvent{{
				TenantID:       tenantId,
				TaskID:         42,
				TaskExternalID: taskExternalId,
				EventType:      sqlcv1.V1TaskEventTypeCANCELLED,
				EventKey:       "cancelled",
			}},
		}},
		workers:  &cancelWorkerRepo{ids: map[uuid.UUID]uuid.UUID{}},
		tenant:   &cancelTenantRepo{tenant: &sqlcv1.Tenant{ID: tenantId}},
		webhooks: &cancelWebhookRepo{},
	}

	l := zerolog.Nop()
	pubBuffer := msgqueue.NewMQPubBuffer(mq)
	t.Cleanup(pubBuffer.Stop)

	c := &TasksControllerImpl{
		l:         &l,
		mq:        mq,
		pubsub:    pubsub,
		pubBuffer: pubBuffer,
		repov1:    repo,
		signaler:  signal.NewOLAPSignaler(mq, pubsub, repo, &l, pubBuffer, nil),
	}

	raw, err := json.Marshal(tasktypes.CancelledTaskPayload{
		TaskId:       42,
		ExternalId:   taskExternalId,
		RetryCount:   0,
		EventType:    enums.V1EventTypeOlapCANCELLED,
		EventMessage: "Cancelled due to concurrency strategy",
		ShouldNotify: true,
	})
	require.NoError(t, err)

	err = c.handleTaskCancelled(context.Background(), tenantId, [][]byte{raw})
	require.NoError(t, err)

	var internalEvents int

	for _, send := range mq.snapshot() {
		assert.NotEqual(t, nilQueue, send.queue, "cancelled task with no worker must not target the nil dispatcher queue")

		if send.queue == msgqueue.TASK_PROCESSING_QUEUE.Name() && send.msg.ID == msgqueue.MsgIDInternalEvent {
			internalEvents++
		}
	}

	assert.Equal(t, 1, internalEvents)
}
