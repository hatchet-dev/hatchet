package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/hatchet-dev/hatchet/internal/services/admin/contracts"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/internal/services/shared/runtoken"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

var errUnimplemented = connect.NewError(connect.CodeUnimplemented, errors.New("the v2 engine does not serve this RPC yet"))

// bulkTriggerMaxWorkflows caps one BulkTriggerWorkflow request, as BulkPush caps its events. v1 has
// no count here and relies on the gRPC message size; the SDKs chunk at 1000.
const bulkTriggerMaxWorkflows = 1000

// AdminServiceV2 serves the service from the v2 engine: an engine configured for v2 registers it in
// place of AdminServiceImpl, and the methods it does not override are v1's.
type AdminServiceV2 struct {
	*AdminServiceImpl
}

// WithV2 returns the service the v2 engine registers in place of svc.
func WithV2(svc AdminService) AdminService {
	return &AdminServiceV2{svc.(*AdminServiceImpl)}
}

// v2Trigger is one workflow of a trigger request, resolved: the task to create and, when the request
// named a parent, the parent's row. existing is the child the parent already spawned under the same
// key or index, returned in place of a new one (v1's child dedupe).
type v2Trigger struct {
	task     repov2.CreateTaskOpts
	parentID uuid.UUID
	parent   *repov2.TaskInfo
	// spawnKey is the child's identity under its parent; nil when the request named no index.
	// An empty key is an identity like any other.
	spawnKey *string
	existing *uuid.UUID
	// sameAs is the earlier item of the same request that spawns the same child: this item
	// creates nothing and is answered with that item's run
	sameAs *v2Trigger
}

// resolved is the run the item is answered with: another item's, the child its parent already
// has, or the task it creates.
func (t *v2Trigger) resolved() uuid.UUID {
	switch {
	case t.sameAs != nil:
		return t.sameAs.resolved()
	case t.existing != nil:
		return *t.existing
	default:
		return t.task.ID
	}
}

func (t *v2Trigger) runID() string {
	return t.resolved().String()
}

// triggerWorkflowV2 creates one run of a task version by name for a tenant on the v2 engine: no
// user event is pushed, TASK_CREATED carries no trigger. A request that names a parent creates the
// run as its child; a durable parent gets a durable log entry and a wait on the child, as a spawn
// over its durable stream does.
func (a *AdminServiceImpl) triggerWorkflowV2(ctx context.Context, tenant *sqlcv1.Tenant, req *v1contracts.TriggerWorkflowRequest) (*contracts.TriggerWorkflowResponse, error) {
	ctx, span := telemetry.NewSpan(ctx, "v2-trigger-workflow")
	defer span.End()

	if _, err := runtoken.Authorize(ctx, a.repov1, tenant.ID, req.Name, req.ParentId != nil || req.ParentTaskRunExternalId != nil); err != nil {
		return nil, err
	}

	t, err := a.newV2Trigger(ctx, tenant.ID, req)

	if err != nil {
		return nil, err
	}

	collisions, _, err := a.createV2(ctx, tenant.ID, []*v2Trigger{t})

	if err != nil {
		return nil, err
	}

	// v1's answer to a held key (server_v1.go): AlreadyExists, the holder's run in the detail
	for _, collision := range collisions {
		if collision.TaskID == t.task.ID {
			detail, detailErr := connect.NewErrorDetail(
				&v1contracts.IdempotencyCollisionError{
					ExistingRunExternalId: collision.ExistingTaskID.String(),
				},
			)

			if detailErr != nil {
				return nil, fmt.Errorf("failed to build idempotency collision error: %w", detailErr)
			}

			collisionErr := connect.NewError(connect.CodeAlreadyExists, errors.New("idempotency key collision"))
			collisionErr.AddDetail(detail)

			return nil, collisionErr
		}
	}

	return &contracts.TriggerWorkflowResponse{WorkflowRunId: t.runID()}, nil
}

