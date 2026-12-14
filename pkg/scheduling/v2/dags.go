package v2

import (
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/pkg/operator/dagoperator"
	repov2 "github.com/hatchet-dev/hatchet/pkg/repository/v2"
)

// dagRun is a DAG run as its topic has it: the scheduler starts its steps and ends it, by
// dagoperator.Next, from these events alone. It is never assigned.
type dagRun struct {
	id uuid.UUID
	// defined once its TASK_CREATED is applied: a step's events can be read first
	defined        bool
	dag            dagoperator.DAG
	createdChunkID int64
	createdEventID int64
	// steps are the entries of the run's steps, by node, of every run of it: the run's current one
	// are those created after createdEventID (a replay appends TASK_CREATED again)
	steps map[int64]*dagStep
	// conds are the condition gates of its steps, by node, of every run of it as steps are;
	// conditioned are the steps of its shape that have conditions
	conds       map[int64]*condGate
	conditioned map[string]struct{}
	// latestNode is the log's last node, of any run: a replay's log goes on from it
	latestNode int64
	// lastEventID is the newest event of the run read, which prune drops an undefined run past
	lastEventID int64
	// dirty: an event has moved the run since it was last decided on
	dirty   bool
	pending *pending
	// attempt and waiter are the current run's, from its TASK_CREATED
	attempt int32
	waiter  *repov2.Waiter
	// gate is the run's place in its concurrency groups, nil for a run with no strategy
	gate *task
	// cancelling: a strategy turned the run away; its running steps are cancelled and no step is
	// started again
	cancelling bool
}

type dagStep struct {
	name string
	// taskID is the step's task
	taskID  uuid.UUID
	skipped bool
	// kept: carried over by a replay from another step, already final
	kept bool
	// the events that created and satisfied the entry, 0 until read
	createdID   int64
	satisfiedID int64
	status      string
}

// condGate is a step's wait on the sleeps and user events of its conditions, from its parents
// being done until one of its actions is satisfied.
type condGate struct {
	step        string
	createdID   int64
	satisfiedID int64
	action      string
}

// dag is the run of the topic, held from the first event of it read.
func (s *scheduler) dag(id uuid.UUID) *dagRun {
	run, ok := s.dags[id]

	if !ok {
		run = &dagRun{id: id, steps: make(map[int64]*dagStep), conds: make(map[int64]*condGate)}
		s.dags[id] = run
	}

	return run
}

// moved: an event of the run was read, which settles what was decided for it.
func (run *dagRun) moved(row repov2.EventRow) {
	run.dirty, run.pending = true, nil
	run.lastEventID = max(run.lastEventID, row.ID)
}

func (s *scheduler) dagCreated(row repov2.EventRow, h repov2.TaskCreatedHeader) {
	run := s.dag(row.TopicID)

	if run.defined && row.ID <= run.createdEventID {
		return
	}

	run.defined = true
	run.createdChunkID, run.createdEventID = row.ChunkID, row.ID
	run.latestNode = max(run.latestNode, h.LatestNodeID)
	run.attempt, run.waiter, run.cancelling = h.Attempt, h.Waiter, false

	// a replay waits its turn in its groups again, under its new TASK_CREATED
	s.dropGate(run)

	if len(h.Concurrency) > 0 {
		run.gate = &task{id: run.id, priority: h.Priority, createdEventID: row.ID, concurrency: h.Concurrency, state: taskQueued, dag: run}
		s.track(run.gate)
		s.queueSlots(run.gate)
		// the run's steps may have been read first: a run found started holds its slots
		s.holdGate(run)
	}

	run.dag = dagoperator.DAG{OnFailure: h.DAG.OnFailure, Steps: enumerables.Map(h.DAG.Steps, func(step repov2.DAGStepShape) dagoperator.Step {
		return dagoperator.Step{Name: step.Name, Parents: step.Parents}
	})}
	run.conditioned = enumerables.ToSet(enumerables.Filter(h.DAG.Steps, func(step repov2.DAGStepShape) bool { return step.Conditions }), func(step repov2.DAGStepShape) string { return step.Name })

	run.moved(row)
}

func (s *scheduler) dagStepCreated(row repov2.EventRow, h repov2.DurableEntryHeader) {
	if s.finished(row.TopicID, row.ID) {
		return
	}

	run := s.dag(row.TopicID)
	run.latestNode = max(run.latestNode, h.NodeID)

	if h.Kind == repov2.DurableEntryKindWait {
		g := run.cond(h.NodeID)
		g.step, g.createdID = h.Step, max(g.createdID, row.ID)
		run.moved(row)

		return
	}

	step := run.step(h.NodeID)
	step.name, step.taskID = h.Step, h.TaskID
	step.skipped, step.kept = h.Skipped, h.Kept
	step.createdID = max(step.createdID, row.ID)
	run.moved(row)
	s.holdGate(run)
}

