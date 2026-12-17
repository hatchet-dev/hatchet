package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// replayOf is where a replayed run left off: the chunks its topic was written to, its last
// invocation and durable log node, and the attempt it goes on with.
type replayOf struct {
	chunks          []int64
	invocationCount int32
	latestNode      int64
	attempt         int32
}

// ReplayRuns runs the tenant's finalized runs among ids again under their own ids, and returns
// those it replayed. A run gets a new TASK_CREATED with its original input and is queued on its
// next attempt; a DAG run starts over from its root steps. A DAG step is replayed as its DAG run.
// A step replayed alone keeps the outputs of the steps that are neither it nor after it. A durable
// task's log is kept: its next invocation replays it. Live runs are left alone.
func (r *viewController) ReplayRuns(ctx context.Context, tenantID uuid.UUID, ids []uuid.UUID) ([]uuid.UUID, error) {
	var replayed []uuid.UUID

	seen := make(map[uuid.UUID]bool, len(ids))

	for _, id := range ids {
		runID, ok, err := r.replayRun(ctx, tenantID, id, uuid.Nil, seen)

		if err != nil {
			return replayed, err
		}

		if ok {
			replayed = append(replayed, runID)
		}
	}

	return replayed, nil
}

// replayChunks are the chunks a replayed run's topic may hold events in: from its first to the
// partition's current one.
func replayChunks(place Placement, run *RunLookup) []int64 {
	var chunks []int64

	for chunk := run.Chunks[0]; chunk <= max(place.ChunkID, run.Chunks[len(run.Chunks)-1]); chunk++ {
		chunks = append(chunks, chunk)
	}

	return chunks
}

// observe moves where a replay goes on from past one of the run's events: the attempt after every
// one it was assigned on, its last invocation and its durable log's last node.
func (from *replayOf) observe(kind EventKind, header []byte) error {
	switch kind { // nolint: exhaustive // the events a replay goes on from
	case EventKindTaskAssigned:
		var h TaskAssignedHeader

		if err := json.Unmarshal(header, &h); err != nil {
			return err
		}

		from.invocationCount = max(from.invocationCount, h.InvocationCount)
		from.attempt = max(from.attempt, h.Attempt+1)
	case EventKindTaskCreated:
		var h TaskCreatedHeader

		if err := json.Unmarshal(header, &h); err != nil {
			return err
		}

		// a run that ended without being assigned goes on past the attempt it was created on
		from.attempt = max(from.attempt, h.Attempt+1)
	case EventKindDurableEntryCreated:
		var h DurableEntryHeader

		if err := json.Unmarshal(header, &h); err != nil {
			return err
		}

		from.latestNode = max(from.latestNode, h.NodeID)
	}

	return nil
}

// replayPoint is where a finalized run's replay goes on from, read from its topic.
func (r *viewController) replayPoint(ctx context.Context, tenantID uuid.UUID, run *RunLookup) (*replayOf, error) {
	place, err := r.partitions.Resolve(ctx, tenantID, run.Namespace)

	if err != nil {
		return nil, err
	}

	events, err := r.topicEvents(ctx, place, run)

	if err != nil {
		return nil, err
	}

	from := &replayOf{chunks: replayChunks(place, run)}

	for _, ev := range events {
		header, err := HeaderOf(ev.Payload)

		if err != nil {
			return nil, err
		}

		if err := from.observe(EventKind(ev.Kind), header); err != nil {
			return nil, err
		}
	}

	return from, nil
}