// bulkTriggerWorkflowV2 is triggerWorkflowV2 for every workflow of the request: the whole request is
// validated first, then written as one batch (one per durable parent besides), and the run ids come
// back in request order.
func (a *AdminServiceImpl) bulkTriggerWorkflowV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.BulkTriggerWorkflowRequest) (*contracts.BulkTriggerWorkflowResponse, error) {
	ctx, span := telemetry.NewSpan(ctx, "v2-bulk-trigger-workflow")
	defer span.End()

	if len(req.Workflows) > bulkTriggerMaxWorkflows {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: too many workflows - %d is over maximum (%d)", len(req.Workflows), bulkTriggerMaxWorkflows))
	}

	triggers := make([]*v2Trigger, 0, len(req.Workflows))

	// two items spawning the same child of the same parent are one child, as two requests would be
	spawns := make(map[string]*v2Trigger)

	for _, workflow := range req.Workflows {
		if _, err := runtoken.Authorize(ctx, a.repov1, tenant.ID, workflow.Name, workflow.ParentId != nil || workflow.ParentTaskRunExternalId != nil); err != nil {
			return nil, err
		}

		t, err := a.newV2Trigger(ctx, tenant.ID, workflow)

		if err != nil {
			return nil, err
		}

		if t.spawnKey != nil {
			key := t.parentID.String() + "/" + *t.spawnKey

			if first, seen := spawns[key]; seen {
				// the child may have appeared between the two items' lookups: it answers both
				if first.existing == nil {
					first.existing = t.existing
				}

				t.sameAs = first
			} else {
				spawns[key] = t
			}
		}

		triggers = append(triggers, t)
	}

	collisions, dropped, err := a.createV2(ctx, tenant.ID, triggers)

	if err != nil {
		return nil, err
	}

	runIDs := make([]string, len(triggers))

	for i, t := range triggers {
		runIDs[i] = t.runID()
	}

	// v1's answer when any key is held (server_v1.go): AlreadyExists, the runs that were created
	// and the collisions in the detail. An item answered with another item's run (the same child
	// of the same parent twice) follows that item's outcome. A child of a durable parent whose
	// spawn was refused was not created and is in neither list.
	if len(collisions) > 0 {
		collided := make(map[uuid.UUID]uuid.UUID, len(collisions))
		collisionErrs := make([]*v1contracts.IdempotencyCollisionError, 0, len(collisions))

		for _, collision := range collisions {
			collided[collision.TaskID] = collision.ExistingTaskID
			collisionErrs = append(collisionErrs, &v1contracts.IdempotencyCollisionError{
				ExistingRunExternalId:  collision.ExistingTaskID.String(),
				CollidingRunExternalId: collision.TaskID.String(),
			})
		}

		successfullyTriggeredRunIds := make([]string, 0, len(triggers))

		for i, t := range triggers {
			resolved := t.resolved()

			if existing, isCollision := collided[resolved]; isCollision {
				if resolved != t.task.ID {
					collisionErrs = append(collisionErrs, &v1contracts.IdempotencyCollisionError{
						ExistingRunExternalId:  existing.String(),
						CollidingRunExternalId: t.task.ID.String(),
					})
				}

				continue
			}

			if _, wasDropped := dropped[resolved]; wasDropped {
				continue
			}

			successfullyTriggeredRunIds = append(successfullyTriggeredRunIds, runIDs[i])
		}

		detail, detailErr := connect.NewErrorDetail(
			&v1contracts.BulkTriggerIdempotencyCollisionError{
				SuccessfulWorkflowRunExternalIds: successfullyTriggeredRunIds,
				Collisions:                       collisionErrs,
			},
		)

		if detailErr != nil {
			return nil, fmt.Errorf("failed to build idempotency collision error: %w", detailErr)
		}

		collisionErr := connect.NewError(connect.CodeAlreadyExists, errors.New("idempotency key collision"))
		collisionErr.AddDetail(detail)

		return nil, collisionErr
	}

	return &contracts.BulkTriggerWorkflowResponse{WorkflowRunIds: runIDs}, nil
}