func (s *scheduler) dagStepSatisfied(row repov2.EventRow, h repov2.DurableEntryHeader) {
	if s.finished(row.TopicID, row.ID) {
		return
	}

	run := s.dag(row.TopicID)

	if h.Kind == repov2.DurableEntryKindWait {
		if g := run.cond(h.NodeID); row.ID > g.satisfiedID {
			g.satisfiedID, g.action = row.ID, h.Action
		}

		run.moved(row)

		return
	}

	step := run.step(h.NodeID)

	if row.ID > step.satisfiedID {
		step.satisfiedID, step.status = row.ID, h.Status
	}

	run.moved(row)
}

// finished: the run's final event is applied and the event is older, from the run that ended.
func (s *scheduler) finished(id uuid.UUID, eventID int64) bool {
	finalID, final := s.tombstones[id]

	return final && eventID < finalID
}

func (s *scheduler) dagFinal(row repov2.EventRow) {
	if run, ok := s.dags[row.TopicID]; ok && (!run.defined || row.ID > run.createdEventID) {
		s.dropGate(run)
		delete(s.dags, row.TopicID)
	}
}

// started: a step the current run started is read.
func (run *dagRun) started() bool {
	for _, step := range run.steps {
		if step.createdID > run.createdEventID && !step.kept {
			return true
		}
	}

	return false
}

// holdGate has a started run hold a slot of each of its groups, as an assigned task does.
func (s *scheduler) holdGate(run *dagRun) {
	if run.gate == nil || run.gate.state != taskQueued || !run.defined || !run.started() {
		return
	}

	s.holdSlots(run.gate)
	run.gate.state = taskAssigned
}

func (s *scheduler) dropGate(run *dagRun) {
	if run.gate == nil {
		return
	}

	s.dropSlots(run.gate)
	delete(s.bySlot, run.gate.createdEventID)
	run.gate = nil
}

// cancelDAG: a strategy turned the run away. It leaves its groups now; advanceDAGs cancels its
// running steps, and ends it once they are final.
func (s *scheduler) cancelDAG(run *dagRun) {
	s.dropGate(run)
	run.cancelling, run.dirty = true, true
}

func (run *dagRun) step(node int64) *dagStep {
	step, ok := run.steps[node]

	if !ok {
		step = &dagStep{}
		run.steps[node] = step
	}

	return step
}

func (run *dagRun) cond(node int64) *condGate {
	g, ok := run.conds[node]

	if !ok {
		g = &condGate{}
		run.conds[node] = g
	}

	return g
}

// gateOf is the current run's gate of the step, nil before its parents were done.
func (run *dagRun) gateOf(step string) *condGate {
	for _, g := range run.conds {
		if g.step == step && g.createdID > run.createdEventID {
			return g
		}
	}

	return nil
}

// spawn is how a step the run starts is created; ok is false while the step waits on its gate. A
// step with conditions is created as its gate decided, or sent to have them decided.
func (run *dagRun) spawn(s dagoperator.Spawn) (repov2.DAGStep, bool) {
	running := s.Status == dagoperator.StepRunning

	step := repov2.DAGStep{
		Name:      s.Step,
		Skipped:   s.Status == dagoperator.StepSkipped,
		Cancelled: s.Status == dagoperator.StepCancelled || (run.cancelling && running),
	}

	if !running || run.cancelling || !enumerables.HasKey(run.conditioned, s.Step) {
		return step, true
	}

	switch g := run.gateOf(s.Step); {
	case g == nil:
		step.Gated = true
	case g.satisfiedID == 0:
		return step, false
	default:
		step.Skipped, step.Cancelled = g.action == repov2.GateSkip, g.action == repov2.GateCancel
	}

	return step, true
}

// statuses are the steps of the run's current run, by name.
func (run *dagRun) statuses() map[string]dagoperator.StepStatus {
	out := make(map[string]dagoperator.StepStatus)

	for _, step := range run.steps {
		if step.createdID <= run.createdEventID || step.name == "" {
			continue
		}

		out[step.name] = step.statusIn(run)
	}

	return out
}

