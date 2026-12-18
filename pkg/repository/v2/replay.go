package v2

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// replayOf is where a replayed run left off: the chunks its topic was written to, its last
// invocation and durable log node, how many of its entries were satisfied, the attempt it goes on
// with, and the point its new generation's log goes on from.
type replayOf struct {
	chunks          []int64
	invocationCount int32
	latestNode      int64
	satisfied       int64
	attempt         int32
	// generation is how many TASK_CREATED the topic holds: the generation being replayed
	generation int32
	point      ReplayPoint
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
		runID, ok, err := r.replayRun(ctx, tenantID, id, uuid.Nil, seen, nil, 0)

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

		// the log row's invocation_count moves by one per assignment (durableInvoke) and is
		// reopened to this on a replay, so it is the number of assignments the topic holds; the
		// header's count is the scheduler's, which starts over at a replay's TASK_CREATED, and an
		// invocation number is never reused across generations this way (the entries carry the
		// row's, DurableEntryHeader.InvocationCount)
		from.invocationCount++
		from.attempt = max(from.attempt, h.Attempt+1)
	case EventKindTaskCreated:
		var h TaskCreatedHeader

		if err := json.Unmarshal(header, &h); err != nil {
			return err
		}

		from.generation++

		// a run that ended without being assigned goes on past the attempt it was created on
		from.attempt = max(from.attempt, h.Attempt+1)
	case EventKindDurableEntryCreated:
		var h DurableEntryHeader

		if err := json.Unmarshal(header, &h); err != nil {
			return err
		}

		from.latestNode = max(from.latestNode, h.NodeID)
	case EventKindDurableEntrySatisfied:
		var h DurableEntryHeader

		if err := json.Unmarshal(header, &h); err != nil {
			return err
		}

		// a wait's group satisfied with others still open takes no place in the satisfied order
		if !h.PartialWait() {
			from.satisfied++
		}
	}

	return nil
}

// keepAll is the replay point of a plain replay: the new generation's log is the whole of the
// replayed one.
func (from *replayOf) keepAll() ReplayPoint {
	return ReplayPoint{FromGeneration: from.generation, FromNode: from.latestNode + 1}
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

	// a run replayed this way (a durable DAG step done again with its run) keeps its log
	from.point = from.keepAll()

	return from, nil
}

