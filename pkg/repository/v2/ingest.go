package v2

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/pkg/constants"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

// UserEvent is an event pushed by a client. It is a topic of its own in the log.
type UserEvent struct {
	ID                 uuid.UUID
	Key                string
	Payload            []byte
	AdditionalMetadata []byte
	// TriggeringWebhookName is the incoming webhook that received the event, if one did
	TriggeringWebhookName *string
	// Scope is the event's filter scope, recorded on the event (phase 1 evaluates no filters)
	Scope *string
}

// expressionKeys are the keys of the events that a wait has a condition with an expression on. It
// is read ahead of the batch: a wait registered meanwhile gets the event without its payload, and
// its expression does not match it.
func (r *viewController) expressionKeys(ctx context.Context, tenantID uuid.UUID, namespace string, events []*UserEvent) (map[string]struct{}, error) {
	if len(events) == 0 {
		return nil, nil
	}

	keys := enumerables.Uniq(enumerables.Map(events, func(e *UserEvent) string { return e.Key }))

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return nil, err
	}

	rows, err := r.queries.ListEventKeysWithExpressionWaits(ctx, r.pool, sqlcv2.ListEventKeysWithExpressionWaitsParams{TenantID: tenantID, TenantNamespaceID: place.TenantNamespaceID, EventKeys: keys})

	if err != nil {
		return nil, fmt.Errorf("could not read the waits filtering events: %w", err)
	}

	return enumerables.ToSet(rows, func(k string) string { return k }), nil
}

// DurableSpawn is the durable task whose request spawns the children of a SpawnDurable batch.
type DurableSpawn struct {
	TaskID          uuid.UUID
	InvocationCount int32
	// StartedAt is set when the parent's start report has not been written yet (it is being
	// held back, see the dispatcher's start linger): TASK_STARTED is appended to the parent's
	// topic in this batch, which is also the worker's acknowledgement of the assignment.
	StartedAt *time.Time
	// Attempt is the attempt the parent's worker was given; with StartedAt.
	Attempt *int32
	// DAG: the parent is a DAG run and the children are its steps
	DAG bool
}

type CreateTaskOpts struct {
	ID                 uuid.UUID
	Config             *TaskConfig
	Input              []byte
	RootTaskID         uuid.UUID
	ParentTaskID       *uuid.UUID
	ChildIndex         *int32
	ChildKey           *string
	TriggeringEventID  *uuid.UUID
	AdditionalMetadata []byte
	DesiredWorkerID    *uuid.UUID
	// DesiredWorkerLabels is the JSON v1 stores for a run's labels ([]sqlcv1.GetDesiredLabelsRow).
	DesiredWorkerLabels []byte
	// Priority overrides the version's default when the trigger named one (1 to 3, as v1).
	Priority *int32
	// NodeID is the entry of the parent's durable log this task is, EntryKey its key
	// (RunEntryKey); SpawnDurable only.
	NodeID   int64
	EntryKey string
	// ChildSpawnKey is the child's identity under its parent for the trigger RPCs' dedupe
	// (SpawnKey; v1's childSpawnKey): set for a spawn that named an index, nil otherwise.
	// createTasks claims "<parent id>/<spawn key>" through v2_idempotency_key, in the same
	// statement as the version's idempotency key; a task that loses the claim is not created and
	// comes back as an IdempotencyCollision with ChildSpawn set, naming the child the parent has.
	ChildSpawnKey *string
	// idempotencyKey is the version's expression evaluated over the input, set by createTasks.
	idempotencyKey *string
	// childKey is the spawn key's claim key (childClaimKey), set by createTasks.
	childKey *string
	// Final creates the task already final, never queued: a DAG step the DAG operator skipped or
	// cancelled. SpawnDurable only.
	Final *CreatedFinal
	// replay is set when the task is a finalized run being replayed under its own id
	replay *replayOf
}

// CreatedFinal is the final status a task is created with. Skipped: a DAG step that did not run,
// which completes.
type CreatedFinal struct {
	Status  TaskFinalStatus
	Payload []byte
	Error   *string
	Skipped bool
}

// IdempotencyCollision is a task that was not created because another run holds its idempotency
// key (v1's IdempotencyCollision, pkg/repository/idempotency.go).
type IdempotencyCollision struct {
	Key            string
	TaskID         uuid.UUID
	ExistingTaskID uuid.UUID
	// ChildSpawn: the key was the task's spawn key under its parent (CreateTaskOpts.ChildSpawnKey),
	// and ExistingTaskID is the child the parent already has. The trigger RPCs answer with it
	// instead of failing.
	ChildSpawn bool
}

// IdempotencyCollisionError is what SpawnDurable returns when a child's key is held: nothing was
// written.
type IdempotencyCollisionError struct {
	Collisions []IdempotencyCollision
}

func (e *IdempotencyCollisionError) Error() string {
	existing := make([]string, len(e.Collisions))

	for i, c := range e.Collisions {
		existing[i] = c.ExistingTaskID.String()
	}

	return fmt.Sprintf("idempotency key collision: existing run %s", strings.Join(existing, ", "))
}

// ErrIdempotencyKeyExpression: a version's idempotency key expression could not be evaluated over
// a task's input (v1 creates the run already failed; v2 refuses the write).
var ErrIdempotencyKeyExpression = errors.New("could not evaluate idempotency key expression")

// ErrIdempotencyKeyShared: two children of one durable spawn evaluate to the same key. The spawn
// writes nothing when a child is refused, so the second child would name a run that does not exist.
var ErrIdempotencyKeyShared = errors.New("children of one durable spawn share an idempotency key")

// ErrInvalidPriority: a trigger named a priority outside 1..3 (the run tables CHECK the range; the
// handlers refuse it before the write).
var ErrInvalidPriority = errors.New("priority must be between 1 and 3")

// queue is the queue the scheduler holds the task in; none for a task the engine runs itself.
func (t *CreateTaskOpts) queue() string {
	if t.Final != nil {
		return ""
	}

	return t.Config.ActionID
}

// desiredLabels are the labels the task wants of its worker: its trigger's, as v1 lets them
// replace the version's, else the version's.
func (t *CreateTaskOpts) desiredLabels() ([]byte, error) {
	var trigger []DesiredLabel

	if len(t.DesiredWorkerLabels) > 0 {
		if err := json.Unmarshal(t.DesiredWorkerLabels, &trigger); err != nil {
			return nil, fmt.Errorf("task %s: could not read its desired worker labels: %w", t.Config.Name, err)
		}
	}

	if len(trigger) > 0 {
		return t.DesiredWorkerLabels, nil
	}

	if len(t.Config.DesiredLabels) == 0 {
		return nil, nil
	}

	return json.Marshal(t.Config.DesiredLabels)
}

func (t *CreateTaskOpts) priority() int32 {
	if t.Priority != nil {
		return *t.Priority
	}

	return t.Config.Priority
}

