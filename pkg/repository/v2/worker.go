package v2

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

type CreateWorkerOpts struct {
	Name      string
	ProcessID uuid.UUID
	Actions   []string
	Slots     map[string]int32
	Labels    []WorkerLabel
	SDK       *WorkerSDK
}

// WorkerLabel is one v2_worker_label row: exactly one of the values is set.
type WorkerLabel struct {
	Key      string  `json:"key"`
	StrValue *string `json:"str_value,omitempty"`
	IntValue *int32  `json:"int_value,omitempty"`
}

// WorkerSDK is what the worker's SDK says about itself at registration.
type WorkerSDK struct {
	Language        string `json:"language,omitempty"`
	LanguageVersion string `json:"language_version,omitempty"`
	Version         string `json:"version,omitempty"`
	OS              string `json:"os,omitempty"`
}

type Worker struct {
	ID               uuid.UUID
	Namespace        string
	Name             string
	ProcessID        *uuid.UUID
	DurableProcessID *uuid.UUID
}

func (r *viewController) RegisterWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts CreateWorkerOpts) (id uuid.UUID, err error) {
	err = r.retryOnSealedChunk(ctx, func() error {
		id, err = r.registerWorker(ctx, tenantID, namespace, opts)
		return err
	})

	return id, err
}

func (r *viewController) registerWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts CreateWorkerOpts) (uuid.UUID, error) {
	// the topic id: the chunk tables take UUIDv7 topics
	id, err := uuid.NewV7()

	if err != nil {
		return uuid.Nil, err
	}

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return uuid.Nil, err
	}

	p := NewPipeline()
	w := r.newWakeup(tenantID, place)
	header := WorkerHeader{Namespace: namespace, Name: opts.Name, Actions: opts.Actions, Slots: opts.Slots, Labels: opts.Labels, SDK: opts.SDK}

	if err := w.append(ctx, r.log, p, id, EventKindWorkerRegistered, header, nil); err != nil {
		return uuid.Nil, err
	}

	r.queries.InsertWorker(ctx, p.DB(), []sqlcv2.InsertWorkerParams{{
		ID:            id,
		TenantID:      tenantID,
		Namespace:     namespace,
		Name:          opts.Name,
		ProcessID:     opts.ProcessID,
		MaxRuns:       opts.Slots[SlotTypeDefault],
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
	}})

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

	r.insertLabels(ctx, p, tenantID, namespace, id, opts.Labels)

	if err := r.run(ctx, p, w, nil); err != nil {
		return uuid.Nil, fmt.Errorf("could not register worker: %w", err)
	}

	return id, nil
}

func (r *viewController) insertLabels(ctx context.Context, p *Pipeline, tenantID uuid.UUID, namespace string, workerID uuid.UUID, labels []WorkerLabel) {
	if len(labels) == 0 {
		return
	}

	rows := make([]sqlcv2.InsertWorkerLabelParams, len(labels))

	for i, l := range labels {
		rows[i] = sqlcv2.InsertWorkerLabelParams{
			TenantID:  tenantID,
			Namespace: namespace,
			WorkerID:  workerID,
			Key:       l.Key,
			StrValue:  nullTextPtr(l.StrValue),
			IntValue:  nullInt4(l.IntValue),
		}
	}

	r.queries.InsertWorkerLabel(ctx, p.DB(), rows)
}

// ListWorkers is the API's worker list: every worker of the tenant, or those of ids.
func (r *viewController) ListWorkers(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]*sqlcv2.ListTenantWorkersRow, error) {
	return r.queries.ListTenantWorkers(ctx, r.pool, sqlcv2.ListTenantWorkersParams{TenantID: tenantID, WorkerIds: ids})
}