// replayRun replays the run; fromStep, for a DAG run, is the task of the step it is replayed from;
// point, for a durable task, is where its new generation's log goes on from (nil keeps the log),
// and generation the one the point was read from, which must still be the topic's latest (0: any).
func (r *viewController) replayRun(ctx context.Context, tenantID, id, fromStep uuid.UUID, seen map[uuid.UUID]bool, point *ReplayPoint, generation int32) (uuid.UUID, bool, error) {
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

			if step, ok := steps[h.NodeID]; ok && h.DAG && !h.PartialWait() {
				step.satisfied = &h

				if step.body, err = BodyOf(ev.Payload); err != nil {
					return id, false, err
				}
			}
		}
	}

	if created.Waiter != nil && created.Waiter.DAG {
		return r.replayRun(ctx, tenantID, created.Waiter.TaskID, id, seen, nil, 0)
	}

	// a reset names a node of the generation it read; another replay since would have moved the
	// log on from a different point (the window between this read and the row lock below stays)
	if generation != 0 && from.generation != generation {
		return id, false, fmt.Errorf("%w: durable task %s was replayed since its log was read (generation %d, not %d)", ErrReplayedSince, id, from.generation, generation)
	}

	cfg, err := r.configs.Get(ctx, created.TaskVersionID)

	if err != nil {
		return id, false, fmt.Errorf("could not read the version of %s: %w", id, err)
	}

	var kept []*keptStep

	from.point = from.keepAll()

	if cfg.IsDAG() {
		// a step of an earlier run of it is replayed as the whole run
		for _, step := range steps {
			if step.entry.TaskID == fromStep {
				kept = keptSteps(cfg, step.entry.Step, steps)
				from.latestNode += int64(len(kept))
				from.satisfied += int64(len(kept))
			}
		}

		// a DAG run starts over: the steps it keeps are appended again under the new generation
		from.point = ReplayPoint{FromGeneration: from.generation, FromNode: 0}
	} else if point != nil {
		from.point = *point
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
// entries were written to (a live durable task's log row does: durableTopicEvents).
func (r *viewController) topicEvents(ctx context.Context, place Placement, run *RunLookup) ([]*sqlcv2.ListTopicEventsRow, error) {
	return r.topicChunkEvents(ctx, place, run, replayChunks(place, run))
}

// topicChunkEvents reads the events of the run's topic in the chunks named, in event order. The
// id ranges of neighbouring chunks overlap (a writer may place an event in the previous chunk
// during the sealing grace, sql/schema/v2.sql on v2_stream_chunk), so the chunks' rows are merged
// by id rather than concatenated.
func (r *viewController) topicChunkEvents(ctx context.Context, place Placement, run *RunLookup, chunks []int64) ([]*sqlcv2.ListTopicEventsRow, error) {
	var out []*sqlcv2.ListTopicEventsRow

	for _, chunk := range chunks {
		rows, err := r.queries.ListTopicEvents(ctx, sqlcv2.ChunkDB(r.pool, chunk), sqlcv2.ListTopicEventsParams{TenantNamespaceID: place.TenantNamespaceID, TopicID: run.ID})

		if err != nil {
			return nil, err
		}

		out = append(out, rows...)
	}

	slices.SortStableFunc(out, func(a, b *sqlcv2.ListTopicEventsRow) int { return cmp.Compare(a.ID, b.ID) })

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
	// before entries had one; SpawnKey a spawn's child key; ChildIndex its index among the parent's
	// spawns, when the SDK sent one
	Key, SpawnKey string
	ChildIndex    *int32
	// DAG: a DAG run's step; Step is its readable id, Skipped: it was created skipped
	DAG     bool
	Step    string
	Skipped bool
	// Superseded: the entry is not in the current generation's log (ReplayPoint): it was written
	// under an earlier generation and a replay since discarded it
	Superseded bool
	// InvocationCount is the invocation that wrote the entry, as the log row counted it (0 for one
	// written before entries carried it; a DAG replay's kept re-appends keep their original one)
	InvocationCount int32
	Satisfied       bool
	// SatisfiedSeq orders the satisfied entries as they were satisfied (the id of the
	// DURABLE_ENTRY_SATISFIED event; ties, from settleFinalChildren, go by node): the order the
	// worker saw their results in, which a replay delivers them in again. 0 while unsatisfied.
	SatisfiedSeq int64
	// Status and Payload are a satisfied entry's: the result the worker gets, or its error
	Status  string
	Payload []byte
	// SatisfiedGroups are the or-groups of a wait satisfied one by one since its registration
	// (DURABLE_ENTRY_SATISFIED events that left other groups open), with what each contributed:
	// folded into Payload once the wait completes, and carried over by a rearm of the wait, which
	// registers only the groups still open
	SatisfiedGroups map[uuid.UUID]json.RawMessage
}

// durableTopic is a durable task's topic folded by generation (ReplayPoint): its entries by node,
// and for each generation the nodes its invocations replay and extend, in order.
type durableTopic struct {
	entries map[int64]*DurableLogEntry
	// logs[g-1] is generation g's log, sorted by node
	logs [][]int64
	// latestNode is the highest node of any entry on the topic
	latestNode int64
}

// generation is the current one: how many TASK_CREATED the topic holds.
func (t *durableTopic) generation() int32 {
	return int32(len(t.logs)) // nolint: gosec
}

// current is the current generation's log.
func (t *durableTopic) current() []int64 {
	if len(t.logs) == 0 {
		return nil
	}

	return t.logs[len(t.logs)-1]
}

// generationLogs folds the TASK_CREATED and DURABLE_ENTRY_CREATED events of a topic, in order,
// into the log of each generation: a generation's log is the nodes of the log it goes on from
// below its replay point, plus the nodes written under it. A TASK_CREATED without a replay point
// (written before replays carried one) keeps nothing, which is what the reader of that time made
// of it: every entry before the latest TASK_CREATED was superseded.
type generationLogs struct {
	logs []map[int64]bool
}

func (g *generationLogs) taskCreated(h *TaskCreatedHeader) {
	log := make(map[int64]bool)

	if n := len(g.logs); n > 0 && h.Replay != nil {
		from, keepBelow := int(h.Replay.FromGeneration), h.Replay.FromNode

		if from >= 1 && from <= n {
			for node := range g.logs[from-1] {
				if node < keepBelow {
					log[node] = true
				}
			}
		}
	}

	g.logs = append(g.logs, log)
}

func (g *generationLogs) entryCreated(node int64) {
	if len(g.logs) == 0 {
		// an entry before any TASK_CREATED: not a topic this fold describes, kept visible
		g.logs = append(g.logs, make(map[int64]bool))
	}

	g.logs[len(g.logs)-1][node] = true
}

func (g *generationLogs) sorted() [][]int64 {
	out := make([][]int64, len(g.logs))

	for i, log := range g.logs {
		out[i] = slices.Sorted(maps.Keys(log))
	}

	return out
}

// ReadDurableLog reads a durable task's log, by node. A node registered again (a wait re-armed by
// a replay) keeps its latest conditions.
func (r *viewController) ReadDurableLog(ctx context.Context, tenantID, taskID uuid.UUID) (map[int64]*DurableLogEntry, error) {
	topic, _, err := r.readDurableTopic(ctx, tenantID, taskID)

	if err != nil {
		return nil, err
	}

	return topic.entries, nil
}

// foldWaitResult is a wait's result as its worker gets it: the completing event's body, with the
// contributions of the groups satisfied before it under the keys the body does not have. Byte for
// byte the body when there were no such groups.
func foldWaitResult(groups map[uuid.UUID]json.RawMessage, complete []byte) ([]byte, error) {
	if len(groups) == 0 {
		return complete, nil
	}

	out := make(waitResultMap)

	for _, g := range sortedGroups(groups) {
		if err := out.fold(groups[g]); err != nil {
			return nil, err
		}
	}

	var last waitResultMap

	if len(complete) > 0 {
		if err := json.Unmarshal(complete, &last); err != nil {
			return nil, err
		}
	}

	for action, byKey := range last {
		if out[action] == nil {
			out[action] = make(map[string][]json.RawMessage)
		}

		for key, bodies := range byKey {
			out[action][key] = bodies
		}
	}

	return json.Marshal(out)
}

// sortedGroups is the groups' ids in byte order, for a deterministic fold.
func sortedGroups(groups map[uuid.UUID]json.RawMessage) []uuid.UUID {
	return slices.SortedFunc(maps.Keys(groups), func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
}

// readDurableTopic reads and folds a durable task's topic, and returns the run with it.
func (r *viewController) readDurableTopic(ctx context.Context, tenantID, taskID uuid.UUID) (*durableTopic, *RunLookup, error) {
	runs, err := r.LookupRuns(ctx, tenantID, []uuid.UUID{taskID})

	if err != nil {
		return nil, nil, err
	}

	if len(runs) == 0 {
		return nil, nil, fmt.Errorf("task %s not found", taskID)
	}

	run := runs[0]

	place, err := r.partitions.Resolve(ctx, tenantID, run.Namespace)

	if err != nil {
		return nil, nil, err
	}

	events, err := r.durableTopicEvents(ctx, place, run)

	if err != nil {
		return nil, nil, err
	}

	topic := &durableTopic{entries: make(map[int64]*DurableLogEntry)}

	var gens generationLogs

	for _, ev := range events {
		kind := EventKind(ev.Kind)

		if kind != EventKindTaskCreated && kind != EventKindDurableEntryCreated && kind != EventKindDurableEntrySatisfied {
			continue
		}

		header, err := HeaderOf(ev.Payload)

		if err != nil {
			return nil, nil, err
		}

		if kind == EventKindTaskCreated {
			var h TaskCreatedHeader

			if err := json.Unmarshal(header, &h); err != nil {
				return nil, nil, err
			}

			gens.taskCreated(&h)

			continue
		}

		var h DurableEntryHeader

		if err := json.Unmarshal(header, &h); err != nil {
			return nil, nil, err
		}

		if kind == EventKindDurableEntryCreated {
			e, ok := topic.entries[h.NodeID]

			if !ok {
				e = &DurableLogEntry{NodeID: h.NodeID}
				topic.entries[h.NodeID] = e
			}

			e.Kind, e.Conditions, e.Key, e.SpawnKey, e.ChildIndex, e.DAG, e.Step, e.Skipped = h.Kind, h.Conditions, h.Key, h.SpawnKey, h.ChildIndex, h.DAG, h.Step, h.Skipped
			e.InvocationCount = h.InvocationCount
			// a wait registered again starts its groups over: a rearm appends the satisfied ones after it
			e.SatisfiedGroups = nil

			if e.Kind == DurableEntryKindRun {
				e.ChildID = h.TaskID
			}

			gens.entryCreated(h.NodeID)
			topic.latestNode = max(topic.latestNode, h.NodeID)

			continue
		}

		e, ok := topic.entries[h.NodeID]

		if !ok {
			continue
		}

		body, err := BodyOf(ev.Payload)

		if err != nil {
			return nil, nil, err
		}

		if h.PartialWait() {
			if e.SatisfiedGroups == nil {
				e.SatisfiedGroups = make(map[uuid.UUID]json.RawMessage)
			}

			e.SatisfiedGroups[h.OrGroupID] = body

			continue
		}

		e.Satisfied, e.Status, e.SatisfiedSeq = true, h.Status, ev.ID

		// the completing event carries the whole result; the groups' own events fill in what it lacks
		if e.Payload, err = foldWaitResult(e.SatisfiedGroups, body); err != nil {
			return nil, nil, err
		}

		// a DAG step's entry carries its output, and the error of one that failed
		if e.DAG && h.Error != nil {
			e.Payload = []byte(*h.Error)
		}

		// any other child's result is its own final event
		if e.Kind == DurableEntryKindRun && !e.DAG {
			if e.Payload, err = r.finalBody(ctx, tenantID, e.ChildID); err != nil {
				return nil, nil, err
			}
		}
	}

	topic.logs = gens.sorted()

	current := make(map[int64]bool, len(topic.current()))

	for _, node := range topic.current() {
		current[node] = true
	}

	for node, e := range topic.entries {
		e.Superseded = !current[node]
	}

	if err := r.settleFinalChildren(ctx, tenantID, topic); err != nil {
		return nil, nil, err
	}

	return topic, run, nil
}

// settleFinalChildren satisfies, for the reader, the current generation's spawn entries whose child
// is final but whose satisfaction never reached the topic: the child ended while the task was
// final (its log row gone, the satisfaction appended nowhere), and a replay since kept the entry.
// The child will not end again, so the entry gets its result here, as it would have had it. Its
// place in the satisfied order is unknown; it takes the one right after the latest satisfaction
// among the entries before it (by node, which is request order), the latest place a deterministic
// replay cannot be blocked by: an invocation waits on an entry's result only after requesting it,
// so every result it waits on is ahead of a later node's.
func (r *viewController) settleFinalChildren(ctx context.Context, tenantID uuid.UUID, topic *durableTopic) error {
	var ids []uuid.UUID

	for _, e := range topic.entries {
		if e.Kind == DurableEntryKindRun && !e.DAG && !e.Satisfied && !e.Superseded {
			ids = append(ids, e.ChildID)
		}
	}

	if len(ids) == 0 {
		return nil
	}

	children, err := r.LookupRuns(ctx, tenantID, ids)

	if err != nil {
		return err
	}

	byID := make(map[uuid.UUID]*RunLookup, len(children))

	for _, child := range children {
		if child.Final != nil {
			byID[child.ID] = child
		}
	}

	var settled []*DurableLogEntry

	for _, e := range topic.entries {
		child, ok := byID[e.ChildID]

		if !ok || e.Kind != DurableEntryKindRun || e.DAG || e.Satisfied || e.Superseded {
			continue
		}

		body, err := r.finalBodyOf(ctx, tenantID, child)

		if err != nil {
			return err
		}

		e.Satisfied, e.Status, e.Payload = true, string(child.Final.Status), body
		settled = append(settled, e)
	}

	for _, e := range settled {
		for _, before := range topic.entries {
			if before.NodeID < e.NodeID && before.Satisfied && !before.Superseded {
				e.SatisfiedSeq = max(e.SatisfiedSeq, before.SatisfiedSeq)
			}
		}
	}

	return nil
}

// durableTopicEvents reads the events of a durable task's topic. While the task is live its log
// row names the chunks its entries were written to, which are read, with the chunks from the last
// of them to the partition's current one for an event projected onto no row (a memo's result
// written since, the replay's own TASK_CREATED); a final task's row is gone, and every chunk from
// the run's first is read.
func (r *viewController) durableTopicEvents(ctx context.Context, place Placement, run *RunLookup) ([]*sqlcv2.ListTopicEventsRow, error) {
	if run.Final != nil {
		return r.topicEvents(ctx, place, run)
	}

	ranges, err := r.queries.GetDurableTaskChunks(ctx, r.pool, run.ID)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return r.topicEvents(ctx, place, run)
		}

		return nil, err
	}

	chunks := durableChunks(ranges)

	if len(chunks) == 0 {
		return r.topicEvents(ctx, place, run)
	}

	for chunk := chunks[len(chunks)-1] + 1; chunk <= place.ChunkID; chunk++ {
		chunks = append(chunks, chunk)
	}

	return r.topicChunkEvents(ctx, place, run, chunks)
}

