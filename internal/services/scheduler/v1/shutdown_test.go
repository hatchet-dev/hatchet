package scheduler

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/msgqueue"
	"github.com/hatchet-dev/hatchet/internal/services/partition"
	repov1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/scheduling"
	v1 "github.com/hatchet-dev/hatchet/pkg/scheduling/v1"
)

// stoppablePool runs onRemoveTenants when its tenants are removed, standing for what the
// queuers of a real pool commit until they are stopped.
type stoppablePool struct {
	scheduling.Pool

	results         chan *v1.QueueResults
	onRemoveTenants func()
}

func (p *stoppablePool) GetResultsCh() chan *v1.QueueResults                  { return p.results }
func (p *stoppablePool) GetConcurrencyResultsCh() chan *v1.ConcurrencyResults { return nil }
func (p *stoppablePool) GetRateLimitPausesEndedCh() chan uuid.UUID            { return nil }
func (p *stoppablePool) SetTenants([]*sqlcv1.Tenant)                          { p.onRemoveTenants() }

// heldQueue holds every task-assigned send until release is closed, then refuses it if its
// context was cancelled and counts it otherwise.
type heldQueue struct {
	msgqueue.MessageQueue
	msgqueue.PubSub

	entered chan struct{}
	release chan struct{}
	sent    chan struct{}
}

func (q *heldQueue) IsReady() bool { return true }

func (q *heldQueue) Subscribe(msgqueue.Queue, msgqueue.MsgHandler, msgqueue.MsgHandler) (func() error, error) {
	return func() error { return nil }, nil
}

func (q *heldQueue) Sub(msgqueue.Topic, msgqueue.MsgHandler) (func() error, error) {
	return func() error { return nil }, nil
}

func (q *heldQueue) SendMessage(ctx context.Context, _ msgqueue.Queue, msg *msgqueue.Message) error {
	if msg.ID != msgqueue.MsgIDTaskAssignedBulk {
		return nil
	}

	q.entered <- struct{}{}
	<-q.release

	if err := ctx.Err(); err != nil {
		return err
	}

	q.sent <- struct{}{}

	return nil
}

// noTenants fails the tenant listing, so the scheduler's own reconciliation never reaches
// the pool.
type noTenants struct {
	repov1.Repository
	repov1.TenantRepository
}

func (r noTenants) Tenant() repov1.TenantRepository { return r }

func (noTenants) ListTenantsBySchedulerPartition(context.Context, string) ([]*sqlcv1.Tenant, error) {
	return nil, errors.New("no tenants")
}

// Two committed assignments are at risk when the scheduler stops: one whose publish is in
// flight, and one that a queuer commits after the stop was requested. Both must be sent
// before the stop returns.
func TestStopPublishesCommittedAssignments(t *testing.T) {
	workerId := uuid.New()

	assigned := func(taskId int64) *v1.QueueResults {
		return &v1.QueueResults{
			Assigned: []*repov1.AssignedItem{{WorkerId: workerId, QueueItem: &sqlcv1.V1QueueItem{TaskID: taskId}}},
		}
	}

	mq := &heldQueue{entered: make(chan struct{}, 2), release: make(chan struct{}), sent: make(chan struct{}, 2)}
	pool := &stoppablePool{results: make(chan *v1.QueueResults, 2)}

	pool.onRemoveTenants = func() {
		pool.results <- assigned(2)
		close(mq.release)
	}

	cron, err := gocron.NewScheduler()
	require.NoError(t, err)

	l := zerolog.Nop()
	lookup := &recordingDispatcherIdLookup{dispatchers: map[uuid.UUID]uuid.UUID{workerId: uuid.New()}}

	s := &Scheduler{
		l:             &l,
		mq:            mq,
		pubsub:        mq,
		pubBuffer:     msgqueue.NewMQPubBuffer(mq),
		pool:          pool,
		p:             &partition.Partition{},
		s:             cron,
		repov1:        noTenants{},
		dispatcherIds: newDispatcherIdCache(lookup.lookup),
	}

	stop, err := s.Start()
	require.NoError(t, err)

	pool.results <- assigned(1)

	select {
	case <-mq.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the first assignment was never published")
	}

	require.NoError(t, stop())
	require.Len(t, mq.sent, 2)
}
