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
	// OperatorID is the operator whose host registered the worker; in-process operator workers are
	// exempt from the tenant's limits
	OperatorID       *uuid.UUID
	ExemptFromLimits bool
}

// ImportWorkerOpts is a v1 worker row the cutover copies into v2: its id (the v4 its SDK reconnects
// with), what it registered with, and what the row carried that a registration does not set. The
// row is created down, with no process: the reconnecting stream's WORKER_UP brings it up.
type ImportWorkerOpts struct {
	CreateWorkerOpts
	ID        uuid.UUID
	CreatedAt time.Time
	Paused    bool
}

// ErrWorkerExists: ImportWorker found a row under the id already.
var ErrWorkerExists = errors.New("a worker with this id exists")

// WorkerLabel is one v2_worker_label row: exactly one of the values is set.
type WorkerLabel struct {
	Key      string  `json:"key"`
	StrValue *string `json:"str_value,omitempty"`
	IntValue *int32  `json:"int_value,omitempty"`
}

// DesiredLabel is a label a task wants of its worker, in the JSON v1 stores for a run's labels
// (sqlcv1.GetDesiredLabelsRow). Comparator is a v2_worker_label_comparator.
type DesiredLabel struct {
	Key        string  `json:"key"`
	StrValue   *string `json:"strValue"`
	IntValue   *int32  `json:"intValue"`
	Required   bool    `json:"required"`
	Weight     int32   `json:"weight"`
	Comparator string  `json:"comparator"`
}

// WorkerSDK is what the worker's SDK says about itself at registration.
type WorkerSDK struct {
	Language        string `json:"language,omitempty"`
	LanguageVersion string `json:"language_version,omitempty"`
	Version         string `json:"version,omitempty"`
	OS              string `json:"os,omitempty"`
}

type Worker struct {
	ID uuid.UUID
	// TopicID is the worker's topic in the log, distinct from its id (the public handle)
	TopicID          uuid.UUID
	Namespace        string
	Name             string
	ProcessID        *uuid.UUID
	DurableProcessID *uuid.UUID
	OperatorID       *uuid.UUID
	Paused           bool
}

func (r *viewController) RegisterWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts CreateWorkerOpts) (id uuid.UUID, err error) {
	err = r.retryOnSealedChunk(ctx, func() error {
		id, err = r.registerWorker(ctx, tenantID, namespace, opts)
		return err
	})

	return id, err
}

func (r *viewController) registerWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts CreateWorkerOpts) (uuid.UUID, error) {
	// the public handle is a v4, as the ids v1 minted and the cutover copies (ImportWorker)
	id := uuid.New()

	imported := ImportWorkerOpts{CreateWorkerOpts: opts, ID: id}
	processID := opts.ProcessID

	if _, err := r.createWorker(ctx, tenantID, namespace, imported, &processID); err != nil {
		return uuid.Nil, fmt.Errorf("could not register worker: %w", err)
	}

	return id, nil
}

// ImportWorker is the cutover's copy of a live v1 worker: the row under its v1 id, down and
// without a process, its actions, slot configs and labels, and WORKER_REGISTERED on a topic minted
// here, so the row's pointer and chunk ranges are set like a registration's. ErrWorkerExists when
// a row has the id already, and nothing is written then.
func (r *viewController) ImportWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts ImportWorkerOpts) (topicID uuid.UUID, err error) {
	if opts.ID == uuid.Nil {
		return uuid.Nil, errors.New("the worker's id is required")
	}

	err = r.retryOnSealedChunk(ctx, func() error {
		topicID, err = r.createWorker(ctx, tenantID, namespace, opts, nil)
		return err
	})

	if isUniqueViolation(err, "v2_worker_pkey") {
		return uuid.Nil, ErrWorkerExists
	}

	if err != nil {
		return uuid.Nil, fmt.Errorf("could not import worker: %w", err)
	}

	return topicID, nil
}

// createWorker is one write: WORKER_REGISTERED on a freshly minted topic (a v7, as every topic),
// the row under opts.ID with its pointer, then its children. processID is the registering
// dispatcher's, nil for an imported row. A row under the id already fails the write on the
// primary key, so nothing of it commits.
func (r *viewController) createWorker(ctx context.Context, tenantID uuid.UUID, namespace string, opts ImportWorkerOpts, processID *uuid.UUID) (uuid.UUID, error) {
	topicID, err := uuid.NewV7()

	if err != nil {
		return uuid.Nil, err
	}

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return uuid.Nil, err
	}

	id := opts.ID
	header := WorkerHeader{Namespace: namespace, Name: opts.Name, WorkerID: &id, Actions: opts.Actions, Slots: opts.Slots, Labels: opts.Labels, SDK: opts.SDK}

	// a new worker: no row to lock or check
	op := &writeOp{queue: func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		return r.queueRegister(ctx, p, w, tenantID, namespace, place, topicID, opts, processID, header)
	}}

	if err := r.one(ctx, tenantID, place, op); err != nil {
		return uuid.Nil, err
	}

	return topicID, nil
}