// FindWorker reads a worker the caller knows by id alone: nil when no v2 worker has it.
func (r *viewController) FindWorker(ctx context.Context, workerID uuid.UUID) (*sqlcv2.ListTenantWorkersRow, uuid.UUID, error) {
	tenantID, err := r.queries.GetWorkerTenant(ctx, r.pool, workerID)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, uuid.Nil, nil
		}

		return nil, uuid.Nil, err
	}

	rows, err := r.ListWorkers(ctx, tenantID, []uuid.UUID{workerID})

	if err != nil || len(rows) == 0 {
		return nil, tenantID, err
	}

	return rows[0], tenantID, nil
}

func (r *viewController) GetWorker(ctx context.Context, tenantID, workerID uuid.UUID) (*Worker, error) {
	row, err := r.queries.GetWorker(ctx, r.pool, sqlcv2.GetWorkerParams{ID: workerID, TenantID: tenantID})

	if err != nil {
		return nil, err
	}

	return &Worker{ID: row.ID, Namespace: row.Namespace, Name: row.Name, ProcessID: row.ProcessID, DurableProcessID: row.DurableProcessID}, nil
}

// Heartbeat is one batch on any process: the worker's row is locked first (the topic's ids are
// handed out in commit order), the event is appended and the row's pointer moves. Nothing else on the row changes, and no heartbeat is ever
// skipped: the scheduler's liveness verdict is computed from these events alone.
func (r *viewController) Heartbeat(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID) error {
	return r.retryOnSealedChunk(ctx, func() error { return r.heartbeat(ctx, tenantID, namespace, workerID) })
}

func (r *viewController) heartbeat(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID) error {
	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	p := NewPipeline()
	w := r.newWakeup(tenantID, place)

	r.queries.LockWorker(ctx, p.DB(), []sqlcv2.LockWorkerParams{{ID: workerID, TenantID: tenantID}})

	if err := w.append(ctx, r.log, p, workerID, EventKindWorkerHeartbeat, WorkerHeader{At: time.Now()}, nil); err != nil {
		return err
	}

	r.queries.HeartbeatWorker(ctx, p.DB(), []sqlcv2.HeartbeatWorkerParams{{
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
		ID:            workerID,
	}})

	return r.run(ctx, p, w, nil)
}

// lockWorker locks the worker's row inside tx and returns it. ErrNoRows when the worker is not
// the tenant's.
func (r *viewController) lockWorker(ctx context.Context, tx pgx.Tx, tenantID, workerID uuid.UUID) (*sqlcv2.LockWorkerRow, error) {
	p := NewPipeline()
	res := r.queries.LockWorker(ctx, p.DB(), []sqlcv2.LockWorkerParams{{ID: workerID, TenantID: tenantID}})

	if err := p.Send(ctx, tx); err != nil {
		return nil, err
	}

	var (
		row    *sqlcv2.LockWorkerRow
		rowErr error
	)

	res.QueryRow(func(_ int, r *sqlcv2.LockWorkerRow, err error) {
		row, rowErr = r, err
	})

	if err := p.Close(); err != nil {
		return nil, err
	}

	return row, rowErr
}

// inTx is one worker write: a transaction that locks the worker's row first, lets f decide on
// the locked row and queue the event and the row updates, sends them, commits and publishes the
// wake-up. f queuing nothing means the write does not apply.
func (r *viewController) inTx(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, f func(tx pgx.Tx, p *Pipeline, w *wakeup, locked *sqlcv2.LockWorkerRow) error) error {
	return r.retryOnSealedChunk(ctx, func() error { return r.inTxOnce(ctx, tenantID, namespace, workerID, f) })
}

func (r *viewController) inTxOnce(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, f func(tx pgx.Tx, p *Pipeline, w *wakeup, locked *sqlcv2.LockWorkerRow) error) error {
	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	tx, err := r.pool.Begin(ctx)

	if err != nil {
		return err
	}

	defer tx.Rollback(ctx) // nolint:errcheck

	locked, err := r.lockWorker(ctx, tx, tenantID, workerID)

	if err != nil {
		return err
	}

	p := NewPipeline()
	w := r.newWakeup(tenantID, place)

	if err := f(tx, p, w, locked); err != nil {
		return err
	}

	if p.Len() == 0 {
		return nil
	}

	if err := p.Send(ctx, tx); err != nil {
		return err
	}

	readErr := w.read()

	if err := p.Close(); err != nil {
		return err
	}

	if readErr != nil {
		return readErr
	}

	if err := tx.Commit(ctx); err != nil {
		return err
	}

	w.publish(ctx)

	return nil
}