// newV2Trigger validates one workflow of a trigger request as v1 does (pkg/repository/trigger.go,
// NewTriggerTaskData) and resolves its version and, when named, its parent. parent_id (the parent's
// run) is not carried: v1 links the child through the parent task alone.
func (a *AdminServiceImpl) newV2Trigger(ctx context.Context, tenantID uuid.UUID, req *v1contracts.TriggerWorkflowRequest) (*v2Trigger, error) {
	input := []byte(req.Input)

	if err := v1.ValidateJSONB(input, "payload"); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
	}

	var additionalMeta []byte

	if req.AdditionalMetadata != nil && *req.AdditionalMetadata != "" {
		additionalMeta = []byte(*req.AdditionalMetadata)

		if err := v1.ValidateJSONB(additionalMeta, "additionalMetadata"); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: %s", err))
		}
	}

	if req.Priority != nil && (*req.Priority < 1 || *req.Priority > 3) {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: priority must be between 1 and 3, got %d", *req.Priority))
	}

	var desiredWorkerID *uuid.UUID

	if req.DesiredWorkerId != nil && *req.DesiredWorkerId != "" {
		workerID, err := uuid.Parse(*req.DesiredWorkerId)

		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: desiredWorkerId must be a valid UUID: %s", err))
		}

		desiredWorkerID = &workerID
	}

	labels, err := desiredWorkerLabelsJSON(req.DesiredWorkerLabels)

	if err != nil {
		return nil, err
	}

	taskID, err := uuid.NewV7()

	if err != nil {
		return nil, err
	}

	// a child is a run of its own: it is its own root, as v1 gives a child its own workflow run
	t := &v2Trigger{task: repov2.CreateTaskOpts{
		ID:                  taskID,
		Input:               input,
		RootTaskID:          taskID,
		AdditionalMetadata:  additionalMeta,
		DesiredWorkerID:     desiredWorkerID,
		DesiredWorkerLabels: labels,
		Priority:            req.Priority,
	}}

	namespace := repov2.DefaultNamespace

	if req.ParentTaskRunExternalId != nil {
		if t.parentID, err = uuid.Parse(*req.ParentTaskRunExternalId); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("Invalid request: parentStepRunId must be a valid UUID: %s", err))
		}

		// The parent is read by (tenant, id): another tenant's task is not found. It is read before
		// the child is looked up: a durable parent's row carries the end of its log, so a spawn of
		// the same child that commits after the lookup has moved the log past what this one
		// extends, and this one is refused and looks again (spawnDurableV2).
		parent, parentErr := a.repov2.Views().GetTaskInfo(ctx, tenantID, t.parentID)

		if parentErr != nil && !errors.Is(parentErr, pgx.ErrNoRows) {
			return nil, fmt.Errorf("could not find parent task: %w", parentErr)
		}

		// v1 dedupes a spawn that names an index, by key when it has one, else by index. A spawn the
		// parent already made is answered from the key its creation claimed (FindChild), before
		// anything else is required of the request: the parent may have ended, the version may have
		// changed since. The child's CreateTasks claims that identity itself (ChildSpawnKey), which
		// is what makes two concurrent repeats one child (answerSpawnedChildren).
		if req.ChildIndex != nil {
			spawnKey := repov2.SpawnKey(*req.ChildIndex, req.ChildKey)
			t.spawnKey = &spawnKey
			t.task.ChildSpawnKey = &spawnKey

			namespace := ""

			if parentErr == nil {
				namespace = parent.Namespace
			}

			existing, found, err := a.repov2.Views().FindChild(ctx, tenantID, t.parentID, spawnKey, namespace)

			if err != nil {
				return nil, fmt.Errorf("could not look up child task: %w", err)
			}

			if found {
				t.existing = &existing
				return t, nil
			}
		}

		if parentErr != nil {
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("parent task %s is not active", t.parentID))
		}

		t.parent = parent
		namespace = t.parent.Namespace
		t.task.ParentTaskID = &t.parentID
		t.task.ChildIndex = req.ChildIndex
		t.task.ChildKey = req.ChildKey
		t.task.AdditionalMetadata = inheritParentMetadata(additionalMeta, t.parent.AdditionalMetadata, t.parent.RootTaskID, t.parentID)
	}

	t.task.Config, err = a.repov2.Configs().GetLatest(ctx, tenantID, namespace, req.Name)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("workflow names not found: %s", req.Name))
		}

		return nil, fmt.Errorf("could not resolve workflow %s: %w", req.Name, err)
	}

	return t, nil
}