type FinalizeTaskOpts struct {
	TaskID       uuid.UUID
	Status       TaskFinalStatus
	Payload      []byte
	ErrorMessage *string
	IsDurable    bool
	// Waiter is the durable log entry waiting on the task, satisfied in the same batch.
	Waiter *Waiter
	// Attempt, when the worker named one, must be the task's current attempt.
	Attempt *int32
	// StartedAt is set when the worker's start report has not been written yet (it arrived just
	// ahead of this one and was held back for it): TASK_STARTED is appended in this batch,
	// ahead of the final event.
	StartedAt *time.Time
	// DeliveredBy is the caller's process when it holds the waiting task's durable stream and
	// delivers the satisfied entry itself; nil hands the delivery to the scheduler to route.
	DeliveredBy *uuid.UUID
	// FromWorker is set for a worker's report, which applies only to a task that is assigned to a
	// worker (workerStatuses). Without it the task is finalized in whatever status it is in.
	FromWorker bool
	// Reason is the final event's; empty for a worker's report
	Reason string
	// RetryAfter is the delay a failed attempt's worker asked for its retry (FailTask), in place of
	// the version's backoff
	RetryAfter *time.Duration
	// StepErrors: a failed DAG run's (ReportHeader)
	StepErrors map[string]string
}

// TaskInfo routes a worker's event for a task, and is what a child spawned through the trigger
// RPCs takes from its parent.
type TaskInfo struct {
	Namespace          string
	RootTaskID         uuid.UUID
	AdditionalMetadata []byte
	Attempt            int32
	IsDurable          bool
	// IsDAG: a DAG run, whose live steps are cancelled with it
	IsDAG       bool
	VersionName string
	// ActionID names the task as the SDKs know it, with VersionName (TaskName)
	ActionID string
	Waiter   *Waiter
	// durable tasks: the current invocation and the last node of its log
	InvocationCount int32
	LatestNodeID    int64
	// WorkerID and WorkerProcessID are the assigned worker and the process holding its stream
	WorkerID        *uuid.UUID
	WorkerProcessID *uuid.UUID
}

// RunLookup is what a run subscription or GetRunDetails learns about a run: where its events are
// (its namespace, hence its partition, and the chunks of its topic) and its state.
type RunLookup struct {
	ID          uuid.UUID
	Namespace   string
	DisplayName string
	// ActionID names the task as the SDKs know it, with DisplayName (TaskName): the active row's
	// snapshot while the run is live, empty once it is final (the finalized row does not copy it;
	// read the TASK_CREATED header)
	ActionID string
	// Status is the row's status as the view spells it (v2_run_active_status while live, v2_run_final_status
	// once final).
	Status string
	// CreatedEventID is the TASK_CREATED event, in the first of Chunks; its header carries the
	// additional metadata and its body the input.
	CreatedEventID int64
	// Chunks are the chunks the run's topic was written to, in order. An event is read from them by
	// primary key (ReadEvent), the ones it may be in tried in turn.
	Chunks []int64
	// RetryCount counts the attempts before the current one, retries and replays alike
	RetryCount int32
	// StartedAt is nil until the run starts, FinishedAt until it is final
	StartedAt, FinishedAt *time.Time
	// Final is nil while the run is live.
	Final *FinalRun
}

// FinalRun is a finalized run as its row has it. The body of the final event (a completed run's
// output) is not on the row: ReadEvent reads it by primary key, in the last chunk or the one before
// it (its writer may have held the previous chunk across a roll).
type FinalRun struct {
	Status       TaskFinalStatus
	ErrorMessage *string
	EventID      int64
}

// finalEventKinds is the lifecycle event that carries each final status.
var finalEventKinds = map[TaskFinalStatus]EventKind{
	TaskFinalStatusCompleted: EventKindTaskCompleted,
	TaskFinalStatusFailed:    EventKindTaskFailed,
	TaskFinalStatusCancelled: EventKindTaskCancelled,
}

func nullTimestamptz(t *time.Time) pgtype.Timestamptz {
	if t == nil {
		return pgtype.Timestamptz{}
	}

	return pgtype.Timestamptz{Time: *t, Valid: true}
}

// run sends a batch whose only reads are its events, reads them back, closes the pipeline and
// publishes the wake-up once the batch has committed: on its own, or as the last statements of tx
// when the caller opened one.
func (r *viewController) run(ctx context.Context, p *Pipeline, w *wakeup, tx pgx.Tx) error {
	var db sqlcv2.DBTX = r.pool

	if tx != nil {
		db = tx
	}

	if err := p.Send(ctx, db); err != nil {
		return err
	}

	readErr := w.read()

	if err := p.Close(); err != nil {
		return err
	}

	if tx != nil {
		if err := tx.Commit(ctx); err != nil {
			return err
		}
	}

	if readErr != nil {
		// committed, but the events could not be read back: the scheduler's tail finds them
		r.l.Error().Err(readErr).Msg("v2 ingest: batch committed but its events could not be read back")
		return nil
	}

	w.publish(ctx)

	return nil
}

func (r *viewController) CreateTasks(ctx context.Context, tenantID uuid.UUID, namespace string, events []*UserEvent, tasks []CreateTaskOpts) ([]IdempotencyCollision, error) {
	if len(events) == 0 && len(tasks) == 0 {
		return nil, errors.New("nothing to create")
	}

	return r.createTasks(ctx, tenantID, namespace, events, nil, tasks)
}

func (r *viewController) SpawnDurable(ctx context.Context, tenantID uuid.UUID, namespace string, parent DurableSpawn, tasks []CreateTaskOpts) error {
	if len(tasks) == 0 {
		return errors.New("nothing to spawn")
	}

	_, err := r.createTasks(ctx, tenantID, namespace, nil, &parent, tasks)

	return err
}

const internalIdempotencyKeyPrefix = "hatchet_internal_"

// eventMetadata is v1's TriggeredByEvent.ToMetadata (pkg/repository/trigger.go): the additional
// metadata of a run an event triggered carries hatchet__event_id and hatchet__event_key; every
// other hatchet__ key is dropped, except the two source keys a replayed event carries.
func eventMetadata(additionalMetadata []byte, ev *UserEvent) []byte {
	orig := make(map[string]any)

	if len(additionalMetadata) > 0 {
		_ = json.Unmarshal(additionalMetadata, &orig)
	}

	res := make(map[string]any, len(orig)+2)

	for k, v := range orig {
		if !strings.HasPrefix(k, "hatchet__") {
			res[k] = v
		}
	}

	res[constants.EventIDKey.String()] = ev.ID.String()
	res[constants.EventKeyKey.String()] = ev.Key

	for _, k := range []string{"hatchet__source_workflow_run_id", "hatchet__source_step_run_id"} {
		if v, ok := orig[k]; ok {
			res[k] = v
		}
	}

	out, err := json.Marshal(res)

	if err != nil {
		return additionalMetadata
	}

	return out
}

// evalIdempotencyKey is v1's (pkg/repository/trigger.go): the version's CEL expression over the
// task's input and additional metadata, in the environment idempotency keys get (no run id yet).
func (r *viewController) evalIdempotencyKey(t *CreateTaskOpts) (string, error) {
	inputData := make(map[string]any)

	if len(t.Input) > 0 {
		if err := json.Unmarshal(t.Input, &inputData); err != nil {
			return "", fmt.Errorf("%w: could not unmarshal input: %w", ErrIdempotencyKeyExpression, err)
		}
	}

	additionalMetadata := make(map[string]any)

	if len(t.AdditionalMetadata) > 0 {
		if err := json.Unmarshal(t.AdditionalMetadata, &additionalMetadata); err != nil {
			return "", fmt.Errorf("%w: could not unmarshal additional metadata: %w", ErrIdempotencyKeyExpression, err)
		}
	}

	key, err := r.celParser.ParseAndEvalIdempotencyKey(
		t.Config.Idempotency.KeyExpression,
		cel.NewInput(
			cel.WithInput(inputData),
			cel.WithAdditionalMetadata(additionalMetadata),
		),
	)

	if err != nil {
		return "", fmt.Errorf("%w %q: %w", ErrIdempotencyKeyExpression, t.Config.Idempotency.KeyExpression, err)
	}

	if strings.HasPrefix(key, internalIdempotencyKeyPrefix) {
		return "", fmt.Errorf("%w: idempotency key %q uses reserved prefix %q", ErrIdempotencyKeyExpression, key, internalIdempotencyKeyPrefix)
	}

	return key, nil
}

