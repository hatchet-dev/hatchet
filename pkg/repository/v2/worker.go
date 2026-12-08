package v2

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

type CreateWorkerOpts struct {
	Name      string
	ProcessID uuid.UUID
	Actions   []string
	Slots     map[string]int32
}

type Worker struct {
	ID               uuid.UUID
	Namespace        string
	Name             string
	ProcessID        *uuid.UUID
	DurableProcessID *uuid.UUID
}

func (r *viewController) RegisterWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts CreateWorkerOpts) (uuid.UUID, error) {
	id := uuid.New()

	tx, err := r.pool.Begin(ctx)

	if err != nil {
		return uuid.Nil, err
	}

	defer tx.Rollback(ctx) // nolint:errcheck

	maxRuns := opts.Slots[SlotTypeDefault]

	err = r.queries.InsertWorker(ctx, tx, sqlcv2.InsertWorkerParams{
		ID:        id,
		TenantID:  tenantID,
		Namespace: namespace,
		Name:      opts.Name,
		ProcessID: opts.ProcessID,
		MaxRuns:   maxRuns,
	})

	if err != nil {
		return uuid.Nil, fmt.Errorf("could not insert worker: %w", err)
	}

	p := NewPipeline()

	actions := make([]sqlcv2.InsertWorkerActionParams, len(opts.Actions))

	for i, a := range opts.Actions {
		actions[i] = sqlcv2.InsertWorkerActionParams{TenantID: tenantID, Namespace: namespace, WorkerID: id, ActionID: a}
	}

	if len(actions) > 0 {
		r.queries.InsertWorkerAction(ctx, p.DB(), actions)
	}

	slots := make([]sqlcv2.UpsertWorkerSlotConfigParams, 0, len(opts.Slots))

	for slotType, units := range opts.Slots {
		slots = append(slots, sqlcv2.UpsertWorkerSlotConfigParams{TenantID: tenantID, Namespace: namespace, WorkerID: id, SlotType: slotType, MaxUnits: units})
	}

	if len(slots) > 0 {
		r.queries.UpsertWorkerSlotConfig(ctx, p.DB(), slots)
	}

	if err := p.Run(ctx, tx); err != nil {
		return uuid.Nil, fmt.Errorf("could not insert worker actions and slots: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return uuid.Nil, err
	}

	return id, nil
}

func (r *viewController) GetWorker(ctx context.Context, tenantID, workerID uuid.UUID) (*Worker, error) {
	row, err := r.queries.GetWorker(ctx, r.pool, sqlcv2.GetWorkerParams{ID: workerID, TenantID: tenantID})

	if err != nil {
		return nil, err
	}

	return &Worker{ID: row.ID, Namespace: row.Namespace, Name: row.Name, ProcessID: row.ProcessID, DurableProcessID: row.DurableProcessID}, nil
}

func (r *viewController) Heartbeat(ctx context.Context, workerID uuid.UUID) error {
	return r.queries.HeartbeatWorker(ctx, r.pool, workerID)
}

func (r *viewController) workerUp(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, namespace string, workerID uuid.UUID) (*Publications, error) {
	worker, err := r.queries.GetWorker(ctx, tx, sqlcv2.GetWorkerParams{ID: workerID, TenantID: tenantID})

	if err != nil {
		return nil, err
	}

	if worker.ProcessID == nil || !worker.IsActive {
		// the durable stream came up before the action stream: nothing to schedule on yet
		return nil, nil
	}

	actions, err := r.queries.ListWorkerActions(ctx, tx, sqlcv2.ListWorkerActionsParams{TenantID: tenantID, Namespace: namespace, WorkerIds: []uuid.UUID{workerID}})

	if err != nil {
		return nil, err
	}

	slots, err := r.queries.ListWorkerSlotConfigs(ctx, tx, sqlcv2.ListWorkerSlotConfigsParams{TenantID: tenantID, Namespace: namespace, WorkerIds: []uuid.UUID{workerID}})

	if err != nil {
		return nil, err
	}

	msg := &SchedulerMessage{
		Kind:             SchedulerMessageWorkerUp,
		WorkerID:         workerID,
		ProcessID:        *worker.ProcessID,
		DurableProcessID: worker.DurableProcessID,
		Slots:            make(map[string]int32, len(slots)),
	}

	for _, a := range actions {
		msg.Actions = append(msg.Actions, a.ActionID)
	}

	for _, s := range slots {
		msg.Slots[s.SlotType] = s.MaxUnits
	}

	return r.send(ctx, tx, tenantID, namespace, msg)
}

// send inserts a scheduler message inside tx and returns its wake-up, to be published once tx has
// committed.
func (r *viewController) send(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, namespace string, msg *SchedulerMessage) (*Publications, error) {
	p := NewPipeline()
	pubs := r.outbox.NewPublications()

	if err := pubs.Add(ctx, p, SchedulerTopic(tenantID, namespace), msg); err != nil {
		return nil, err
	}

	if err := p.Send(ctx, tx); err != nil {
		return nil, err
	}

	readErr := pubs.Read()

	if err := p.Close(); err != nil {
		return nil, err
	}

	return pubs, readErr
}

// inTx runs f in a transaction and publishes the wake-ups it returns once that has committed.
func (r *viewController) inTx(ctx context.Context, f func(tx pgx.Tx) (*Publications, error)) error {
	tx, err := r.pool.Begin(ctx)

	if err != nil {
		return err
	}

	defer tx.Rollback(ctx) // nolint:errcheck

	pubs, err := f(tx)

	if err != nil {
		return err
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}

	if pubs != nil {
		pubs.Publish(ctx)
	}

	return nil
}

func (r *viewController) ListenerConnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID) error {
	return r.inTx(ctx, func(tx pgx.Tx) (*Publications, error) {
		if err := r.queries.SetWorkerListener(ctx, tx, sqlcv2.SetWorkerListenerParams{ProcessID: processID, ID: workerID}); err != nil {
			return nil, err
		}

		return r.workerUp(ctx, tx, tenantID, namespace, workerID)
	})
}

func (r *viewController) DurableListenerConnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID) error {
	return r.inTx(ctx, func(tx pgx.Tx) (*Publications, error) {
		if err := r.queries.SetWorkerDurableListener(ctx, tx, sqlcv2.SetWorkerDurableListenerParams{DurableProcessID: processID, ID: workerID}); err != nil {
			return nil, err
		}

		return r.workerUp(ctx, tx, tenantID, namespace, workerID)
	})
}

func (r *viewController) ListenerDisconnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID) error {
	return r.inTx(ctx, func(tx pgx.Tx) (*Publications, error) {
		if err := r.queries.SetWorkerInactive(ctx, tx, sqlcv2.SetWorkerInactiveParams{ID: workerID, ProcessID: processID}); err != nil {
			return nil, err
		}

		return r.send(ctx, tx, tenantID, namespace, &SchedulerMessage{Kind: SchedulerMessageWorkerDown, WorkerID: workerID, ProcessID: processID})
	})
}
