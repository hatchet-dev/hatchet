// Package enginev2 hosts operators in process on the v2 engine: it is what the operator session
// logic (internal/services/operatorsvc), the in-process host and the claimer read and write, over
// the v2 repository and the v2 dispatcher. The operators themselves are the v1 engine's: a DAG run
// is a durable task the DAG operator holds the action of.
package enginev2

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/proto"

	"github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	dispatcherv2 "github.com/hatchet-dev/hatchet/internal/services/dispatcher/v2"
	"github.com/hatchet-dev/hatchet/internal/services/operatorsvc"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/internal/services/shared/rpcstream"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

var errUnsupported = errors.New("not supported by the v2 engine's in-process operators")

// Backend is the v2 engine under in-process operators.
type Backend struct {
	repo repov2.Repository
	d    *dispatcherv2.Dispatcher

	// workers are the namespaces of the operator workers registered here: the v1-shaped calls
	// name a worker by tenant and id alone
	workers sync.Map // uuid.UUID -> workerOf
}

type workerOf struct {
	tenantID  uuid.UUID
	namespace string
}

func New(repo repov2.Repository, d *dispatcherv2.Dispatcher) *Backend {
	return &Backend{repo: repo, d: d}
}

func (b *Backend) workerOf(ctx context.Context, tenantID, workerID uuid.UUID) (workerOf, error) {
	if w, ok := b.workers.Load(workerID); ok {
		return w.(workerOf), nil
	}

	worker, err := b.repo.Views().GetWorker(ctx, tenantID, workerID)

	if err != nil {
		return workerOf{}, err
	}

	w := workerOf{tenantID: tenantID, namespace: worker.Namespace}
	b.workers.Store(workerID, w)

	return w, nil
}

// v1Operator adapts a v2 operator row to the v1 struct the shared operatorsvc reads. v2 has one
// column where v1 has two: an INTERNAL row is v1's DAG operator leased by the DISPATCHER (every
// engine process hosts it), an EXTERNAL row v1's GRPC operator that leases itSELF. A v2 row carries
// no config and no worker id.
func v1Operator(op *sqlcv2.V2Operator) *sqlcv1.V1Operator {
	kind, leasing := sqlcv1.V1OperatorKindGRPC, sqlcv1.V1OperatorLeasingManagerSELF

	if op.Kind == sqlcv2.V2OperatorKindINTERNAL {
		kind, leasing = sqlcv1.V1OperatorKindDAG, sqlcv1.V1OperatorLeasingManagerDISPATCHER
	}

	return &sqlcv1.V1Operator{
		ID:             op.ID,
		TenantID:       op.TenantID,
		Name:           op.Name,
		Kind:           kind,
		LeasingManager: leasing,
		Config:         []byte("{}"),
		CreatedAt:      op.CreatedAt,
		UpdatedAt:      op.UpdatedAt,
	}
}

// ClaimOperators is every DAG operator row: each process hosts each one, with a worker of its
// own, as the v1 engine has every dispatcher host each one. No v2 table is read while no tenant is
// on v2.
func (b *Backend) ClaimOperators(ctx context.Context, _ uuid.UUID, _ repository.ClaimOperatorsOpts) ([]*sqlcv1.ClaimOperatorsRow, error) {
	if !b.repo.Tenants().Any() {
		return nil, nil
	}

	ops, err := b.repo.Operators().ListDAGOperators(ctx)

	if err != nil {
		return nil, err
	}

	rows := make([]*sqlcv1.ClaimOperatorsRow, len(ops))

	for i, op := range ops {
		rows[i] = &sqlcv1.ClaimOperatorsRow{V1Operator: *v1Operator(op), Held: true}
	}

	return rows, nil
}

// operatorsvc.OperatorStore

func (b *Backend) GetOperatorById(ctx context.Context, operatorId uuid.UUID) (*sqlcv1.V1Operator, error) {
	op, err := b.repo.Operators().GetOperator(ctx, operatorId)

	if err != nil {
		return nil, err
	}

	return v1Operator(op), nil
}

// UpsertOperator registers a contract operator by name, which the v2 engine does not host.
func (b *Backend) UpsertOperator(context.Context, uuid.UUID, repository.UpsertOperatorOpts) (*sqlcv1.V1Operator, error) {
	return nil, errUnsupported
}

// operatorsvc.WorkerStore

func (b *Backend) CreateNewWorker(ctx context.Context, tenantId uuid.UUID, opts *repository.CreateWorkerOpts) (*sqlcv1.Worker, error) {
	if opts.OperatorId == nil {
		return nil, fmt.Errorf("an in-process worker belongs to an operator: %w", errUnsupported)
	}

	op, err := b.repo.Operators().GetOperator(ctx, *opts.OperatorId)

	if err != nil {
		return nil, err
	}

	id, err := b.repo.Views().RegisterWorker(ctx, tenantId, op.Namespace, repov2.CreateWorkerOpts{
		Name:             opts.Name,
		ProcessID:        b.d.ProcessID(),
		Slots:            opts.SlotConfig,
		OperatorID:       opts.OperatorId,
		ExemptFromLimits: opts.IsExemptFromLimits,
	})

	if err != nil {
		return nil, err
	}

	b.workers.Store(id, workerOf{tenantID: tenantId, namespace: op.Namespace})

	return &sqlcv1.Worker{ID: id, TenantId: tenantId, Name: opts.Name}, nil
}

