//go:build !e2e && !load && !rampup && !integration

package ingestcheck

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	v2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// Driver is what the checks do to the ingestion layer: the commands a client and a worker cause,
// and what those commands answer. The checks read everything else straight from Postgres, so an
// implementation of the ingestion layer is judged by this interface and the tables alone.
type Driver interface {
	// RegisterTask registers a task definition in the tenant's namespace.
	RegisterTask(ctx context.Context, def TaskDef) error
	// PushEvent pushes a user event and creates a task for every definition it triggers.
	PushEvent(ctx context.Context, key string, payload, metadata []byte) (Pushed, error)
	// Start is the worker's start report.
	Start(ctx context.Context, task uuid.UUID) error
	// Complete and Fail are the worker's final report. A finish that satisfies a durable parent's
	// entry returns that entry as the parent's worker is told it; nil otherwise.
	Complete(ctx context.Context, task uuid.UUID, output []byte) (*Satisfied, error)
	Fail(ctx context.Context, task uuid.UUID, message string) (*Satisfied, error)
	// Spawn is a durable task's request to run a child of the named definition.
	Spawn(ctx context.Context, parent uuid.UUID, child string, input []byte) (Spawned, error)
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

// viewControllerDriver drives the ViewController directly, standing in for the
// ingestor (push) and the dispatcher (worker reports, durable spawns) without gRPC or a scheduler.
type viewControllerDriver struct {
	tenantID uuid.UUID
	repo     v2.Repository

	mu sync.Mutex
	// durable records each task's definition kind, as the dispatcher learns it from the assignment
	durable map[uuid.UUID]bool
	// waiter is the parent entry each spawned child satisfies, as the scheduler's assignment
	// message carries it to the dispatcher (DispatchMessage.Waiter)
	waiter map[uuid.UUID]*v2.Waiter
	// parents is each durable task's next node and the lock that serializes its spawns, as the
	// dispatcher holds both for the one durable stream of a task
	parents map[uuid.UUID]*parentLog
}

type parentLog struct {
	mu       sync.Mutex
	lastNode int64
}

func newViewControllerDriver(ctx context.Context, pool *pgxpool.Pool, tenantID uuid.UUID) (*viewControllerDriver, error) {
	l := zerolog.Nop()
	repo := v2.NewRepository(pool, v2.NewOutboxWithoutWakeUps(pool, &l), &l)

	// placing a namespace is the scheduler's job (ownership.go); no scheduler runs here
	if _, err := sqlcv2.New().AssignNamespace(ctx, pool, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: namespace}); err != nil {
		return nil, fmt.Errorf("could not place the namespace: %w", err)
	}

	if err := repo.Partitions().Refresh(ctx); err != nil {
		return nil, err
	}

	return &viewControllerDriver{
		tenantID: tenantID,
		repo:     repo,
		durable:  make(map[uuid.UUID]bool),
		waiter:   make(map[uuid.UUID]*v2.Waiter),
		parents:  make(map[uuid.UUID]*parentLog),
	}, nil
}

func (d *viewControllerDriver) RegisterTask(ctx context.Context, def TaskDef) error {
	kind := sqlcv2.V2TaskConfigKindTASK

	if def.Durable {
		kind = sqlcv2.V2TaskConfigKindDURABLETASK
	}

	var triggers []string

	if def.EventKey != "" {
		triggers = []string{def.EventKey}
	}

	_, err := d.repo.Configs().PutTaskConfig(ctx, d.tenantID, namespace, v2.PutTaskConfigOpts{
		Name:            def.Name,
		Kind:            kind,
		Checksum:        uuid.NewString(),
		DefaultPriority: def.Priority,
		Sticky:          sqlcv2.V2StickyStrategyNONE,
		EventTriggers:   triggers,
		TaskConfigOpts: v2.TaskConfigOpts{
			ActionID:         "action:" + def.Name,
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

	err = d.repo.Views().CreateTasks(ctx, d.tenantID, namespace, &v2.UserEvent{ID: eventID, Key: key, Payload: payload}, tasks)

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

// Start is the dispatcher's start with no start linger: StartTask with neither an attempt (the
// SDK may omit it) nor a delivered message (no scheduler wrote one).
func (d *viewControllerDriver) Start(ctx context.Context, task uuid.UUID) error {
	return notActive(d.repo.Views().StartTask(ctx, d.tenantID, namespace, task, nil, nil))
}

func (d *viewControllerDriver) Complete(ctx context.Context, task uuid.UUID, output []byte) (*Satisfied, error) {
	return d.finalize(ctx, task, v2.TaskFinalStatusCompleted, output, nil)
}

func (d *viewControllerDriver) Fail(ctx context.Context, task uuid.UUID, message string) (*Satisfied, error) {
	return d.finalize(ctx, task, v2.TaskFinalStatusFailed, []byte(message), &message)
}

// finalize is the dispatcher's finalize (internal/services/dispatcher/v2/server.go).
// DeliversLocally is always true: this process stands in for the one holding every parent's
// durable stream, so FinalizeTask returns the satisfied entry instead of routing it.
func (d *viewControllerDriver) finalize(ctx context.Context, task uuid.UUID, status v2.TaskFinalStatus, payload []byte, msg *string) (*Satisfied, error) {
	d.mu.Lock()
	isDurable, waiter := d.durable[task], d.waiter[task]
	d.mu.Unlock()

	entry, err := d.repo.Views().FinalizeTask(ctx, d.tenantID, namespace, v2.FinalizeTaskOpts{
		TaskID:          task,
		Status:          status,
		Payload:         payload,
		ErrorMessage:    msg,
		IsDurable:       isDurable,
		Waiter:          waiter,
		DeliversLocally: func(uuid.UUID) bool { return true },
	})

	if err := notActive(err); err != nil {
		return nil, err
	}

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

	childID := uuid.Must(uuid.NewV7())
	nodeID := log.lastNode + 1

	err = d.repo.Views().CreateTasks(ctx, d.tenantID, namespace, nil, []v2.CreateTaskOpts{{
		ID:           childID,
		Config:       cfg,
		Input:        input,
		RootTaskID:   childID,
		ParentTaskID: &parent,
		Spawn: &v2.DurableSpawn{
			ParentTaskID:    parent,
			InvocationCount: 0,
			NodeID:          nodeID,
		},
	}})

	if err := notActive(err); err != nil {
		return Spawned{}, err
	}

	log.lastNode = nodeID

	d.mu.Lock()
	d.durable[childID] = cfg.IsDurable()
	d.waiter[childID] = &v2.Waiter{TaskID: parent, NodeID: nodeID}

	if cfg.IsDurable() {
		d.parents[childID] = &parentLog{}
	}
	d.mu.Unlock()

	return Spawned{TaskID: childID, NodeID: nodeID}, nil
}

func notActive(err error) error {
	if err != nil && v2.IsTaskNotActive(err) {
		return fmt.Errorf("%w: %w", ErrNotActive, err)
	}

	return err
}