// durableChunks is every chunk of a log row's canonical [lower, upper) ranges, in order.
func durableChunks(ranges pgtype.Multirange[pgtype.Range[pgtype.Int8]]) []int64 {
	var chunks []int64

	for _, rg := range ranges {
		for c := rg.Lower.Int64; c < rg.Upper.Int64; c++ {
			chunks = append(chunks, c)
		}
	}

	return chunks
}

// BranchDurableTask replays a finalized durable task from an entry of its log: the entry at
// position (counted from 1) of generation's log, or past its end to keep the whole log. The entries
// before it are kept and replayed; it and those after it are done again. The new generation is
// returned. A live task, a DAG run or a step of one is refused.
func (r *viewController) BranchDurableTask(ctx context.Context, tenantID, taskID uuid.UUID, generation int32, position int64) (int32, error) {
	topic, run, err := r.readDurableTopic(ctx, tenantID, taskID)

	if err != nil {
		return 0, err
	}

	if run.Final == nil {
		return 0, refused(codeTaskNotFinal, "task %s is not final", taskID)
	}

	cfg, run, err := r.replayedConfig(ctx, tenantID, run)

	if err != nil {
		return 0, err
	}

	if !cfg.IsDurable() || cfg.IsDAG() {
		return 0, fmt.Errorf("%w: %s", ErrNotDurableTask, taskID)
	}

	if generation == 0 {
		generation = topic.generation()
	}

	if generation < 1 || generation > topic.generation() {
		return 0, fmt.Errorf("%w: durable task %s has generations 1 to %d, not %d", ErrNoSuchBranch, taskID, topic.generation(), generation)
	}

	log := topic.logs[generation-1]

	if position < 1 || position > int64(len(log))+1 {
		return 0, fmt.Errorf("%w: generation %d of durable task %s has nodes 1 to %d, not %d", ErrNoSuchBranch, generation, taskID, len(log), position)
	}

	point := &ReplayPoint{FromGeneration: generation, FromNode: topic.latestNode + 1}

	if position <= int64(len(log)) {
		point.FromNode = log[position-1]
	}

	_, ok, err := r.replayRun(ctx, tenantID, run.ID, uuid.Nil, make(map[uuid.UUID]bool), point, topic.generation())

	if err != nil {
		return 0, err
	}

	if !ok {
		return 0, refused(codeTaskNotFinal, "task %s is not final", taskID)
	}

	return topic.generation() + 1, nil
}