// idempotencyExpiry is when a claim lapses: the version's TTL from now under both methods (STATUS
// releases the key earlier, at the final status; the TTL caps it, as v1), never for a STATUS
// version without one.
func idempotencyExpiry(ttl *time.Duration, now time.Time) pgtype.Timestamptz {
	if ttl == nil {
		return pgtype.Timestamptz{InfinityModifier: pgtype.Infinity, Valid: true}
	}

	return pgtype.Timestamptz{Time: now.Add(*ttl), Valid: true}
}

// expiresLater reports whether a comes after b (infinity after everything finite).
func expiresLater(a, b pgtype.Timestamptz) bool {
	if a.InfinityModifier != b.InfinityModifier {
		return a.InfinityModifier == pgtype.Infinity
	}

	return a.Time.After(b.Time)
}

// childSpawnKeyTTL bounds a child's spawn key claim: the lost-response window of a spawn, in which
// an SDK repeats a trigger it got no answer to (v1 found the child on the run tables for as long
// as they kept it). A durable parent that spawns again days later is answered from its own log
// (dispatcher/v2/durable.go), not from the key. Past the TTL a repeated indexed spawn under a
// still-active parent creates a second child, as the run-views review accepted.
const childSpawnKeyTTL = 24 * time.Hour

// childClaimKey is the v2_idempotency_key row a child's spawn claims under its parent. It lives in
// the reserved internal key space (internalIdempotencyKeyPrefix, which evalIdempotencyKey refuses to
// a user expression), so a user's key can never answer a spawn; a spawn key too long for the claim
// column (hatchet_key, 1024 bytes) is replaced by its SHA-256.
func childClaimKey(parentID uuid.UUID, spawnKey string) string {
	key := internalIdempotencyKeyPrefix + "spawn/" + parentID.String() + "/" + spawnKey

	if len(key) > 1024 {
		sum := sha256.Sum256([]byte(spawnKey))
		key = internalIdempotencyKeyPrefix + "spawn/" + parentID.String() + "/sha256:" + hex.EncodeToString(sum[:])
	}

	return key
}

// claimIdempotencyKeys is the first round trip of a keyed batch. The spawn keys (childClaimKey) go
// first: a child the parent already has is answered whatever its version's idempotency key says,
// and never competes for that key. The versions' idempotency keys are then claimed by the
// survivors alone, so a collision never names a task of the batch that is not created; a survivor
// that loses its idempotency key is not created and gives its spawn key back
// (ReleaseIdempotencyKeyClaims), so no key names a run that does not exist. Two statements only
// when a batch carries both kinds of key.
func (r *viewController) claimIdempotencyKeys(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, namespace string, tasks []CreateTaskOpts, now time.Time) ([]CreateTaskOpts, []IdempotencyCollision, error) {
	winners := tasks

	var collisions []IdempotencyCollision

	if slices.ContainsFunc(winners, func(t CreateTaskOpts) bool { return t.childKey != nil }) {
		var (
			cs  []IdempotencyCollision
			err error
		)

		winners, cs, err = r.claimKeys(ctx, tx, tenantID, namespace, winners, func(t *CreateTaskOpts) (string, pgtype.Timestamptz, bool) {
			if t.childKey == nil {
				return "", pgtype.Timestamptz{}, false
			}

			return *t.childKey, pgtype.Timestamptz{Time: now.Add(childSpawnKeyTTL), Valid: true}, true
		}, true)

		if err != nil {
			return nil, nil, err
		}

		collisions = append(collisions, cs...)
	}

	if slices.ContainsFunc(winners, func(t CreateTaskOpts) bool { return t.idempotencyKey != nil }) {
		before := winners

		var (
			cs  []IdempotencyCollision
			err error
		)

		winners, cs, err = r.claimKeys(ctx, tx, tenantID, namespace, winners, func(t *CreateTaskOpts) (string, pgtype.Timestamptz, bool) {
			if t.idempotencyKey == nil {
				return "", pgtype.Timestamptz{}, false
			}

			return *t.idempotencyKey, idempotencyExpiry(t.Config.Idempotency.KeyTTL, now), true
		}, false)

		if err != nil {
			return nil, nil, err
		}

		collisions = append(collisions, cs...)

		created := make(map[uuid.UUID]bool, len(winners))

		for _, t := range winners {
			created[t.ID] = true
		}

		release := sqlcv2.ReleaseIdempotencyKeyClaimsParams{TenantID: tenantID, Namespace: namespace}

		for _, t := range before {
			if !created[t.ID] && t.childKey != nil {
				release.Keys = append(release.Keys, *t.childKey)
				release.TaskIds = append(release.TaskIds, t.ID)
			}
		}

		if len(release.Keys) > 0 {
			if err := r.queries.ReleaseIdempotencyKeyClaims(ctx, tx, release); err != nil {
				return nil, nil, fmt.Errorf("could not release idempotency keys: %w", err)
			}
		}
	}

	return winners, collisions, nil
}

// claimKeys claims one key per task (keyOf; a task without one passes) in one ClaimIdempotencyKeys
// and returns the tasks that hold theirs and a collision for each task that lost (child marks a
// spawn key's). Two tasks of the batch asking for one key are one claim, for the one whose claim
// expires later; the other collides with it.
func (r *viewController) claimKeys(ctx context.Context, tx pgx.Tx, tenantID uuid.UUID, namespace string, tasks []CreateTaskOpts, keyOf func(*CreateTaskOpts) (string, pgtype.Timestamptz, bool), child bool) ([]CreateTaskOpts, []IdempotencyCollision, error) {
	type candidate struct {
		task      *CreateTaskOpts
		expiresAt pgtype.Timestamptz
	}

	candidates := make(map[string]*candidate)
	keys := make([]string, 0)

	for i := range tasks {
		t := &tasks[i]
		key, expiresAt, ok := keyOf(t)

		if !ok {
			continue
		}

		if c, asked := candidates[key]; !asked {
			candidates[key] = &candidate{task: t, expiresAt: expiresAt}
			keys = append(keys, key)
		} else if expiresLater(expiresAt, c.expiresAt) {
			c.task, c.expiresAt = t, expiresAt
		}
	}

	sort.Strings(keys)

	params := sqlcv2.ClaimIdempotencyKeysParams{TenantID: tenantID, Namespace: namespace}

	for _, key := range keys {
		c := candidates[key]
		params.Keys = append(params.Keys, key)
		params.ExpiresAts = append(params.ExpiresAts, c.expiresAt)
		params.TaskIds = append(params.TaskIds, c.task.ID)
	}

	rows, err := r.queries.ClaimIdempotencyKeys(ctx, tx, params)

	if err != nil {
		return nil, nil, fmt.Errorf("could not claim idempotency keys: %w", err)
	}

	holders := make(map[string]uuid.UUID, len(rows))

	for _, row := range rows {
		if row.ClaimedByTaskID != nil {
			holders[row.Key] = *row.ClaimedByTaskID
		}
	}

	winners := make([]CreateTaskOpts, 0, len(tasks))

	var collisions []IdempotencyCollision

	for i := range tasks {
		t := &tasks[i]
		key, _, ok := keyOf(t)

		if !ok {
			winners = append(winners, *t)
			continue
		}

		holder, ok := holders[key]

		if !ok {
			return nil, nil, fmt.Errorf("idempotency key %q was neither claimed nor held", key)
		}

		if holder == t.ID {
			winners = append(winners, *t)
		} else {
			collisions = append(collisions, IdempotencyCollision{Key: key, TaskID: t.ID, ExistingTaskID: holder, ChildSpawn: child})
		}
	}

	return winners, collisions, nil
}