// statusIn is the step's status in the run's current run: running until its entry is satisfied.
func (step *dagStep) statusIn(run *dagRun) dagoperator.StepStatus {
	switch {
	case step.satisfiedID <= run.createdEventID:
		return dagoperator.StepRunning
	case step.status == string(repov2.TaskFinalStatusCompleted) && step.skipped:
		return dagoperator.StepSkipped
	case step.status == string(repov2.TaskFinalStatusCompleted):
		return dagoperator.StepCompleted
	case step.status == string(repov2.TaskFinalStatusFailed):
		return dagoperator.StepFailed
	case step.status == string(repov2.TaskFinalStatusCancelled):
		return dagoperator.StepCancelled
	default:
		return dagoperator.StepRunning
	}
}

var dagFinalStatuses = map[dagoperator.StepStatus]repov2.TaskFinalStatus{
	dagoperator.StepCompleted: repov2.TaskFinalStatusCompleted,
	dagoperator.StepFailed:    repov2.TaskFinalStatusFailed,
	dagoperator.StepCancelled: repov2.TaskFinalStatusCancelled,
}

// advanceDAGs decides on every run an event has moved: its next steps, or its end. A run with a
// concurrency strategy starts once the pass's admission lets it; a run a strategy turned away has
// its running steps cancelled.
func (s *scheduler) advanceDAGs(now time.Time, a admission) ([]repov2.DAGAdvance, []repov2.Cancel) {
	var out []repov2.DAGAdvance
	var cancels []repov2.Cancel

	for _, run := range inOrder(s.dags, func(run *dagRun) bool { return run.defined }) {
		if run.cancelling {
			cancels = append(cancels, s.cancelSteps(run, now)...)
		}

		if !run.dirty || run.pending != nil {
			continue
		}

		// waiting at its groups: decided on again in every pass until they admit it
		if run.gate != nil && run.gate.state == taskQueued {
			if !a.admitted[run.gate] {
				continue
			}

			s.holdSlots(run.gate)
			run.gate.state = taskAssigned
		}

		run.dirty = false

		steps := run.statuses()
		next := dagoperator.Next(run.dag, steps)

		adv := repov2.DAGAdvance{TaskID: run.id, CreatedChunkID: run.createdChunkID, CreatedEventID: run.createdEventID, LatestNodeID: run.latestNode}

		switch {
		case run.cancelling && len(steps) == 0:
			adv.Done = &repov2.DAGDone{Status: repov2.TaskFinalStatusCancelled, Reason: CancelReasonConcurrencyLimit}
		case len(next.Spawn) > 0:
			adv.Start = !run.started()

			for _, spawn := range next.Spawn {
				if step, ok := run.spawn(spawn); ok {
					adv.Steps = append(adv.Steps, step)
				}
			}

			if len(adv.Steps) == 0 {
				continue
			}
		case next.Done:
			adv.Done = &repov2.DAGDone{Status: dagFinalStatuses[next.Status], FailedStep: next.FailedStep}

			if run.cancelling && next.Status == dagoperator.StepCancelled {
				adv.Done.Reason = CancelReasonConcurrencyLimit
			}
		default:
			continue
		}

		run.pending = &pending{kind: pendingDAG, at: now}
		out = append(out, adv)
	}

	return out, cancels
}

// cancelSteps cancels the running steps of a run a strategy turned away, each once.
func (s *scheduler) cancelSteps(run *dagRun, now time.Time) []repov2.Cancel {
	var out []repov2.Cancel

	for _, node := range slices.Sorted(maps.Keys(run.steps)) {
		step := run.steps[node]

		if step.createdID <= run.createdEventID || step.satisfiedID > run.createdEventID {
			continue
		}

		if t, ok := s.tasks[step.taskID]; ok && !t.pending.is(pendingCancel) {
			out = append(out, s.cancel(t, now))
		}
	}

	return out
}

// pruneDAGs drops the runs read only through their steps' events once the reader is past them: a
// run's TASK_CREATED is older than its steps' events, so it is not coming, and the run was final
// before this scheduler's snapshot.
func (s *scheduler) pruneDAGs(applied int64) {
	for id, run := range s.dags {
		if !run.defined && run.lastEventID <= applied {
			delete(s.dags, id)
		}
	}
}

// expireDAGs gives up on the decisions whose events have not come back in time: the run is decided
// on afresh.
func (s *scheduler) expireDAGs(now time.Time) {
	for _, run := range s.dags {
		if run.pending.due(now, s.pendingTimeout) {
			run.pending, run.dirty = nil, true

			// a start not read back gives its slots back, and waits its turn again
			if run.gate != nil && run.gate.state == taskAssigned && !run.started() {
				run.gate.state = taskQueued
				s.queueSlots(run.gate)
			}
		}
	}
}