// replayRun replays the run; fromStep, for a DAG run, is the task of the step it is replayed from.
func (r *viewController) replayRun(ctx context.Context, tenantID, id, fromStep uuid.UUID, seen map[uuid.UUID]bool) (uuid.UUID, bool, error) {
	if seen[id] {
		return id, false, nil
	}

	seen[id] = true

	runs, err := r.LookupRuns(ctx, tenantID, []uuid.UUID{id})

	if err != nil || len(runs) == 0 {
		return id, false, err
	}

	run := runs[0]

	if run.Final == nil {
		return id, false, nil
	}

	place, err := r.partitions.Resolve(ctx, tenantID, run.Namespace)

	if err != nil {
		return id, false, err
	}

	events, err := r.topicEvents(ctx, place, run)

	if err != nil {
		return id, false, err
	}

	var (
		created TaskCreatedHeader
		input   []byte
		from    = &replayOf{}
		// the DAG steps of the run's latest run, by node
		steps = make(map[int64]*keptStep)
	)

	from.chunks = replayChunks(place, run)

	for _, ev := range events {
		header, err := HeaderOf(ev.Payload)

		if err != nil {
			return id, false, err
		}

		if err := from.observe(EventKind(ev.Kind), header); err != nil {
			return id, false, err
		}

		switch EventKind(ev.Kind) { // nolint: exhaustive // the events that rebuild a run; the rest are no part of it
		case EventKindTaskCreated:
			created = TaskCreatedHeader{}

			if err := json.Unmarshal(header, &created); err != nil {
				return id, false, err
			}

			if input, err = BodyOf(ev.Payload); err != nil {
				return id, false, err
			}

			clear(steps)
		case EventKindDurableEntryCreated:
			var h DurableEntryHeader

			if err := json.Unmarshal(header, &h); err != nil {
				return id, false, err
			}

			if h.DAG && h.Kind != DurableEntryKindWait {
				steps[h.NodeID] = &keptStep{entry: h}
			}
		case EventKindDurableEntrySatisfied:
			var h DurableEntryHeader

			if err := json.Unmarshal(header, &h); err != nil {
				return id, false, err
			}

			if step, ok := steps[h.NodeID]; ok && h.DAG {
				step.satisfied = &h

				if step.body, err = BodyOf(ev.Payload); err != nil {
					return id, false, err
				}
			}
		}
	}

	if created.Waiter != nil && created.Waiter.DAG {
		return r.replayRun(ctx, tenantID, created.Waiter.TaskID, id, seen)
	}

	cfg, err := r.configs.Get(ctx, created.TaskVersionID)

	if err != nil {
		return id, false, fmt.Errorf("could not read the version of %s: %w", id, err)
	}

	var kept []*keptStep

	if cfg.IsDAG() {
		// a step of an earlier run of it is replayed as the whole run
		for _, step := range steps {
			if step.entry.TaskID == fromStep {
				kept = keptSteps(cfg, step.entry.Step, steps)
				from.latestNode += int64(len(kept))
			}
		}
	}

	t := &CreateTaskOpts{
		ID:                  id,
		Config:              cfg,
		Input:               input,
		RootTaskID:          created.RootTaskID,
		ParentTaskID:        created.ParentTaskID,
		ChildIndex:          created.ChildIndex,
		ChildKey:            created.ChildKey,
		AdditionalMetadata:  created.AdditionalMetadata,
		DesiredWorkerID:     created.DesiredWorker,
		DesiredWorkerLabels: created.DesiredWorkerLabels,
		Priority:            &created.Priority,
		replay:              from,
	}

	if created.Trigger != nil {
		t.TriggeringEventID = &created.Trigger.EventID
	}

	now := time.Now()
	op := &writeOp{locks: locks{finals: []uuid.UUID{id}}}

	op.guard = func(s *lockedRows) error {
		return s.replay(id, from.attempt)
	}

	op.queue = func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		if err := r.queueTask(ctx, p, w, tenantID, run.Namespace, place, now, t, nil); err != nil {
			return err
		}

		// the kept steps' entries go on the new run, after its TASK_CREATED, under the nodes the log
		// view was reopened up to
		for i, step := range kept {
			node := from.latestNode - int64(len(kept)) + int64(i) + 1
			createdEntry, satisfiedEntry := step.entry, *step.satisfied
			createdEntry.NodeID, satisfiedEntry.NodeID = node, node
			createdEntry.Kept = true

			if err := w.append(ctx, r.log, p, id, EventKindDurableEntryCreated, createdEntry, nil); err != nil {
				return err
			}

			if err := w.append(ctx, r.log, p, id, EventKindDurableEntrySatisfied, satisfiedEntry, step.body); err != nil {
				return err
			}
		}

		if len(kept) > 0 {
			r.queries.MarkDAGRunStepEnded(ctx, p.DB(), []sqlcv2.MarkDAGRunStepEndedParams{{ID: id, At: pgtype.Timestamptz{Time: now, Valid: true}}})
		}

		return nil
	}

	if err := r.one(ctx, tenantID, place, op); err != nil {
		if IsTaskNotFinal(err) {
			return id, false, nil
		}

		return id, false, fmt.Errorf("could not replay %s: %w", id, err)
	}

	return id, true, nil
}