// desiredWorkerLabelsJSON is the JSON v1 stores for a run's desired labels (pkg/repository/trigger.go,
// ProtoToDesiredWorkerLabel), nil when the request names none.
func desiredWorkerLabelsJSON(labels map[string]*v1contracts.DesiredWorkerLabels) ([]byte, error) {
	if len(labels) == 0 {
		return nil, nil
	}

	rows := make([]*sqlcv1.GetDesiredLabelsRow, 0, len(labels))

	for key, label := range labels {
		rows = append(rows, v1.ProtoToDesiredWorkerLabel(key, label.StrValue, label.IntValue, label.Required, label.Weight, label.Comparator))
	}

	out, err := json.Marshal(rows)

	if err != nil {
		return nil, fmt.Errorf("could not encode desired worker labels: %w", err)
	}

	return out, nil
}

// inheritParentMetadata is v1's injectParentIDs (pkg/repository/trigger.go): the child's metadata
// seeded with the parent's custom keys, the child's own keys winning, plus the parent's run and
// task ids under the hatchet__ keys workflow code reads.
func inheritParentMetadata(additionalMetadata, parentAdditionalMetadata []byte, parentRunID, parentTaskID uuid.UUID) []byte {
	meta := make(map[string]interface{})

	if len(parentAdditionalMetadata) > 0 {
		parentMeta := make(map[string]interface{})

		if err := json.Unmarshal(parentAdditionalMetadata, &parentMeta); err == nil {
			for k, v := range parentMeta {
				if !strings.HasPrefix(k, "hatchet__") {
					meta[k] = v
				}
			}
		}
	}

	if len(additionalMetadata) > 0 {
		childMeta := make(map[string]interface{})

		if err := json.Unmarshal(additionalMetadata, &childMeta); err == nil {
			for k, v := range childMeta {
				meta[k] = v
			}
		}
	}

	meta["hatchet__parent_workflow_run_id"] = parentRunID.String()
	meta["hatchet__parent_step_run_id"] = parentTaskID.String()

	out, err := json.Marshal(meta)

	if err != nil {
		return additionalMetadata
	}

	return out
}

// createV2 writes the triggers that resolved to a new task: those without a durable parent as one
// batch per namespace, those under a durable parent as one SpawnDurable batch per parent, which
// extends the parent's log at its end. Batches go in the order their first trigger appears. It
// returns the triggers whose idempotency key another run holds and, since a durable parent's batch
// with one writes none of its children (SpawnDurable), the tasks of such a batch that were dropped
// without colliding.
func (a *AdminServiceImpl) createV2(ctx context.Context, tenantID uuid.UUID, triggers []*v2Trigger) ([]repov2.IdempotencyCollision, map[uuid.UUID]struct{}, error) {
	type batch struct {
		namespace string
		parentID  uuid.UUID
		parent    *repov2.TaskInfo
		tasks     []repov2.CreateTaskOpts
		// triggers are a durable parent's, in place of tasks
		triggers []*v2Trigger
	}

	var batches []*batch

	byNamespace := make(map[string]*batch)
	byParent := make(map[uuid.UUID]*batch)

	for _, t := range triggers {
		if t.existing != nil || t.sameAs != nil {
			continue
		}

		if t.parent != nil && t.parent.IsDurable {
			b, ok := byParent[t.parentID]

			if !ok {
				b = &batch{namespace: t.parent.Namespace, parentID: t.parentID, parent: t.parent}
				byParent[t.parentID] = b
				batches = append(batches, b)
			}

			b.triggers = append(b.triggers, t)

			continue
		}

		namespace := repov2.DefaultNamespace

		if t.parent != nil {
			namespace = t.parent.Namespace
		}

		b, ok := byNamespace[namespace]

		if !ok {
			b = &batch{namespace: namespace}
			byNamespace[namespace] = b
			batches = append(batches, b)
		}

		b.tasks = append(b.tasks, t.task)
	}

	var collisions []repov2.IdempotencyCollision

	dropped := make(map[uuid.UUID]struct{})

	for _, b := range batches {
		var err error

		if b.parent != nil {
			var collisionErr *repov2.IdempotencyCollisionError

			var spawned []repov2.CreateTaskOpts

			if spawned, err = a.spawnDurableV2(ctx, tenantID, b.parentID, b.parent, b.triggers); errors.As(err, &collisionErr) {
				collisions = append(collisions, collisionErr.Collisions...)

				collided := make(map[uuid.UUID]struct{}, len(collisionErr.Collisions))

				for _, c := range collisionErr.Collisions {
					collided[c.TaskID] = struct{}{}
				}

				for _, t := range spawned {
					if _, ok := collided[t.ID]; !ok {
						dropped[t.ID] = struct{}{}
					}
				}

				err = nil
			}
		} else {
			var created []repov2.IdempotencyCollision

			created, err = a.repov2.Views().CreateTasks(ctx, tenantID, b.namespace, nil, b.tasks)
			collisions = append(collisions, answerSpawnedChildren(triggers, created)...)
		}

		if err != nil {
			return nil, nil, a.v2WriteError(err)
		}
	}

	return collisions, dropped, nil
}