func (r *viewController) createTasks(ctx context.Context, tenantID uuid.UUID, namespace string, events []*UserEvent, spawn *DurableSpawn, tasks []CreateTaskOpts) (collisions []IdempotencyCollision, err error) {
	for i := range tasks {
		if p := tasks[i].Priority; p != nil && (*p < 1 || *p > 3) {
			return nil, fmt.Errorf("%w, got %d", ErrInvalidPriority, *p)
		}
	}

	err = r.retryOnSealedChunk(ctx, func() error {
		collisions, err = r.createTasksInChunk(ctx, tenantID, namespace, events, spawn, tasks)
		return err
	})

	return collisions, err
}

func (r *viewController) createTasksInChunk(ctx context.Context, tenantID uuid.UUID, namespace string, events []*UserEvent, spawn *DurableSpawn, tasks []CreateTaskOpts) ([]IdempotencyCollision, error) {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-create-tasks")
	defer span.End()

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return nil, err
	}

	filtered, err := r.expressionKeys(ctx, tenantID, namespace, events)

	if err != nil {
		return nil, err
	}

	now := time.Now()
	keyed := 0

	// a run an event triggered carries the event in its metadata, as v1; injected before the
	// idempotency key is evaluated, as v1 evaluates it over the injected metadata
	byEvent := make(map[uuid.UUID]*UserEvent, len(events))

	for _, ev := range events {
		byEvent[ev.ID] = ev
	}

	for i := range tasks {
		t := &tasks[i]

		if t.TriggeringEventID != nil {
			if ev, ok := byEvent[*t.TriggeringEventID]; ok {
				t.AdditionalMetadata = eventMetadata(t.AdditionalMetadata, ev)
			}
		}

		if t.ChildSpawnKey != nil && t.ParentTaskID != nil {
			key := childClaimKey(*t.ParentTaskID, *t.ChildSpawnKey)
			t.childKey = &key
			keyed++
		}

		if t.Config.Idempotency == nil {
			continue
		}

		key, err := r.evalIdempotencyKey(t)

		if err != nil {
			return nil, err
		}

		t.idempotencyKey = &key
		keyed++
	}

	// a batch with keys to claim is an explicit transaction: the claim is its first round trip,
	// the events and the views its second
	var (
		tx         pgx.Tx
		collisions []IdempotencyCollision
	)

	if keyed > 0 {
		if tx, err = r.pool.Begin(ctx); err != nil {
			return nil, err
		}

		defer tx.Rollback(ctx) // nolint:errcheck

		if tasks, collisions, err = r.claimIdempotencyKeys(ctx, tx, tenantID, namespace, tasks, now); err != nil {
			return nil, err
		}

		// a durable spawn's ack has no place for a child that was not created: the spawn fails
		// whole, and the rollback gives the claims back. A collision with a sibling of the same
		// spawn names a run the rollback removes, so it is refused as such.
		if spawn != nil && len(collisions) > 0 {
			siblings := make(map[uuid.UUID]struct{}, len(tasks))

			for _, t := range tasks {
				siblings[t.ID] = struct{}{}
			}

			for _, c := range collisions {
				if _, ok := siblings[c.ExistingTaskID]; ok {
					return nil, fmt.Errorf("%w: %q", ErrIdempotencyKeyShared, c.Key)
				}
			}

			return nil, &IdempotencyCollisionError{Collisions: collisions}
		}
	}

	p := NewPipeline()
	w := r.newWakeup(tenantID, place)

	if spawn != nil {
		if spawn.StartedAt != nil {
			// the active row before the durable log row: the order every writer locks them in. A
			// worker's held start applies to an assigned task; a DAG run's start is the scheduler's,
			// on a run no worker holds (QUEUED).
			lock := sqlcv2.LockTaskParams{TenantID: tenantID, TaskID: spawn.TaskID, Attempt: nullInt4(spawn.Attempt)}

			if !spawn.DAG {
				lock.Statuses = workerStatuses
			}

			r.queries.LockTask(ctx, p.DB(), []sqlcv2.LockTaskParams{lock})
		}

		// the parent's log row: the current invocation, extending the log at its end. Locked before
		// any event of the parent's topic takes an id.
		r.queries.LockDurableTask(ctx, p.DB(), []sqlcv2.LockDurableTaskParams{{
			TenantID:        tenantID,
			TaskID:          spawn.TaskID,
			InvocationCount: spawn.InvocationCount,
			LatestNodeID:    tasks[0].NodeID - 1,
		}})

		if spawn.StartedAt != nil {
			appendStarted := r.appendTaskStarted

			if spawn.DAG {
				appendStarted = r.appendDAGRunStarted
			}

			if err := appendStarted(ctx, p, w, spawn.TaskID, spawn.Attempt, *spawn.StartedAt); err != nil {
				return nil, err
			}
		}
	}

	// the events ahead of the tasks they triggered: a reader of the log sees the cause first
	for _, event := range events {
		header := UserEventHeader{Namespace: namespace, Key: event.Key, AdditionalMetadata: event.AdditionalMetadata, TriggeringWebhookName: event.TriggeringWebhookName, Scope: event.Scope}

		if enumerables.HasKey(filtered, event.Key) && json.Valid(event.Payload) {
			header.Payload = event.Payload
		}

		if err := w.append(ctx, r.log, p, event.ID, EventKindUserEventReceived, header, event.Payload); err != nil {
			return nil, err
		}
	}

	for i := range tasks {
		t := &tasks[i]

		var entry *entryOf

		if spawn != nil {
			entry = &entryOf{TaskID: spawn.TaskID, InvocationCount: spawn.InvocationCount, DAG: spawn.DAG}
		}

		if err := r.queueTask(ctx, p, w, tenantID, namespace, place, now, t, entry); err != nil {
			return nil, err
		}

		if t.Final != nil && spawn != nil {
			// its entry is satisfied in the same batch; the scheduler routes it to the parent
			_, err := r.queueFinal(ctx, p, w, tenantID, place, FinalizeTaskOpts{
				TaskID:       t.ID,
				Status:       t.Final.Status,
				Payload:      t.Final.Payload,
				ErrorMessage: t.Final.Error,
				Reason:       "created_final",
				Waiter:       &Waiter{TaskID: spawn.TaskID, NodeID: t.NodeID, DAG: spawn.DAG},
			})

			if err != nil {
				return nil, err
			}
		}
	}

	telemetry.WithAttributes(span,
		telemetry.AttributeKV{Key: "v2.events", Value: len(events)},
		telemetry.AttributeKV{Key: "v2.tasks", Value: len(tasks)},
		telemetry.AttributeKV{Key: "v2.idempotency_collisions", Value: len(collisions)},
		telemetry.AttributeKV{Key: "v2.statements", Value: p.Len()},
	)

	if err := r.run(ctx, p, w, tx); err != nil {
		return nil, fmt.Errorf("could not create tasks: %w", err)
	}

	return collisions, nil
}