// listLabels is the worker's current labels, in key order.
func (r *viewController) listLabels(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, namespace string, workerID uuid.UUID) ([]WorkerLabel, error) {
	rows, err := r.queries.ListWorkerLabels(ctx, tx, sqlcv2.ListWorkerLabelsParams{TenantID: tenantID, Namespace: namespace, WorkerIds: []uuid.UUID{workerID}})

	if err != nil {
		return nil, err
	}

	labels := make([]WorkerLabel, 0, len(rows))

	for _, l := range rows {
		label := WorkerLabel{Key: l.Key}

		if l.StrValue.Valid {
			label.StrValue = &l.StrValue.String
		}

		if l.IntValue.Valid {
			label.IntValue = &l.IntValue.Int32
		}

		labels = append(labels, label)
	}

	slices.SortFunc(labels, func(a, b WorkerLabel) int { return strings.Compare(a.Key, b.Key) })

	return labels, nil
}

// upHeader is the WORKER_UP header: the worker's full current set of actions, slots and labels,
// so that applying it needs no read.
func (r *viewController) upHeader(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, namespace string, workerID uuid.UUID, processID, durableProcessID *uuid.UUID) (WorkerHeader, error) {
	ids := []uuid.UUID{workerID}
	header := WorkerHeader{At: time.Now(), ProcessID: processID, DurableProcessID: durableProcessID, Slots: map[string]int32{}}

	actions, err := r.queries.ListWorkerActions(ctx, tx, sqlcv2.ListWorkerActionsParams{TenantID: tenantID, Namespace: namespace, WorkerIds: ids})

	if err != nil {
		return header, err
	}

	for _, a := range actions {
		header.Actions = append(header.Actions, a.ActionID)
	}

	slots, err := r.queries.ListWorkerSlotConfigs(ctx, tx, sqlcv2.ListWorkerSlotConfigsParams{TenantID: tenantID, Namespace: namespace, WorkerIds: ids})

	if err != nil {
		return header, err
	}

	for _, s := range slots {
		header.Slots[s.SlotType] = s.MaxUnits
	}

	header.Labels, err = r.listLabels(ctx, tx, tenantID, namespace, workerID)

	return header, err
}

func (r *viewController) ListenerConnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID) error {
	return r.inTx(ctx, tenantID, namespace, workerID, func(tx pgx.Tx, p *Pipeline, w *wakeup, locked *sqlcv2.LockWorkerRow) error {
		header, err := r.upHeader(ctx, tx, tenantID, namespace, workerID, &processID, locked.DurableProcessID)

		if err != nil {
			return err
		}

		if err := w.append(ctx, r.log, p, workerID, EventKindWorkerUp, header, nil); err != nil {
			return err
		}

		r.queries.SetWorkerListener(ctx, p.DB(), []sqlcv2.SetWorkerListenerParams{{
			ProcessID:     processID,
			EventSequence: w.place.EventSequence,
			ChunkID:       w.place.ChunkID,
			ID:            workerID,
		}})

		return nil
	})
}

func (r *viewController) DurableListenerConnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID) error {
	return r.inTx(ctx, tenantID, namespace, workerID, func(tx pgx.Tx, p *Pipeline, w *wakeup, locked *sqlcv2.LockWorkerRow) error {
		header, err := r.upHeader(ctx, tx, tenantID, namespace, workerID, locked.ProcessID, &processID)

		if err != nil {
			return err
		}

		if err := w.append(ctx, r.log, p, workerID, EventKindWorkerUp, header, nil); err != nil {
			return err
		}

		r.queries.SetWorkerDurableListener(ctx, p.DB(), []sqlcv2.SetWorkerDurableListenerParams{{
			DurableProcessID: processID,
			EventSequence:    w.place.EventSequence,
			ChunkID:          w.place.ChunkID,
			ID:               workerID,
		}})

		return nil
	})
}