func (b *Backend) GetWorkerForEngine(ctx context.Context, tenantId uuid.UUID, workerId uuid.UUID) (*sqlcv1.GetWorkerForEngineRow, error) {
	worker, err := b.repo.Views().GetWorker(ctx, tenantId, workerId)

	if err != nil {
		return nil, err
	}

	b.workers.Store(workerId, workerOf{tenantID: tenantId, namespace: worker.Namespace})

	// a v2 worker's actions are on its events, so it never waits on a digest of them
	return &sqlcv1.GetWorkerForEngineRow{ID: worker.ID, TenantId: tenantId, DispatcherId: worker.ProcessID, OperatorId: worker.OperatorID, ActionHash: []byte{}}, nil
}

// UpdateWorker lifts or sets a pause. A worker is pinned to the process that registered it, which
// is the only one that opens its sessions.
func (b *Backend) UpdateWorker(ctx context.Context, tenantId uuid.UUID, workerId uuid.UUID, opts *repository.UpdateWorkerOpts) (*sqlcv1.Worker, error) {
	if opts.DispatcherId != nil && *opts.DispatcherId != b.d.ProcessID() {
		return nil, fmt.Errorf("worker %s is hosted by another process: %w", workerId, errUnsupported)
	}

	if opts.IsPaused != nil {
		if err := b.pause(ctx, tenantId, workerId, *opts.IsPaused); err != nil {
			return nil, err
		}
	}

	return &sqlcv1.Worker{ID: workerId, TenantId: tenantId}, nil
}

// ActivateWorkerListener brings the worker up on this process, where its actions and its durable
// invocations are both served.
func (b *Backend) ActivateWorkerListener(ctx context.Context, tenantId uuid.UUID, workerId uuid.UUID, _ uuid.UUID) (*sqlcv1.Worker, error) {
	w, err := b.workerOf(ctx, tenantId, workerId)

	if err != nil {
		return nil, err
	}

	if err := b.repo.Views().DurableListenerConnected(ctx, tenantId, w.namespace, workerId, b.d.ProcessID()); err != nil {
		return nil, err
	}

	if err := b.repo.Views().ListenerConnected(ctx, tenantId, w.namespace, workerId, b.d.ProcessID()); err != nil {
		return nil, err
	}

	return &sqlcv1.Worker{ID: workerId, TenantId: tenantId}, nil
}

// DeactivateWorkerListener takes the worker down. The fence is the process: a worker is only ever
// opened by the process that registered it.
func (b *Backend) DeactivateWorkerListener(ctx context.Context, tenantId uuid.UUID, workerId uuid.UUID, _ uuid.UUID) (*sqlcv1.Worker, error) {
	w, err := b.workerOf(ctx, tenantId, workerId)

	if err != nil {
		return nil, err
	}

	if err := b.repo.Views().ListenerDisconnected(ctx, tenantId, w.namespace, workerId, b.d.ProcessID(), repov2.WorkerDownUnsubscribed); err != nil {
		return nil, err
	}

	b.workers.Delete(workerId)

	return &sqlcv1.Worker{ID: workerId, TenantId: tenantId}, nil
}

func (b *Backend) UpdateWorkerHeartbeat(ctx context.Context, tenantId uuid.UUID, workerId uuid.UUID, _ time.Time) error {
	w, err := b.workerOf(ctx, tenantId, workerId)

	if err != nil {
		return err
	}

	return b.repo.Views().Heartbeat(ctx, tenantId, w.namespace, workerId)
}

// UpdateWorkerHeartbeats heartbeats the host's workers, each on its own topic.
func (b *Backend) UpdateWorkerHeartbeats(ctx context.Context, workerIds []uuid.UUID, at time.Time) error {
	var errs []error

	for _, id := range workerIds {
		w, ok := b.workers.Load(id)

		if !ok {
			continue
		}

		if err := b.UpdateWorkerHeartbeat(ctx, w.(workerOf).tenantID, id, at); err != nil {
			errs = append(errs, err)
		}
	}

	return errors.Join(errs...)
}

func (b *Backend) UpsertWorkerLabels(ctx context.Context, tenantId uuid.UUID, workerId uuid.UUID, opts []repository.UpsertWorkerLabelOpts) ([]*sqlcv1.WorkerLabel, error) {
	w, err := b.workerOf(ctx, tenantId, workerId)

	if err != nil {
		return nil, err
	}

	labels := make([]repov2.WorkerLabel, len(opts))

	for i, o := range opts {
		labels[i] = repov2.WorkerLabel{Key: o.Key, StrValue: o.StrValue, IntValue: o.IntValue}
	}

	return nil, b.repo.Views().UpsertWorkerLabels(ctx, tenantId, w.namespace, workerId, labels)
}