// ErrNotDurableTask: the run named is not a durable task that can be reset (a plain task, a DAG
// run or a step of one).
var ErrNotDurableTask = errors.New("not a durable task")

// ErrNoSuchBranch: the generation or node a reset names is not in the task's log.
var ErrNoSuchBranch = errors.New("no such node")

// ErrReplayedSince: the task was replayed between a reset's read of its log and its write, so the
// generation the reset named is no longer the latest.
var ErrReplayedSince = errors.New("replayed since")

// replayedConfig is the version of a finalized run, read from its TASK_CREATED, and the run the
// replay applies to.
func (r *viewController) replayedConfig(ctx context.Context, tenantID uuid.UUID, run *RunLookup) (*TaskConfig, *RunLookup, error) {
	place, err := r.partitions.Resolve(ctx, tenantID, run.Namespace)

	if err != nil {
		return nil, nil, err
	}

	header, _, err := r.ReadEvent(ctx, place.TenantNamespaceID, run.Chunks, run.ID, run.CreatedEventID)

	if err != nil {
		return nil, nil, err
	}

	var created TaskCreatedHeader

	if err := json.Unmarshal(header, &created); err != nil {
		return nil, nil, err
	}

	// a step of a DAG run is replayed as the run (replayRun): not a reset
	if created.Waiter != nil && created.Waiter.DAG {
		return nil, nil, fmt.Errorf("%w: %s is a step of DAG run %s", ErrNotDurableTask, run.ID, created.Waiter.TaskID)
	}

	cfg, err := r.configs.Get(ctx, created.TaskVersionID)

	if err != nil {
		return nil, nil, fmt.Errorf("could not read the version of %s: %w", run.ID, err)
	}

	return cfg, run, nil
}

func (r *viewController) finalBody(ctx context.Context, tenantID, runID uuid.UUID) ([]byte, error) {
	runs, err := r.LookupRuns(ctx, tenantID, []uuid.UUID{runID})

	if err != nil || len(runs) == 0 || runs[0].Final == nil {
		return nil, err
	}

	return r.finalBodyOf(ctx, tenantID, runs[0])
}

// finalBodyOf reads the body of a final run's final event: its output, or its error.
func (r *viewController) finalBodyOf(ctx context.Context, tenantID uuid.UUID, run *RunLookup) ([]byte, error) {
	place, err := r.partitions.Resolve(ctx, tenantID, run.Namespace)

	if err != nil {
		return nil, err
	}

	chunks := slices.Clone(run.Chunks)
	slices.Reverse(chunks)

	_, body, err := r.ReadEvent(ctx, place.TenantNamespaceID, chunks, run.ID, run.Final.EventID)

	if err != nil || run.Final.Status != TaskFinalStatusCompleted {
		return body, err
	}

	// the child's output as it returned it, which a spawner of another name reads too
	return UnwrapOutput(body, TaskName(run.DisplayName, run.ActionID), run.DisplayName), nil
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