func (r *viewController) ListenerDisconnected(ctx context.Context, tenantID uuid.UUID, namespace string, workerID, processID uuid.UUID, reason WorkerDownReason) error {
	return r.inTx(ctx, tenantID, namespace, workerID, func(_ pgx.Tx, p *Pipeline, w *wakeup, locked *sqlcv2.LockWorkerRow) error {
		// the stream has since come up on another process, or is already down: nothing to record
		if !locked.IsActive || locked.ProcessID == nil || *locked.ProcessID != processID {
			return nil
		}

		header := WorkerHeader{At: time.Now(), ProcessID: &processID, Reason: reason}

		if err := w.append(ctx, r.log, p, workerID, EventKindWorkerDown, header, nil); err != nil {
			return err
		}

		r.queries.SetWorkerInactive(ctx, p.DB(), []sqlcv2.SetWorkerInactiveParams{{
			EventSequence: w.place.EventSequence,
			ChunkID:       w.place.ChunkID,
			ID:            workerID,
		}})

		return nil
	})
}

// UpsertWorkerLabels merges the given labels into the worker's (the RPC is a patch, as in v1),
// and appends and writes the resulting full set.
func (r *viewController) UpsertWorkerLabels(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, labels []WorkerLabel) error {
	if len(labels) == 0 {
		return errors.New("no labels")
	}

	return r.inTx(ctx, tenantID, namespace, workerID, func(tx pgx.Tx, p *Pipeline, w *wakeup, _ *sqlcv2.LockWorkerRow) error {
		current, err := r.listLabels(ctx, tx, tenantID, namespace, workerID)

		if err != nil {
			return err
		}

		for _, l := range labels {
			if i := slices.IndexFunc(current, func(c WorkerLabel) bool { return c.Key == l.Key }); i >= 0 {
				current[i] = l
			} else {
				current = append(current, l)
			}
		}

		labels = current

		if err := w.append(ctx, r.log, p, workerID, EventKindWorkerLabelsPut, WorkerHeader{Labels: labels}, nil); err != nil {
			return err
		}

		r.queries.TouchWorker(ctx, p.DB(), []sqlcv2.TouchWorkerParams{{
			EventSequence: w.place.EventSequence,
			ChunkID:       w.place.ChunkID,
			ID:            workerID,
		}})

		// rewritten wholesale: the header is the full set
		r.queries.DeleteWorkerLabels(ctx, p.DB(), []uuid.UUID{workerID})
		r.insertLabels(ctx, p, tenantID, namespace, workerID, labels)

		return nil
	})
}

// PutWorkerActions replaces a worker's actions.
func (r *viewController) PutWorkerActions(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, actions []string) error {
	return r.inTx(ctx, tenantID, namespace, workerID, func(tx pgx.Tx, p *Pipeline, w *wakeup, _ *sqlcv2.LockWorkerRow) error {
		if err := w.append(ctx, r.log, p, workerID, EventKindWorkerActionsPut, WorkerHeader{Actions: actions}, nil); err != nil {
			return err
		}

		r.queries.TouchWorker(ctx, p.DB(), []sqlcv2.TouchWorkerParams{{
			EventSequence: w.place.EventSequence,
			ChunkID:       w.place.ChunkID,
			ID:            workerID,
		}})

		// rewritten wholesale: the header is the full set
		r.queries.DeleteWorkerActions(ctx, p.DB(), []uuid.UUID{workerID})

		rows := make([]sqlcv2.InsertWorkerActionParams, len(actions))

		for i, a := range actions {
			rows[i] = sqlcv2.InsertWorkerActionParams{TenantID: tenantID, Namespace: namespace, WorkerID: workerID, ActionID: a}
		}

		if len(rows) > 0 {
			r.queries.InsertWorkerAction(ctx, p.DB(), rows)
		}

		return nil
	})
}