func (r *viewController) queueRegister(ctx context.Context, p *Pipeline, w *wakeup, tenantID uuid.UUID, namespace string, place Placement, topicID uuid.UUID, opts ImportWorkerOpts, processID *uuid.UUID, header WorkerHeader) error {
	if err := w.append(ctx, r.log, p, topicID, EventKindWorkerRegistered, header, nil); err != nil {
		return err
	}

	id := opts.ID

	var createdAt *time.Time

	if !opts.CreatedAt.IsZero() {
		createdAt = &opts.CreatedAt
	}

	r.queries.InsertWorker(ctx, p.DB(), []sqlcv2.InsertWorkerParams{{
		ID:                 id,
		TopicID:            topicID,
		TenantID:           tenantID,
		Namespace:          namespace,
		Name:               opts.Name,
		ProcessID:          processID,
		OperatorID:         opts.OperatorID,
		IsExemptFromLimits: opts.ExemptFromLimits,
		IsPaused:           opts.Paused,
		CreatedAt:          nullTimestamptz(createdAt),
		EventSequence:      place.EventSequence,
		ChunkID:            place.ChunkID,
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

	return nil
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

	return &Worker{ID: row.ID, TopicID: row.TopicID, Namespace: row.Namespace, Name: row.Name, ProcessID: row.ProcessID, DurableProcessID: row.DurableProcessID, OperatorID: row.OperatorID, Paused: row.IsPaused}, nil
}

// Heartbeat is one batch on any process: the worker's row is locked and read first (the topic's
// ids are handed out in commit order, and the append needs the row's topic), the event is appended
// and the row's pointer moves. Nothing else on the row changes, and no heartbeat is ever skipped:
// the scheduler's liveness verdict is computed from these events alone.
func (r *viewController) Heartbeat(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID) error {
	return r.retryOnSealedChunk(ctx, func() error { return r.heartbeat(ctx, tenantID, namespace, workerID) })
}

func (r *viewController) heartbeat(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID) error {
	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	op := &writeOp{locks: locks{workers: []uuid.UUID{workerID}}}

	op.queue = func(s *lockedRows, p *Pipeline, w *wakeup) error {
		locked, ok := s.workers[workerID]

		if !ok {
			return pgx.ErrNoRows
		}

		if err := w.append(ctx, r.log, p, locked.TopicID, EventKindWorkerHeartbeat, WorkerHeader{At: time.Now()}, nil); err != nil {
			return err
		}

		r.queries.HeartbeatWorker(ctx, p.DB(), []sqlcv2.HeartbeatWorkerParams{{
			EventSequence: place.EventSequence,
			ChunkID:       place.ChunkID,
			ID:            workerID,
		}})

		return nil
	}

	return r.one(ctx, tenantID, place, op)
}

// inTx is one worker write: the worker's row is locked first, then f decides on the locked row,
// reads what it needs on db and queues the event and the row updates; f queuing nothing means the
// write does not apply. pgx.ErrNoRows when the worker is not the tenant's.
func (r *viewController) inTx(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, f func(db sqlcv2.DBTX, p *Pipeline, w *wakeup, locked *sqlcv2.LockWorkersForWriteRow) error) error {
	return r.retryOnSealedChunk(ctx, func() error {
		place, err := r.partitions.Resolve(ctx, tenantID, namespace)

		if err != nil {
			return err
		}

		var db sqlcv2.DBTX

		op := &writeOp{locks: locks{workers: []uuid.UUID{workerID}}}

		op.prepare = func(_ context.Context, d sqlcv2.DBTX, _ *lockedRows) error {
			db = d
			return nil
		}

		op.queue = func(s *lockedRows, p *Pipeline, w *wakeup) error {
			locked, ok := s.workers[workerID]

			if !ok {
				return pgx.ErrNoRows
			}

			// db is the write's connection, whose second batch is not sent yet: f's reads run in
			// the transaction, after the lock
			return f(db, p, w, locked)
		}

		return r.one(ctx, tenantID, place, op)
	})
}

// listLabels is the worker's current labels, in key order.
func (r *viewController) listLabels(ctx context.Context, tx sqlcv2.DBTX, tenantID uuid.UUID, namespace string, workerID uuid.UUID) ([]WorkerLabel, error) {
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

// upHeader is the WORKER_UP header: the worker's id and its full current set of actions, slots and
// labels, so that applying it needs no read. A paused worker advertises no actions.
func (r *viewController) upHeader(ctx context.Context, tx sqlcv2.DBTX, tenantID uuid.UUID, namespace string, workerID uuid.UUID, processID, durableProcessID *uuid.UUID, paused bool) (WorkerHeader, error) {
	ids := []uuid.UUID{workerID}
	header := WorkerHeader{At: time.Now(), WorkerID: &workerID, ProcessID: processID, DurableProcessID: durableProcessID, Slots: map[string]int32{}}

	actions, err := r.queries.ListWorkerActions(ctx, tx, sqlcv2.ListWorkerActionsParams{TenantID: tenantID, Namespace: namespace, WorkerIds: ids})

	if err != nil {
		return header, err
	}

	for _, a := range actions {
		if !paused {
			header.Actions = append(header.Actions, a.ActionID)
		}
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
	return r.inTx(ctx, tenantID, namespace, workerID, func(tx sqlcv2.DBTX, p *Pipeline, w *wakeup, locked *sqlcv2.LockWorkersForWriteRow) error {
		header, err := r.upHeader(ctx, tx, tenantID, namespace, workerID, &processID, locked.DurableProcessID, locked.IsPaused)

		if err != nil {
			return err
		}

		if err := w.append(ctx, r.log, p, locked.TopicID, EventKindWorkerUp, header, nil); err != nil {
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
	return r.inTx(ctx, tenantID, namespace, workerID, func(tx sqlcv2.DBTX, p *Pipeline, w *wakeup, locked *sqlcv2.LockWorkersForWriteRow) error {
		header, err := r.upHeader(ctx, tx, tenantID, namespace, workerID, locked.ProcessID, &processID, locked.IsPaused)

		if err != nil {
			return err
		}

		if err := w.append(ctx, r.log, p, locked.TopicID, EventKindWorkerUp, header, nil); err != nil {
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
	return r.retryOnSealedChunk(ctx, func() error {
		place, err := r.partitions.Resolve(ctx, tenantID, namespace)

		if err != nil {
			return err
		}

		op := r.workerDownOp(ctx, place, workerID, WorkerHeader{At: time.Now(), ProcessID: &processID, Reason: reason})

		if err := r.write(ctx, tenantID, place, nil, op); err != nil {
			return err
		}

		// a refusal: the stream has since come up on another process, or is already down, and
		// there is nothing to record
		return nil
	})
}

// workerDownOp writes WORKER_DOWN while the worker is up on the process whose stream it closes
// (header.ProcessID).
func (r *viewController) workerDownOp(ctx context.Context, place Placement, workerID uuid.UUID, header WorkerHeader) *writeOp {
	op := &writeOp{locks: locks{workers: []uuid.UUID{workerID}}}

	op.guard = func(s *lockedRows) error {
		return s.workerDown(workerID, *header.ProcessID)
	}

	op.queue = func(s *lockedRows, p *Pipeline, w *wakeup) error {
		if err := w.append(ctx, r.log, p, s.workers[workerID].TopicID, EventKindWorkerDown, header, nil); err != nil {
			return err
		}

		r.queries.SetWorkerInactive(ctx, p.DB(), []sqlcv2.SetWorkerInactiveParams{{
			EventSequence: place.EventSequence,
			ChunkID:       place.ChunkID,
			ID:            workerID,
		}})

		return nil
	}

	return op
}

// UpsertWorkerLabels merges the given labels into the worker's (the RPC is a patch, as in v1),
// and appends and writes the resulting full set.
func (r *viewController) UpsertWorkerLabels(ctx context.Context, tenantID uuid.UUID, namespace string, workerID uuid.UUID, labels []WorkerLabel) error {
	if len(labels) == 0 {
		return errors.New("no labels")
	}

	return r.inTx(ctx, tenantID, namespace, workerID, func(tx sqlcv2.DBTX, p *Pipeline, w *wakeup, locked *sqlcv2.LockWorkersForWriteRow) error {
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

		if err := w.append(ctx, r.log, p, locked.TopicID, EventKindWorkerLabelsPut, WorkerHeader{Labels: labels}, nil); err != nil {
			return err
		}

		r.queries.TouchWorkerLabels(ctx, p.DB(), []sqlcv2.TouchWorkerLabelsParams{{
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
