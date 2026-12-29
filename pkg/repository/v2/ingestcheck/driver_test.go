//go:build !e2e && !load && !rampup && !integration

package ingestcheck

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	v2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/repository/v2/v2test"
)

// Driver is what the checks do to the ingestion layer: the commands a client and a worker cause,
// and what those commands answer. The checks read everything else straight from Postgres, so an
// implementation of the ingestion layer is judged by this interface and the tables alone.
type Driver interface {
	// RegisterTask registers a task definition in the tenant's namespace.
	RegisterTask(ctx context.Context, def TaskDef) error
	// PushEvent pushes a user event and creates a task for every definition it triggers.
	PushEvent(ctx context.Context, key string, payload, metadata []byte) (Pushed, error)
	// Assign is the scheduler giving a queued task to a worker. A worker reports only on a task
	// it was given, so every report below follows an Assign.
	Assign(ctx context.Context, task uuid.UUID) error
	// Start is the worker's start report.
	Start(ctx context.Context, task uuid.UUID) error
	// Complete and Fail are the worker's final report. A finish that satisfies a durable parent's
	// entry returns that entry as the parent's worker is told it; nil otherwise.
	Complete(ctx context.Context, task uuid.UUID, output []byte) (*Satisfied, error)
	Fail(ctx context.Context, task uuid.UUID, message string) (*Satisfied, error)
	// CompleteCarryingStart is a final report that arrives while the task's start report is still
	// held back: one batch records the start, at startedAt, and the end.
	CompleteCarryingStart(ctx context.Context, task uuid.UUID, startedAt time.Time, output []byte) (*Satisfied, error)
	// Spawn is a durable task's request to run a child of the named definition.
	Spawn(ctx context.Context, parent uuid.UUID, child string, input []byte) (Spawned, error)
	// SpawnCarryingStart is a durable task's first request overtaking its start report: one batch
	// records the parent's start, at startedAt, and the spawn.
	SpawnCarryingStart(ctx context.Context, parent uuid.UUID, startedAt time.Time, child string, input []byte) (Spawned, error)
	// RegisterWorker registers a worker of the tenant, and Heartbeat is that worker's heartbeat.
	RegisterWorker(ctx context.Context, name string) (uuid.UUID, error)
	Heartbeat(ctx context.Context, worker uuid.UUID) error
}

// ErrNotActive is a command that could not apply because the task it names is already final.
var ErrNotActive = errors.New("task is not active")

type TaskDef struct {
	Name     string
	Durable  bool
	Priority int32
	// EventKey, when set, makes a pushed event with this key create a task of the definition.
	EventKey string
}

type Pushed struct {
	EventID uuid.UUID
	Tasks   []uuid.UUID
}

type Spawned struct {
	TaskID uuid.UUID
	// NodeID is the parent's log entry that waits on the child, as the parent's worker is told.
	NodeID int64
}

type Satisfied struct {
	ParentID uuid.UUID
	NodeID   int64
	Order    int64
}

const namespace = v2.DefaultNamespace

// viewControllerDriver drives the ViewController directly, standing in for the ingestor (push)
// and the dispatcher (worker reports, durable spawns) without gRPC or a scheduler. It keeps what
// the dispatcher keeps in memory for a task it assigned (internal/services/dispatcher/v2).
type viewControllerDriver struct {
	tenantID  uuid.UUID
	pool      *pgxpool.Pool
	repo      v2.Repository
	processID uuid.UUID
	// workerID is the one worker every task is assigned to
	workerID uuid.UUID

	mu sync.Mutex
	// durable records each task's definition kind, as the dispatcher learns it from the assignment
	durable map[uuid.UUID]bool
	// waiter is the parent entry each spawned child satisfies, as the scheduler's assignment
	// message carries it to the dispatcher (DispatchMessage.Waiter)
	waiter map[uuid.UUID]*v2.Waiter
	// parents is each durable task's last node and the lock that serializes its spawns, as the
	// dispatcher holds both for the one durable stream of a task
	parents map[uuid.UUID]*parentLog
	// streams are the durable tasks whose durable stream this process holds (durableByTask): set
	// by the first spawn, dropped once the task's own finalize succeeds
	streams map[uuid.UUID]bool
}

type parentLog struct {
	mu       sync.Mutex
	lastNode int64
	spawned  int32
}

func newViewControllerDriver(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) (*viewControllerDriver, error) {
	l := zerolog.Nop()
	// no pub/sub: the wake-ups are not published, and nothing tails the log here
	repo, stop, err := v2.NewRepository(ctx, pool, nil, &l)

	if err != nil {
		return nil, err
	}

	context.AfterFunc(ctx, stop)

	// placing a namespace is the scheduler's job (ownership.go); no scheduler runs here
	if _, err := sqlcv2.New().AssignNamespace(ctx, pool, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: namespace}); err != nil {
		return nil, fmt.Errorf("could not place the namespace: %w", err)
	}

	if err := repo.Partitions().Refresh(ctx); err != nil {
		return nil, err
	}

	// the day partitions of the finalized runs and the event list are the scheduler's job too
	if err := repo.Scheduler().EnsureFinalizedRunPartitions(ctx); err != nil {
		return nil, err
	}

	return &viewControllerDriver{
		tenantID:  tenantID,
		pool:      pool,
		repo:      repo,
		processID: uuid.New(),
		workerID:  uuid.New(),
		durable:   make(map[uuid.UUID]bool),
		waiter:    make(map[uuid.UUID]*v2.Waiter),
		parents:   make(map[uuid.UUID]*parentLog),
		streams:   make(map[uuid.UUID]bool),
	}, nil
}