// entryOf is the task whose durable log a created task is an entry of: a durable parent's spawn,
// a DAG run's step among them.
type entryOf struct {
	TaskID          uuid.UUID
	InvocationCount int32
	DAG             bool
}

// queueTask queues a task's TASK_CREATED and its projections onto p.
func (r *viewController) queueTask(ctx context.Context, p *Pipeline, w *wakeup, tenantID uuid.UUID, namespace string, place Placement, now time.Time, t *CreateTaskOpts, entry *entryOf) error {
	labels, err := t.desiredLabels()

	if err != nil {
		return err
	}

	header := TaskCreatedHeader{
		Namespace:           namespace,
		TaskVersionID:       t.Config.ID,
		ActionID:            t.Config.ActionID,
		Queue:               t.queue(),
		Priority:            t.priority(),
		SlotType:            t.Config.SlotType(),
		Sticky:              t.Config.Sticky,
		DesiredWorker:       t.DesiredWorkerID,
		DesiredWorkerLabels: labels,
		RootTaskID:          t.RootTaskID,
		ParentTaskID:        t.ParentTaskID,
		ChildIndex:          t.ChildIndex,
		ChildKey:            t.ChildKey,
		AdditionalMetadata:  t.AdditionalMetadata,
		IdempotencyKey:      t.idempotencyKey,
		ExecutionTimeout:    t.Config.ExecutionTimeout,
		MaxReassignments:    t.Config.MaxReassignments,
	}

	if t.TriggeringEventID != nil {
		header.Trigger = &taskTrigger{EventID: *t.TriggeringEventID}
	}

	if t.replay != nil {
		header.Attempt = t.replay.attempt
		header.LatestNodeID = t.replay.latestNode
	}

	var (
		concurrency []TaskConcurrency
		limits      []TaskRateLimit
	)

	// a task created final is never queued, so it is in no group and consumes no limit
	if t.Final == nil {
		if concurrency, limits, err = evalPolicies(t); err != nil {
			return fmt.Errorf("task %s: %w", t.Config.Name, err)
		}
	}

	header.Concurrency, header.RateLimits = concurrency, limits

	if entry != nil {
		header.Waiter = &Waiter{TaskID: entry.TaskID, NodeID: t.NodeID, DAG: entry.DAG}

		created := DurableEntryHeader{NodeID: t.NodeID, InvocationCount: entry.InvocationCount, Kind: DurableEntryKindRun, TaskID: t.ID, Step: t.Config.StepReadableID, Key: t.EntryKey}

		created.DAG = entry.DAG

		if t.Final != nil {
			created.Skipped = t.Final.Skipped
		}

		if t.ChildKey != nil {
			created.SpawnKey = *t.ChildKey
		}

		if err := w.append(ctx, r.log, p, entry.TaskID, EventKindDurableEntryCreated, created, nil); err != nil {
			return err
		}

		r.queries.UpdateDurableTaskEntryCreated(ctx, p.DB(), []sqlcv2.UpdateDurableTaskEntryCreatedParams{{
			NodeID:        t.NodeID,
			EventSequence: place.EventSequence,
			ChunkID:       place.ChunkID,
			TaskID:        entry.TaskID,
		}})

		// the parent's TASK_COMPLETION wait on the child, registered by the DURABLE_ENTRY_CREATED
		// just appended: its pointer is that event, so it goes in before the child's TASK_CREATED
		// takes the next id
		r.queries.InsertWaitCondition(ctx, p.DB(), []sqlcv2.InsertWaitConditionParams{{
			TenantID:          tenantID,
			TenantNamespaceID: place.TenantNamespaceID,
			TaskID:            entry.TaskID,
			DurableNodeID:     t.NodeID,
			OrGroupID:         t.ID,
			ReadableDataKey:   t.Config.Name,
			WaitForTaskID:     t.ID,
			EventSequence:     place.EventSequence,
			ChunkID:           place.ChunkID,
		}})
	}

	if err := w.append(ctx, r.log, p, t.ID, EventKindTaskCreated, header, t.Input); err != nil {
		return err
	}

	r.queries.InsertActiveTask(ctx, p.DB(), []sqlcv2.InsertActiveTaskParams{{
		ID:                  t.ID,
		TenantID:            tenantID,
		TenantNamespaceID:   place.TenantNamespaceID,
		TaskVersionID:       t.Config.ID,
		RootTaskID:          t.RootTaskID,
		ParentTaskID:        t.ParentTaskID,
		ChildIndex:          nullInt4(t.ChildIndex),
		ChildKey:            nullTextPtr(t.ChildKey),
		DisplayName:         t.Config.Name,
		ActionID:            t.Config.ActionID,
		Queue:               t.queue(),
		Priority:            t.priority(),
		Sticky:              t.Config.Sticky,
		DesiredWorkerID:     t.DesiredWorkerID,
		DesiredWorkerLabels: labels,
		ScheduleTimeoutAt:   pgtype.Timestamptz{Time: now.Add(t.Config.ScheduleTimeout), Valid: true},
		TriggeringEventID:   t.TriggeringEventID,
		AdditionalMetadata:  t.AdditionalMetadata,
		IdempotencyKey:      nullTextPtr(t.idempotencyKey),
		RetryCount:          header.Attempt,
		EventSequence:       place.EventSequence,
		ChunkID:             place.ChunkID,
		ConcurrencyKeys:     concurrencyKeys(concurrency),
		ConcurrencyMaxRuns:  concurrencyMaxRuns(concurrency),
		RateLimitKeys:       rateLimitKeys(limits),
		RateLimitUnits:      rateLimitUnits(limits),
	}})

	if t.replay != nil {
		r.queries.MoveFinalRun(ctx, p.DB(), []sqlcv2.MoveFinalRunParams{{TaskID: t.ID, TenantID: tenantID, ChunkID: place.ChunkID, RetryCount: t.replay.attempt}})
	}

	for _, key := range []*string{t.idempotencyKey, t.childKey} {
		if key == nil {
			continue
		}

		// the key row's pointer is the TASK_CREATED that claimed it
		r.queries.UpdateIdempotencyKeyClaimed(ctx, p.DB(), []sqlcv2.UpdateIdempotencyKeyClaimedParams{{
			EventSequence: place.EventSequence,
			ChunkID:       place.ChunkID,
			TenantID:      tenantID,
			Namespace:     namespace,
			Key:           *key,
			TaskID:        t.ID,
		}})
	}

	if err := r.defineRateLimits(ctx, p, tenantID, namespace, place, limits); err != nil {
		return err
	}

	if t.replay != nil && t.Config.IsDurable() {
		r.queries.ReopenDurableTask(ctx, p.DB(), []sqlcv2.ReopenDurableTaskParams{{
			TaskID:            t.ID,
			TenantID:          tenantID,
			TenantNamespaceID: place.TenantNamespaceID,
			EventSequence:     place.EventSequence,
			ChunkIds:          append(slices.Clone(t.replay.chunks), place.ChunkID),
			InvocationCount:   t.replay.invocationCount,
			LatestNodeID:      t.replay.latestNode,
		}})
	} else if t.Config.IsDurable() {
		r.queries.InsertDurableTask(ctx, p.DB(), []sqlcv2.InsertDurableTaskParams{{
			TaskID:            t.ID,
			TenantID:          tenantID,
			TenantNamespaceID: place.TenantNamespaceID,
			EventSequence:     place.EventSequence,
			ChunkID:           place.ChunkID,
		}})
	}

	return nil
}