// keptStep is a DAG step's entry, as a replay from another step carries it over.
type keptStep struct {
	entry     DurableEntryHeader
	satisfied *DurableEntryHeader
	body      []byte
}

// keptSteps are the steps a replay from fromStep keeps: those that completed and are neither
// fromStep nor after it. The on-failure step runs again if the run fails again.
func keptSteps(cfg *TaskConfig, fromStep string, steps map[int64]*keptStep) []*keptStep {
	rerun := map[string]bool{fromStep: true}

	for marked := true; marked; {
		marked = false

		for _, step := range cfg.Steps {
			if !rerun[step.StepReadableID] && slices.ContainsFunc(step.Parents, func(parent string) bool { return rerun[parent] }) {
				rerun[step.StepReadableID], marked = true, true
			}
		}
	}

	inOrder := enumerables.Map(slices.Sorted(maps.Keys(steps)), func(node int64) *keptStep { return steps[node] })

	return enumerables.Filter(inOrder, func(step *keptStep) bool {
		completed := step.satisfied != nil && step.satisfied.Status == string(TaskFinalStatusCompleted)
		onFailure := cfg.OnFailure != nil && step.entry.Step == cfg.OnFailure.StepReadableID

		return completed && !onFailure && !rerun[step.entry.Step]
	})
}

// topicEvents reads every event of a run's topic, in order: from the chunk of its first event to
// the partition's current one, since the run's row does not track the chunks its durable log
// entries were written to.
func (r *viewController) topicEvents(ctx context.Context, place Placement, run *RunLookup) ([]*sqlcv2.ListTopicEventsRow, error) {
	var out []*sqlcv2.ListTopicEventsRow

	for chunk := run.Chunks[0]; chunk <= max(place.ChunkID, run.Chunks[len(run.Chunks)-1]); chunk++ {
		rows, err := r.queries.ListTopicEvents(ctx, sqlcv2.ChunkDB(r.pool, chunk), sqlcv2.ListTopicEventsParams{TenantNamespaceID: place.TenantNamespaceID, TopicID: run.ID})

		if err != nil {
			if !isMissingTable(err) {
				return nil, err
			}

			// the chunk's Postgres copy is gone (06-offload.md): its events are in the object store
			if rows, err = r.coldTopicEvents(ctx, chunk, place.TenantNamespaceID, run.ID); err != nil {
				return nil, err
			}
		}

		out = append(out, rows...)
	}

	return out, nil
}

// DurableLogEntry is an entry of a durable task's log as a replaying invocation resolves it.
type DurableLogEntry struct {
	NodeID int64
	Kind   string
	// ChildID is a spawned run's id, Conditions a wait's
	ChildID    uuid.UUID
	Conditions []WaitCondition
	// Key is the entry's key (RunEntryKey, WaitEntryKey, MemoEntryKey), empty for an entry written
	// before entries had one; SpawnKey a spawn's child key
	Key, SpawnKey string
	// DAG: a DAG run's step; Step is its readable id, Skipped: it was created skipped
	DAG     bool
	Step    string
	Skipped bool
	// Superseded: the entry was written before the run was last replayed
	Superseded bool
	Satisfied  bool
	// Status and Payload are a satisfied entry's: the result the worker gets, or its error
	Status  string
	Payload []byte
}