func (d *viewControllerDriver) RegisterTask(ctx context.Context, def TaskDef) error {
	var triggers []string

	if def.EventKey != "" {
		triggers = []string{def.EventKey}
	}

	_, err := d.repo.Configs().PutTaskConfig(ctx, d.tenantID, namespace, v2.PutTaskConfigOpts{
		Name:            def.Name,
		Checksum:        uuid.NewString(),
		DefaultPriority: max(def.Priority, 1),
		Sticky:          sqlcv2.V2StickyStrategyNONE,
		EventTriggers:   triggers,
		TaskConfigOpts: v2.TaskConfigOpts{
			ActionID:         "action:" + def.Name,
			IsDurable:        def.Durable,
			ScheduleTimeout:  5 * time.Minute,
			ExecutionTimeout: time.Minute,
		},
	})

	return err
}

// PushEvent is the ingestor's pushV2 (internal/services/ingestor/ingestor_v2.go).
func (d *viewControllerDriver) PushEvent(ctx context.Context, key string, payload, metadata []byte) (Pushed, error) {
	eventID := uuid.Must(uuid.NewV7())

	configs, err := d.repo.Configs().ListForEventKey(ctx, d.tenantID, namespace, key)

	if err != nil {
		return Pushed{}, err
	}

	tasks := make([]v2.CreateTaskOpts, 0, len(configs))
	res := Pushed{EventID: eventID}

	for _, cfg := range configs {
		taskID := uuid.Must(uuid.NewV7())

		tasks = append(tasks, v2.CreateTaskOpts{
			ID:                 taskID,
			Config:             cfg,
			Input:              payload,
			RootTaskID:         taskID,
			TriggeringEventID:  &eventID,
			AdditionalMetadata: metadata,
		})

		res.Tasks = append(res.Tasks, taskID)
	}

	_, err = d.repo.Views().CreateTasks(ctx, d.tenantID, namespace, []*v2.UserEvent{{ID: eventID, Key: key, Payload: payload}}, tasks)

	if err != nil {
		return Pushed{}, err
	}

	d.mu.Lock()
	for i, cfg := range configs {
		d.durable[res.Tasks[i]] = cfg.IsDurable()

		if cfg.IsDurable() {
			d.parents[res.Tasks[i]] = &parentLog{}
		}
	}
	d.mu.Unlock()

	return res, nil
}

func (d *viewControllerDriver) Assign(ctx context.Context, task uuid.UUID) error {
	return v2test.Assign(ctx, d.pool, d.tenantID, task, d.workerID)
}

// Start is the dispatcher's start with no start linger: StartTask without an attempt (the SDK
// may omit it).
func (d *viewControllerDriver) Start(ctx context.Context, task uuid.UUID) error {
	return notActive(d.repo.Views().StartTask(ctx, d.tenantID, namespace, task, nil))
}

func (d *viewControllerDriver) Complete(ctx context.Context, task uuid.UUID, output []byte) (*Satisfied, error) {
	return d.finalize(ctx, task, v2.TaskFinalStatusCompleted, output, nil, nil)
}

func (d *viewControllerDriver) Fail(ctx context.Context, task uuid.UUID, message string) (*Satisfied, error) {
	return d.finalize(ctx, task, v2.TaskFinalStatusFailed, []byte(message), &message, nil)
}

func (d *viewControllerDriver) CompleteCarryingStart(ctx context.Context, task uuid.UUID, startedAt time.Time, output []byte) (*Satisfied, error) {
	return d.finalize(ctx, task, v2.TaskFinalStatusCompleted, output, nil, &startedAt)
}

// finalize is the dispatcher's finalize (internal/services/dispatcher/v2/server.go): the waiter
// is the one the assignment carried, and the satisfied entry is delivered here (DeliveredBy) while
// this process holds the waiter's durable stream.
func (d *viewControllerDriver) finalize(ctx context.Context, task uuid.UUID, status v2.TaskFinalStatus, payload []byte, msg *string, startedAt *time.Time) (*Satisfied, error) {
	d.mu.Lock()
	isDurable, waiter := d.durable[task], d.waiter[task]

	var deliveredBy *uuid.UUID

	if waiter != nil && d.streams[waiter.TaskID] {
		deliveredBy = &d.processID
	}
	d.mu.Unlock()

	entry, err := d.repo.Views().FinalizeTask(ctx, d.tenantID, namespace, v2.FinalizeTaskOpts{
		TaskID:       task,
		Status:       status,
		Payload:      payload,
		ErrorMessage: msg,
		IsDurable:    isDurable,
		Waiter:       waiter,
		StartedAt:    startedAt,
		DeliveredBy:  deliveredBy,
		FromWorker:   true,
	})

	if err := notActive(err); err != nil {
		return nil, err
	}

	d.mu.Lock()
	delete(d.streams, task)
	d.mu.Unlock()

	if entry == nil {
		return nil, nil
	}

	return &Satisfied{ParentID: entry.TaskID, NodeID: entry.NodeID, Order: entry.SatisfiedOrder}, nil
}