func (r *viewController) ReadInput(ctx context.Context, msg *DispatchMessage) ([]byte, error) {
	_, body, err := r.ReadEvent(ctx, msg.TenantNamespaceID, []int64{msg.CreatedChunkID}, msg.TaskID, msg.CreatedEventID)

	if err != nil {
		return nil, fmt.Errorf("could not read the input of task %s: %w", msg.TaskID, err)
	}

	return body, nil
}

func (r *viewController) ReadSatisfiedEntries(ctx context.Context, msgs []*DispatchMessage) ([]*SatisfiedEntry, error) {
	res, err := r.readSatisfiedEntries(ctx, msgs, true)

	// a chunk holding a satisfying task's final event has lost its Postgres copy (06-offload.md), so
	// the batch aborted: read the outputs one by one through ReadEvent, which goes to the object store
	if err != nil && isMissingTable(err) {
		res, err = r.readSatisfiedEntries(ctx, msgs, false)
	}

	return res, err
}

// readSatisfiedEntries reads the entries' invocations in one batch and, when inline, the satisfying
// tasks' outputs in the same batch from their chunk tables; otherwise each output through ReadEvent
// once the batch is read.
func (r *viewController) readSatisfiedEntries(ctx context.Context, msgs []*DispatchMessage, inline bool) ([]*SatisfiedEntry, error) {
	type queued struct {
		msg        *DispatchMessage
		invocation *sqlcv2.GetDurableInvocationBatchResults
		payload    *sqlcv2.GetEventPayloadBatchResults
	}

	p := NewPipeline()
	qs := make([]queued, 0, len(msgs))

	for _, msg := range msgs {
		q := queued{msg: msg, invocation: r.queries.GetDurableInvocation(ctx, p.DB(), []uuid.UUID{msg.TaskID})}

		if inline {
			q.payload = r.queries.GetEventPayload(ctx, p.Chunk(msg.SatisfiedChunkID), []sqlcv2.GetEventPayloadParams{{
				TenantNamespaceID: msg.TenantNamespaceID,
				TopicID:           msg.SatisfiedByTask,
				ID:                msg.SatisfiedEventID,
			}})
		}

		qs = append(qs, q)
	}

	if err := p.Send(ctx, r.pool); err != nil {
		return nil, err
	}

	res := make([]*SatisfiedEntry, 0, len(qs))
	cold := make([]*DispatchMessage, 0, len(qs))

	var readErr error

	for _, q := range qs {
		e := &SatisfiedEntry{
			Waiter:   Waiter{TaskID: q.msg.TaskID, NodeID: q.msg.NodeID, DAG: q.msg.SatisfiedDAG},
			TenantID: q.msg.TenantID,
			Status:   q.msg.SatisfiedStatus,
			Trace:    q.msg.Trace,
		}

		found := false

		q.invocation.QueryRow(func(_ int, row *sqlcv2.GetDurableInvocationRow, err error) {
			if err != nil {
				if !errors.Is(err, pgx.ErrNoRows) && readErr == nil {
					readErr = err
				}

				return
			}

			found = true
			e.InvocationCount = row.InvocationCount
		})

		if q.payload != nil {
			q.payload.QueryRow(func(_ int, row *sqlcv2.GetEventPayloadRow, err error) {
				if err == nil {
					e.Payload, err = BodyOf(row.Payload)
				}

				if err != nil && readErr == nil {
					readErr = fmt.Errorf("could not read the output of task %s: %w", q.msg.SatisfiedByTask, err)
				}
			})
		}

		// no durable log row: the waiting task is already final
		if found {
			res = append(res, e)
			cold = append(cold, q.msg)
		}
	}

	if err := p.Close(); err != nil {
		return nil, err
	}

	if readErr != nil {
		return nil, readErr
	}

	if inline {
		return res, nil
	}

	for i, msg := range cold {
		_, body, err := r.ReadEvent(ctx, msg.TenantNamespaceID, []int64{msg.SatisfiedChunkID}, msg.SatisfiedByTask, msg.SatisfiedEventID)

		if err != nil {
			return nil, fmt.Errorf("could not read the output of task %s: %w", msg.SatisfiedByTask, err)
		}

		res[i].Payload = body
	}

	return res, nil
}

func (r *viewController) StartTask(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, attempt *int32) error {
	return r.retryOnSealedChunk(ctx, func() error { return r.startTask(ctx, tenantID, namespace, taskID, attempt) })
}

func (r *viewController) startTask(ctx context.Context, tenantID uuid.UUID, namespace string, taskID uuid.UUID, attempt *int32) error {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-start-task")
	defer span.End()

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	p := NewPipeline()
	w := r.newWakeup(tenantID, place)

	// the active row, then the durable log row (a durable task's; nothing for a plain one): the
	// order every writer of a task's topic locks them in
	r.queries.LockTask(ctx, p.DB(), []sqlcv2.LockTaskParams{{TenantID: tenantID, TaskID: taskID, Statuses: workerStatuses, Attempt: nullInt4(attempt)}})
	r.queries.LockDurableTaskRow(ctx, p.DB(), []sqlcv2.LockDurableTaskRowParams{{TaskID: taskID, TenantID: tenantID}})

	if err := r.appendTaskStarted(ctx, p, w, taskID, attempt, time.Now()); err != nil {
		return err
	}

	// a refused lock (the task finished before its start was recorded, is not assigned, or the
	// attempt is not the worker's) comes back as is: IsTaskNotActive
	return r.run(ctx, p, w, nil)
}

// workerStatuses are the statuses in which a task is assigned to a worker. A worker's report
// applies only then: a task that is queued again, because Postgres lost its assignment in a crash,
// refuses the report of the worker that still runs it (V2T02).
var workerStatuses = []string{string(sqlcv2.V2RunActiveStatusASSIGNED), string(sqlcv2.V2RunActiveStatusRUNNING)}

// appendTaskStarted queues TASK_STARTED and its projection, for a task whose active row the batch has
// locked. A task has one start: both apply only while the row is ASSIGNED, so a start that is
// reported twice, or that a later request carries after it was written, adds nothing and the batch
// goes on. started_at is the time in the event's header.
func (r *viewController) appendTaskStarted(ctx context.Context, p *Pipeline, w *wakeup, taskID uuid.UUID, attempt *int32, at time.Time) error {
	if err := w.appendWhileAssigned(ctx, r.log, p, taskID, EventKindTaskStarted, ReportHeader{Attempt: attempt, At: at}, nil); err != nil {
		return err
	}

	r.queries.UpdateActiveTaskStarted(ctx, p.DB(), []sqlcv2.UpdateActiveTaskStartedParams{{
		StartedAt:     pgtype.Timestamptz{Time: at, Valid: true},
		EventSequence: w.place.EventSequence,
		ChunkID:       w.place.ChunkID,
		ID:            taskID,
	}})

	return nil
}

// appendDAGRunStarted queues a DAG run's TASK_STARTED and its projection, QUEUED to RUNNING, for a
// run whose active row the batch has locked: the scheduler writes it with the run's first steps.
func (r *viewController) appendDAGRunStarted(ctx context.Context, p *Pipeline, w *wakeup, taskID uuid.UUID, attempt *int32, at time.Time) error {
	if err := w.append(ctx, r.log, p, taskID, EventKindTaskStarted, ReportHeader{Attempt: attempt, At: at}, nil); err != nil {
		return err
	}

	r.queries.UpdateActiveDAGRunStarted(ctx, p.DB(), []sqlcv2.UpdateActiveDAGRunStartedParams{{
		StartedAt:     pgtype.Timestamptz{Time: at, Valid: true},
		EventSequence: w.place.EventSequence,
		ChunkID:       w.place.ChunkID,
		ID:            taskID,
	}})

	return nil
}