func (b *Backend) PauseWorkerForListener(ctx context.Context, tenantId uuid.UUID, workerId uuid.UUID, _ uuid.UUID, paused bool) error {
	return b.pause(ctx, tenantId, workerId, paused)
}

func (b *Backend) pause(ctx context.Context, tenantId, workerId uuid.UUID, paused bool) error {
	w, err := b.workerOf(ctx, tenantId, workerId)

	if err != nil {
		return err
	}

	return b.repo.Views().PauseWorker(ctx, tenantId, w.namespace, workerId, paused)
}

func (b *Backend) ApplyWorkerActionsDelta(ctx context.Context, tenantId uuid.UUID, workerId uuid.UUID, add, remove []string, maxOperatorLinks int64) (int, int, error) {
	w, err := b.workerOf(ctx, tenantId, workerId)

	if err != nil {
		return 0, 0, err
	}

	added, removed, err := b.repo.Views().PutWorkerActions(ctx, tenantId, w.namespace, workerId, add, remove, maxOperatorLinks)

	if budget, ok := repov2.IsActionBudgetError(err); ok {
		return 0, 0, &repository.ActionBudgetError{Linked: budget.Linked, Limit: budget.Limit}
	}

	return added, removed, err
}

// RefreshWorkerActionHash has nothing to do: a v2 worker's actions are on its events.
func (b *Backend) RefreshWorkerActionHash(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}

func (b *Backend) CountOperatorWorkerActions(ctx context.Context, tenantId uuid.UUID, operatorId uuid.UUID) (int64, error) {
	return b.repo.Operators().CountOperatorActions(ctx, tenantId, operatorId)
}

func (b *Backend) ReleaseDeadOperatorWorkers(ctx context.Context, tenantId, operatorId, keepWorkerId uuid.UUID) (int64, error) {
	return b.repo.Operators().ReleaseDeadOperatorWorkers(ctx, tenantId, operatorId, keepWorkerId)
}

// operatorsvc.DispatcherBackend

// AddOperatorStreamSession serves an operator over its own stream, which the v2 engine does not
// host: the session hangs up at once.
func (b *Backend) AddOperatorStreamSession(context.Context, uuid.UUID, uuid.UUID, *rpcstream.Sender[v1contracts.OperatorListenResponse]) operatorsvc.StreamSession {
	return unsupportedStream{}
}

func (b *Backend) AddOperatorSession(workerId uuid.UUID, _ uuid.UUID, handler operatorsvc.ActionHandler) operatorsvc.HandlerSession {
	w, _ := b.workers.Load(workerId)
	of, _ := w.(workerOf)

	return b.d.AddOperatorSession(of.tenantID, of.namespace, workerId, handler)
}

// NotifyNewWorker has nothing to do: the scheduler hears of a worker's changes from its events.
func (b *Backend) NotifyNewWorker(context.Context, *sqlcv1.Tenant, uuid.UUID) {}

func (b *Backend) SendStepActionEvent(ctx context.Context, req *contracts.StepActionEvent) (*contracts.ActionEventResponse, error) {
	tenant, err := tenantOf(ctx)

	if err != nil {
		return nil, err
	}

	return b.d.SendStepActionEvent(ctx, tenant.ID, req)
}

func (b *Backend) RegisterDurableTask(ctx context.Context, externalId uuid.UUID) (chan<- *v1contracts.DurableTaskRequest, <-chan *v1contracts.DurableTaskResponse, error) {
	tenant, err := tenantOf(ctx)

	if err != nil {
		return nil, nil, err
	}

	reqs, resps := b.d.RegisterDurableTask(ctx, tenant.ID, externalId)

	return reqs, resps, nil
}

func (b *Backend) RegisterRunStream(context.Context, operator.RunStreamKind, proto.Message) (*rpcstream.ChannelStream, error) {
	return nil, errUnsupported
}

// tenantOf is the tenant operatorsvc.WithTenant put on the context.
func tenantOf(ctx context.Context) (*sqlcv1.Tenant, error) {
	tenant, ok := ctx.Value("tenant").(*sqlcv1.Tenant) // nolint:staticcheck // the key operatorsvc.WithTenant sets

	if !ok || tenant == nil {
		return nil, errors.New("no tenant on the context")
	}

	return tenant, nil
}

type unsupportedStream struct{}

func (unsupportedStream) Fin() <-chan bool {
	fin := make(chan bool, 1)
	fin <- true

	return fin
}

func (unsupportedStream) Send(context.Context, *v1contracts.OperatorListenResponse) error {
	return errUnsupported
}

func (unsupportedStream) SetPaused(bool) {}
func (unsupportedStream) Release()       {}