// Spawn is the dispatcher's handleTriggerRuns for one child (internal/services/dispatcher/v2/durable.go),
// with the parent's start already written. The invocation is 0: the scheduler bumps a durable
// task's invocation_count when it assigns it, and no scheduler runs here, so the log row keeps
// its default.
func (d *viewControllerDriver) Spawn(ctx context.Context, parent uuid.UUID, child string, input []byte) (Spawned, error) {
	return d.spawn(ctx, parent, nil, child, input)
}

func (d *viewControllerDriver) SpawnCarryingStart(ctx context.Context, parent uuid.UUID, startedAt time.Time, child string, input []byte) (Spawned, error) {
	return d.spawn(ctx, parent, &startedAt, child, input)
}

func (d *viewControllerDriver) spawn(ctx context.Context, parent uuid.UUID, startedAt *time.Time, child string, input []byte) (Spawned, error) {
	d.mu.Lock()
	log := d.parents[parent]
	d.mu.Unlock()

	if log == nil {
		return Spawned{}, fmt.Errorf("task %s is not a durable task created through this driver", parent)
	}

	log.mu.Lock()
	defer log.mu.Unlock()

	cfg, err := d.repo.Configs().GetLatest(ctx, d.tenantID, namespace, child)

	if err != nil {
		return Spawned{}, err
	}

	// the request is validated: completions of the parent's entries go to this stream from here on
	d.mu.Lock()
	d.streams[parent] = true
	d.mu.Unlock()

	childID := uuid.Must(uuid.NewV7())
	nodeID := log.lastNode + 1
	index := log.spawned
	key := fmt.Sprintf("child-%d", index)

	err = d.repo.Views().SpawnDurable(ctx, d.tenantID, namespace, v2.DurableSpawn{TaskID: parent, InvocationCount: 0, StartedAt: startedAt}, []v2.CreateTaskOpts{{
		ID:                 childID,
		Config:             cfg,
		Input:              input,
		RootTaskID:         childID,
		ParentTaskID:       &parent,
		ChildIndex:         &index,
		ChildKey:           &key,
		AdditionalMetadata: []byte(fmt.Sprintf(`{"spawned_by":%q}`, parent)),
		NodeID:             nodeID,
	}})

	if err := notActive(err); err != nil {
		// refused: the parent is final, and its finalize already dropped the stream
		d.mu.Lock()
		delete(d.streams, parent)
		d.mu.Unlock()

		return Spawned{}, err
	}

	log.lastNode = nodeID
	log.spawned++

	d.mu.Lock()
	d.durable[childID] = cfg.IsDurable()
	d.waiter[childID] = &v2.Waiter{TaskID: parent, NodeID: nodeID}

	if cfg.IsDurable() {
		d.parents[childID] = &parentLog{}
	}
	d.mu.Unlock()

	return Spawned{TaskID: childID, NodeID: nodeID}, nil
}

// RegisterWorker is the dispatcher's Register (internal/services/dispatcher/v2/server.go). A worker
// row references its tenant's, which opting in to v2 creates.
func (d *viewControllerDriver) RegisterWorker(ctx context.Context, name string) (uuid.UUID, error) {
	now := pgtype.Timestamptz{Time: time.Now(), Valid: true}

	err := sqlcv2.New().UpsertTenant(ctx, d.pool, sqlcv2.UpsertTenantParams{
		ID:        d.tenantID,
		CreatedAt: now,
		UpdatedAt: now,
		Name:      "tenant",
		Slug:      d.tenantID.String(),
	})

	if err != nil {
		return uuid.Nil, fmt.Errorf("could not create the tenant: %w", err)
	}

	return d.repo.Views().RegisterWorker(ctx, d.tenantID, namespace, v2.CreateWorkerOpts{
		Name:      name,
		ProcessID: d.processID,
		Actions:   []string{"action:" + name},
		Slots:     map[string]int32{v2.SlotTypeDefault: 10},
	})
}

func (d *viewControllerDriver) Heartbeat(ctx context.Context, worker uuid.UUID) error {
	return d.repo.Views().Heartbeat(ctx, d.tenantID, namespace, worker)
}

func notActive(err error) error {
	if err != nil && v2.IsTaskNotActive(err) {
		return fmt.Errorf("%w: %w", ErrNotActive, err)
	}

	return err
}