func (r *viewController) FinalizeTask(ctx context.Context, tenantID uuid.UUID, namespace string, opts FinalizeTaskOpts) (entry *SatisfiedEntry, err error) {
	err = r.retryOnSealedChunk(ctx, func() error {
		entry, err = r.finalizeTask(ctx, tenantID, namespace, opts)
		return err
	})

	return entry, err
}

func (r *viewController) finalizeTask(ctx context.Context, tenantID uuid.UUID, namespace string, opts FinalizeTaskOpts) (*SatisfiedEntry, error) {
	ctx, span := telemetry.NewSpan(ctx, "v2-ingest-finalize-task")
	defer span.End()

	// a NUL in the worker's error message is rejected by a text column and would fail the whole
	// batch (v1 strips it too since #5774)
	if opts.ErrorMessage != nil && strings.ContainsRune(*opts.ErrorMessage, 0) {
		msg := strings.ReplaceAll(*opts.ErrorMessage, "\x00", "")
		opts.ErrorMessage = &msg
	}

	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return nil, err
	}

	res, _, err := r.finalize(ctx, tenantID, place, opts)

	return res, err
}

// finalize writes the task's final event and its projections, and returns the rows it appended.
func (r *viewController) finalize(ctx context.Context, tenantID uuid.UUID, place Placement, opts FinalizeTaskOpts) (*SatisfiedEntry, []EventRow, error) {
	p := NewPipeline()
	w := r.newWakeup(tenantID, place)

	// a task is finalized once: a second attempt finds no active row and the batch fails whole.
	// The active row, then the task's own durable log row when it has one, then the waiter's.
	lock := sqlcv2.LockTaskParams{TenantID: tenantID, TaskID: opts.TaskID, Attempt: nullInt4(opts.Attempt)}

	if opts.FromWorker {
		lock.Statuses = workerStatuses
	}

	r.queries.LockTask(ctx, p.DB(), []sqlcv2.LockTaskParams{lock})

	satisfied, err := r.queueFinal(ctx, p, w, tenantID, place, opts)

	if err != nil {
		return nil, nil, err
	}

	if err := p.Send(ctx, r.pool); err != nil {
		return nil, nil, err
	}

	var res *SatisfiedEntry

	// in queue order: the events come before the satisfied update
	readErr := w.read()

	if satisfied != nil {
		satisfied.QueryRow(func(_ int, row *sqlcv2.UpdateDurableTaskEntrySatisfiedRow, err error) {
			if err != nil {
				// no row: the waiting task is already final and nobody is left to tell
				if !errors.Is(err, pgx.ErrNoRows) && readErr == nil {
					readErr = err
				}

				return
			}

			res = &SatisfiedEntry{
				Waiter:          *opts.Waiter,
				TenantID:        tenantID,
				InvocationCount: row.InvocationCount,
				SatisfiedOrder:  row.LatestSatisfiedOrder,
				Status:          string(opts.Status),
				Payload:         opts.Payload,
				Trace:           telemetry.GetCarrier(ctx),
			}
		})
	}

	if err := p.Close(); err != nil {
		// a refused lock (already final, not assigned, or not the worker's attempt) comes back as is: IsTaskNotActive
		return nil, nil, fmt.Errorf("could not finalize task %s: %w", opts.TaskID, err)
	}

	if readErr != nil {
		return nil, nil, fmt.Errorf("could not finalize task %s: %w", opts.TaskID, readErr)
	}

	rows := w.rows()

	w.publish(ctx)

	if opts.DeliveredBy == nil {
		// routed by the scheduler
		return nil, rows, nil
	}

	return res, rows, nil
}

// queueFinal queues the task's final event and its projections, after the caller's lock of the
// task's active row: the task's own durable log row, then the waiter's. It returns the waiter's
// satisfied update when there is a waiter.
func (r *viewController) queueFinal(ctx context.Context, p *Pipeline, w *wakeup, tenantID uuid.UUID, place Placement, opts FinalizeTaskOpts) (*sqlcv2.UpdateDurableTaskEntrySatisfiedBatchResults, error) {
	kind, ok := finalEventKinds[opts.Status]

	if !ok {
		return nil, fmt.Errorf("no event kind for final status %s", opts.Status)
	}

	r.queries.LockDurableTaskRow(ctx, p.DB(), []sqlcv2.LockDurableTaskRowParams{{TaskID: opts.TaskID, TenantID: tenantID}})

	if opts.StartedAt != nil {
		// the carried start, unless the task's start is already written. The row leaves with this
		// batch, so the start has no projection of its own: the finalized row takes started_at below.
		if err := w.appendWhileAssigned(ctx, r.log, p, opts.TaskID, EventKindTaskStarted, ReportHeader{Attempt: opts.Attempt, At: *opts.StartedAt}, nil); err != nil {
			return nil, err
		}
	}

	header := ReportHeader{Attempt: opts.Attempt, At: time.Now(), Reason: cmp.Or(opts.Reason, "worker_report"), Error: opts.ErrorMessage, StepErrors: opts.StepErrors}

	if opts.Waiter != nil {
		header.SatisfiedWaiter = &SatisfiedWaiter{Waiter: *opts.Waiter, DeliveredBy: opts.DeliveredBy}
	}

	if err := w.append(ctx, r.log, p, opts.TaskID, kind, header, opts.Payload); err != nil {
		return nil, err
	}

	// a key claimed under the STATUS method is released by the final status (v1's
	// ReleaseIdempotencyKeys): while the active row, which holds the key, is still there
	r.queries.ReleaseIdempotencyKey(ctx, p.DB(), []uuid.UUID{opts.TaskID})

	r.queries.FinalizeTask(ctx, p.DB(), []sqlcv2.FinalizeTaskParams{{
		ID:            opts.TaskID,
		Status:        sqlcv2.V2RunFinalStatus(opts.Status),
		StartedAt:     nullTimestamptz(opts.StartedAt),
		ErrorMessage:  nullTextPtr(opts.ErrorMessage),
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
	}})

	if opts.IsDurable {
		// the durable log row before its wait conditions: the order every writer locks them in
		r.queries.DeleteDurableTask(ctx, p.DB(), []uuid.UUID{opts.TaskID})
		r.queries.DeleteWaitConditionsForTask(ctx, p.DB(), []uuid.UUID{opts.TaskID})
	}

	if opts.Waiter == nil {
		return nil, nil
	}

	// The task's end satisfies the entry of the task that waits on it. Both events commit
	// together, so there is no state in which the child is final and the parent's entry is
	// not. The waiter's row is locked before its event takes an id, so two children ending at
	// once satisfy its entries in commit order. The entry references the task that satisfied
	// it; the body is copied for a DAG run only. A waiter that is already final (the dispatcher still holds
	// the waiter from the assignment) has no row: nothing is appended to its topic, so its
	// final event stays its last, and the update below finds no row.
	r.queries.LockDurableTaskRow(ctx, p.DB(), []sqlcv2.LockDurableTaskRowParams{{TaskID: opts.Waiter.TaskID, TenantID: tenantID}})

	entry := DurableEntryHeader{NodeID: opts.Waiter.NodeID, TaskID: opts.TaskID, Status: string(opts.Status), ChunkID: place.ChunkID, DAG: opts.Waiter.DAG}

	var body []byte

	if opts.Waiter.DAG {
		// a DAG run is moved on from its own topic alone: the step's output and error go with it
		entry.Error = opts.ErrorMessage
		body = opts.Payload
	}

	if err := w.appendWhileWaiting(ctx, r.log, p, opts.Waiter.TaskID, EventKindDurableEntrySatisfied, entry, body); err != nil {
		return nil, err
	}

	satisfied := r.queries.UpdateDurableTaskEntrySatisfied(ctx, p.DB(), []sqlcv2.UpdateDurableTaskEntrySatisfiedParams{{
		EventSequence: place.EventSequence,
		ChunkID:       place.ChunkID,
		TaskID:        opts.Waiter.TaskID,
	}})

	r.queries.DeleteWaitCondition(ctx, p.DB(), []sqlcv2.DeleteWaitConditionParams{{
		TaskID:        opts.Waiter.TaskID,
		DurableNodeID: opts.Waiter.NodeID,
		WaitForTaskID: opts.TaskID,
	}})

	return satisfied, nil
}