// answerSpawnedChildren resolves the collisions on a child's spawn key: the parent already has the
// child (another spawn claimed the key first), so the trigger that asked for it is answered with
// that child. The other collisions, on idempotency keys, are returned for the caller to report.
func answerSpawnedChildren(triggers []*v2Trigger, collisions []repov2.IdempotencyCollision) []repov2.IdempotencyCollision {
	var rest []repov2.IdempotencyCollision

	for _, c := range collisions {
		answered := false

		if c.ChildSpawn {
			for _, t := range triggers {
				if t.task.ID == c.TaskID {
					existing := c.ExistingTaskID
					t.existing = &existing
					answered = true
				}
			}
		}

		if !answered {
			rest = append(rest, c)
		}
	}

	return rest
}

// spawnDurableV2 extends a durable parent's log with one entry per child, and returns the children
// of the spawn it sent last. The spawn is for the invocation the request read, at the end of the
// log. A child the parent already has (its spawn key was claimed by the spawn that made it) is
// refused by the claim, which refuses the whole spawn: that child's trigger is answered with it and
// the spawn is sent again without it. When the spawn is refused because the log moved, it is sent
// again at the log's new end for the same invocation; when the parent is not active or on another
// invocation, a child a spawn that came first made is answered from the key it claimed and the
// rest cannot be spawned.
func (a *AdminServiceImpl) spawnDurableV2(ctx context.Context, tenantID, parentID uuid.UUID, parent *repov2.TaskInfo, triggers []*v2Trigger) ([]repov2.CreateTaskOpts, error) {
	spawn := repov2.DurableSpawn{TaskID: parentID, InvocationCount: parent.InvocationCount}
	latestNodeID := parent.LatestNodeID
	moved := 0

	for {
		tasks := make([]repov2.CreateTaskOpts, 0, len(triggers))

		for _, t := range triggers {
			if t.existing == nil {
				t.task.NodeID = latestNodeID + int64(len(tasks)) + 1
				tasks = append(tasks, t.task)
			}
		}

		if len(tasks) == 0 {
			return nil, nil
		}

		err := a.repov2.Views().SpawnDurable(ctx, tenantID, parent.Namespace, spawn, tasks)

		var collisionErr *repov2.IdempotencyCollisionError

		if errors.As(err, &collisionErr) {
			if rest := answerSpawnedChildren(triggers, collisionErr.Collisions); len(rest) > 0 {
				return tasks, &repov2.IdempotencyCollisionError{Collisions: rest}
			}

			continue
		}

		if err == nil || (!repov2.IsStaleInvocation(err) && !repov2.IsTaskNotActive(err)) {
			return tasks, err
		}

		retry := repov2.IsDurableLogMoved(err) && moved < 2

		if retry {
			moved++

			// the log's end before the children, as newV2Trigger reads them
			reread, readErr := a.repov2.Views().GetTaskInfo(ctx, tenantID, parentID)

			switch {
			case errors.Is(readErr, pgx.ErrNoRows):
				retry, err = false, connect.NewError(connect.CodeNotFound, fmt.Errorf("parent task %s is not active", parentID))
			case readErr != nil:
				return tasks, readErr
			default:
				latestNodeID = reread.LatestNodeID
			}
		}

		for _, t := range triggers {
			if t.existing != nil {
				continue
			}

			if t.spawnKey != nil && !retry {
				existing, found, findErr := a.repov2.Views().FindChild(ctx, tenantID, parentID, *t.spawnKey, parent.Namespace)

				if findErr != nil {
					return tasks, fmt.Errorf("could not look up child task: %w", findErr)
				}

				if found {
					t.existing = &existing
					continue
				}
			}

			// this child still has to be spawned
			if !retry {
				return tasks, err
			}
		}
	}
}