// ReadDurableLog reads a durable task's log, by node. A node registered again (a wait re-armed by
// a replay) keeps its latest conditions.
func (r *viewController) ReadDurableLog(ctx context.Context, tenantID, taskID uuid.UUID) (map[int64]*DurableLogEntry, error) {
	runs, err := r.LookupRuns(ctx, tenantID, []uuid.UUID{taskID})

	if err != nil {
		return nil, err
	}

	if len(runs) == 0 {
		return nil, fmt.Errorf("task %s not found", taskID)
	}

	place, err := r.partitions.Resolve(ctx, tenantID, runs[0].Namespace)

	if err != nil {
		return nil, err
	}

	events, err := r.topicEvents(ctx, place, runs[0])

	if err != nil {
		return nil, err
	}

	entries := make(map[int64]*DurableLogEntry)

	// a replay appends the run's TASK_CREATED again: what came before belongs to earlier runs
	var created int
	runOf := make(map[int64]int)

	for _, ev := range events {
		kind := EventKind(ev.Kind)

		if kind == EventKindTaskCreated {
			created++
		}

		if kind != EventKindDurableEntryCreated && kind != EventKindDurableEntrySatisfied {
			continue
		}

		header, err := HeaderOf(ev.Payload)

		if err != nil {
			return nil, err
		}

		var h DurableEntryHeader

		if err := json.Unmarshal(header, &h); err != nil {
			return nil, err
		}

		if kind == EventKindDurableEntryCreated {
			e, ok := entries[h.NodeID]

			if !ok {
				e = &DurableLogEntry{NodeID: h.NodeID}
				entries[h.NodeID] = e
			}

			e.Kind, e.Conditions, e.Key, e.SpawnKey, e.DAG, e.Step, e.Skipped = h.Kind, h.Conditions, h.Key, h.SpawnKey, h.DAG, h.Step, h.Skipped
			runOf[h.NodeID] = created

			if e.Kind == DurableEntryKindRun {
				e.ChildID = h.TaskID
			}

			continue
		}

		e, ok := entries[h.NodeID]

		if !ok {
			continue
		}

		e.Satisfied, e.Status = true, h.Status

		if e.Payload, err = BodyOf(ev.Payload); err != nil {
			return nil, err
		}

		// a DAG step's entry carries its output, and the error of one that failed
		if e.DAG && h.Error != nil {
			e.Payload = []byte(*h.Error)
		}

		// any other child's result is its own final event
		if e.Kind == DurableEntryKindRun && !e.DAG {
			if e.Payload, err = r.finalBody(ctx, tenantID, e.ChildID); err != nil {
				return nil, err
			}
		}
	}

	for node, e := range entries {
		e.Superseded = runOf[node] < created
	}

	return entries, nil
}

func (r *viewController) finalBody(ctx context.Context, tenantID, runID uuid.UUID) ([]byte, error) {
	runs, err := r.LookupRuns(ctx, tenantID, []uuid.UUID{runID})

	if err != nil || len(runs) == 0 || runs[0].Final == nil {
		return nil, err
	}

	place, err := r.partitions.Resolve(ctx, tenantID, runs[0].Namespace)

	if err != nil {
		return nil, err
	}

	chunks := slices.Clone(runs[0].Chunks)
	slices.Reverse(chunks)

	_, body, err := r.ReadEvent(ctx, place.TenantNamespaceID, chunks, runID, runs[0].Final.EventID)

	return body, err
}

// ReadRunInput reads the input a run was created with.
func (r *viewController) ReadRunInput(ctx context.Context, tenantID, runID uuid.UUID) ([]byte, error) {
	runs, err := r.LookupRuns(ctx, tenantID, []uuid.UUID{runID})

	if err != nil {
		return nil, err
	}

	if len(runs) == 0 {
		return nil, fmt.Errorf("run %s not found", runID)
	}

	place, err := r.partitions.Resolve(ctx, tenantID, runs[0].Namespace)

	if err != nil {
		return nil, err
	}

	_, input, err := r.ReadEvent(ctx, place.TenantNamespaceID, runs[0].Chunks, runID, runs[0].CreatedEventID)

	return input, err
}