func (r *viewController) GetTaskInfo(ctx context.Context, tenantID, taskID uuid.UUID) (*TaskInfo, error) {
	row, err := r.queries.GetActiveTaskInfo(ctx, r.pool, sqlcv2.GetActiveTaskInfoParams{ID: taskID, TenantID: tenantID})

	if err != nil {
		return nil, err
	}

	info := &TaskInfo{
		Namespace:          row.Namespace,
		RootTaskID:         row.RootTaskID,
		AdditionalMetadata: row.AdditionalMetadata,
		Attempt:            row.Attempt,
		IsDurable:          row.IsDurable,
		IsDAG:              row.IsDag,
		VersionName:        row.VersionName,
		ActionID:           row.ActionID.String,
		InvocationCount:    row.InvocationCount.Int32,
		LatestNodeID:       row.LatestNodeID.Int64,
		WorkerID:           row.WorkerID,
		WorkerProcessID:    row.WorkerProcessID,
	}

	waiter, err := r.queries.GetTaskWaiter(ctx, r.pool, sqlcv2.GetTaskWaiterParams{WaitForTaskID: taskID, TenantID: tenantID})

	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}

	if err == nil && waiter.DurableNodeID.Valid {
		info.Waiter = &Waiter{TaskID: waiter.TaskID, NodeID: waiter.DurableNodeID.Int64, DAG: waiter.WaiterIsDag}
	}

	return info, nil
}

// SpawnKey is v1's identity of a child spawn under its parent (pkg/repository/ids.go,
// childSpawnKey): the key when the spawn named one, else the index in decimal.
func SpawnKey(childIndex int32, childKey *string) string {
	if childKey != nil {
		return *childKey
	}

	return strconv.Itoa(int(childIndex))
}

// FindChild is the child a parent spawned under spawnKey, read from the spawn key its creation
// claimed (childClaimKey) in the parent's namespace: the caller's when it has the parent's row,
// else the one the parent's own row names (a parent that has ended is on the finalized view).
// The trigger RPCs answer a repeated spawn from it before anything else is required of the
// request; two concurrent repeats are made one child by the claim in CreateTasks itself.
func (r *viewController) FindChild(ctx context.Context, tenantID, parentID uuid.UUID, spawnKey, namespace string) (uuid.UUID, bool, error) {
	if namespace == "" {
		parents, err := r.LookupRuns(ctx, tenantID, []uuid.UUID{parentID})

		if err != nil || len(parents) == 0 {
			return uuid.Nil, false, err
		}

		namespace = parents[0].Namespace
	}

	holder, err := r.queries.GetIdempotencyKeyHolder(ctx, r.pool, sqlcv2.GetIdempotencyKeyHolderParams{
		TenantID:  tenantID,
		Namespace: namespace,
		Key:       childClaimKey(parentID, spawnKey),
	})

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, false, nil
		}

		return uuid.Nil, false, err
	}

	if holder == nil {
		return uuid.Nil, false, nil
	}

	return *holder, true, nil
}

func timestamptzPtr(t pgtype.Timestamptz) *time.Time {
	if !t.Valid {
		return nil
	}

	return &t.Time
}

func (r *viewController) LookupRuns(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]*RunLookup, error) {
	rows, err := r.queries.ListRuns(ctx, r.pool, sqlcv2.ListRunsParams{TenantID: tenantID, Ids: ids})

	if err != nil {
		return nil, fmt.Errorf("could not look up runs: %w", err)
	}

	res := make([]*RunLookup, 0, len(rows))

	for _, row := range rows {
		run := &RunLookup{ID: row.ID, Namespace: row.Namespace, DisplayName: row.DisplayName, ActionID: row.ActionID.String, Status: row.Status, CreatedEventID: row.CreatedEventID, RetryCount: row.RetryCount}
		run.StartedAt, run.FinishedAt = timestamptzPtr(row.StartedAt), timestamptzPtr(row.FinishedAt)

		// every chunk of the ranges, in order; the ranges are canonical [lower, upper)
		for _, rg := range row.ChunkRanges {
			for c := rg.Lower.Int64; c < rg.Upper.Int64; c++ {
				run.Chunks = append(run.Chunks, c)
			}
		}

		if row.IsFinal {
			run.Final = &FinalRun{Status: TaskFinalStatus(row.Status), EventID: row.FinalizedEventID.Int64}

			if row.ErrorMessage.Valid {
				run.Final.ErrorMessage = &row.ErrorMessage.String
			}
		}

		res = append(res, run)
	}

	return res, nil
}

func (r *viewController) ReadEvent(ctx context.Context, tenantNamespaceID int64, chunkIDs []int64, topicID uuid.UUID, eventID int64) ([]byte, []byte, error) {
	// the chunks whose table is gone (dropped since the caller listed them) are read from the
	// object store once Postgres has been asked
	var cold []int64

	for _, chunkID := range chunkIDs {
		ev, err := r.queries.GetEvent(ctx, sqlcv2.ChunkDB(r.pool, chunkID), sqlcv2.GetEventParams{
			TenantNamespaceID: tenantNamespaceID,
			TopicID:           topicID,
			ID:                eventID,
		})

		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}

			if isMissingTable(err) {
				cold = append(cold, chunkID)
				continue
			}

			return nil, nil, fmt.Errorf("could not read event %d of topic %s: %w", eventID, topicID, err)
		}

		return splitFrame(ev.Payload)
	}

	for _, chunkID := range cold {
		ev, err := r.cold.ReadEvent(ctx, chunkID, tenantNamespaceID, topicID, eventID)

		if err != nil {
			if errors.Is(err, ErrChunkNotOffloaded) || errors.Is(err, ErrChunkExpired) || errors.Is(err, ErrNoObjectStore) {
				continue
			}

			return nil, nil, fmt.Errorf("could not read event %d of topic %s: %w", eventID, topicID, err)
		}

		if ev != nil {
			return splitFrame(ev.Payload)
		}
	}

	return nil, nil, fmt.Errorf("could not read event %d of topic %s: %w", eventID, topicID, pgx.ErrNoRows)
}

// splitFrame is a framed payload's header and body.
func splitFrame(payload []byte) ([]byte, []byte, error) {
	header, err := HeaderOf(payload)

	if err != nil {
		return nil, nil, err
	}

	body, err := BodyOf(payload)

	if err != nil {
		return nil, nil, err
	}

	return header, body, nil
}