func (a *AdminServiceImpl) v2WriteError(err error) error {
	var connectErr *connect.Error

	if errors.As(err, &connectErr) {
		return connectErr
	}

	if errors.Is(err, repov2.ErrNamespaceNotPlaced) {
		return connect.NewError(connect.CodeUnavailable, err)
	}

	if errors.Is(err, repov2.ErrIdempotencyKeyExpression) || errors.Is(err, repov2.ErrIdempotencyKeyShared) || errors.Is(err, repov2.ErrInvalidPriority) {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}

	if repov2.IsTaskNotActive(err) {
		// the parent ended between the read and the write
		return connect.NewError(connect.CodeNotFound, errors.New("parent task is not active"))
	}

	return fmt.Errorf("could not trigger workflow: %w", err)
}

func (a *AdminServiceImpl) putWorkflowV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PutWorkflowRequest) (*contracts.WorkflowVersion, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) scheduleWorkflowV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.ScheduleWorkflowRequest) (*contracts.WorkflowVersion, error) {
	return nil, errUnimplemented
}

func (a *AdminServiceImpl) putRateLimitV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PutRateLimitRequest) (*contracts.PutRateLimitResponse, error) {
	if req.Key == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("key is required"))
	}

	if req.Limit < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("limit must not be negative"))
	}

	window, err := repov2.RateLimitWindow(req.Duration.String())

	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	if err := a.repov2.Views().PutRateLimit(ctx, tenant.ID, repov2.DefaultNamespace, req.Key, req.Limit, window); err != nil {
		return nil, err
	}

	return &contracts.PutRateLimitResponse{}, nil
}

func (a *AdminServiceImpl) pauseRateLimitV2(ctx context.Context, tenant *sqlcv1.Tenant, req *contracts.PauseRateLimitRequest) (*contracts.PauseRateLimitResponse, error) {
	if req.Key == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("key is required"))
	}

	if req.PausedUntil == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("paused_until is required"))
	}

	until := req.PausedUntil.AsTime()

	if time.Until(until) > v1.MaxRateLimitPauseDuration {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("paused_until can be at most %s in the future", v1.MaxRateLimitPauseDuration))
	}

	pausedUntil, err := a.repov2.Views().PauseRateLimit(ctx, tenant.ID, repov2.DefaultNamespace, req.Key, until)

	if err != nil {
		if errors.Is(err, repov2.ErrRateLimitNotFound) {
			return nil, connect.NewError(connect.CodeNotFound, err)
		}

		return nil, err
	}

	return &contracts.PauseRateLimitResponse{PausedUntil: timestamppb.New(pausedUntil)}, nil
}

func (a *AdminServiceV2) TriggerWorkflow(ctx context.Context, req *v1contracts.TriggerWorkflowRequest) (*contracts.TriggerWorkflowResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return a.triggerWorkflowV2(ctx, tenant, req)
}

func (a *AdminServiceV2) BulkTriggerWorkflow(ctx context.Context, req *contracts.BulkTriggerWorkflowRequest) (*contracts.BulkTriggerWorkflowResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return a.bulkTriggerWorkflowV2(ctx, tenant, req)
}

func (a *AdminServiceV2) PutWorkflow(ctx context.Context, req *contracts.PutWorkflowRequest) (*contracts.WorkflowVersion, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return a.putWorkflowV2(ctx, tenant, req)
}

func (a *AdminServiceV2) ScheduleWorkflow(ctx context.Context, req *contracts.ScheduleWorkflowRequest) (*contracts.WorkflowVersion, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return a.scheduleWorkflowV2(ctx, tenant, req)
}

func (a *AdminServiceV2) PutRateLimit(ctx context.Context, req *contracts.PutRateLimitRequest) (*contracts.PutRateLimitResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return a.putRateLimitV2(ctx, tenant, req)
}

func (a *AdminServiceV2) PauseRateLimit(ctx context.Context, req *contracts.PauseRateLimitRequest) (*contracts.PauseRateLimitResponse, error) {
	tenant := ctx.Value("tenant").(*sqlcv1.Tenant)

	return a.pauseRateLimitV2(ctx, tenant, req)
}
