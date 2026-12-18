package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository"
)

// DAGStep is a step the DAG operator triggers, created as the entry NodeID of its run's log: to
// run, or final already when Skipped or Cancelled.
type DAGStep struct {
	ID         uuid.UUID
	ActionID   string
	ChildIndex int32
	NodeID     int64
	Skipped    bool
	Cancelled  bool
}

// DAGStepKey is the child key a step is spawned under.
func DAGStepKey(actionID string) string {
	return "dag-step:" + actionID
}

// SpawnDAGSteps creates steps of the DAG run spawn names, of its version versionID, as the entries
// that follow its log's end, in one batch, as SpawnDurable does, and returns the tasks the steps run
// as, in order. A step's input is v1's: the run's input and the outputs of the steps that completed
// before it. A step the run ran before it was replayed runs again as that task, on its next
// attempt, as in v1; any other runs as the task its DAGStep names.
func (r *viewController) SpawnDAGSteps(ctx context.Context, tenantID uuid.UUID, namespace string, spawn DurableSpawn, versionID uuid.UUID, steps []DAGStep) ([]uuid.UUID, error) {
	cfg, err := r.configs.Get(ctx, versionID)

	if err != nil {
		return nil, err
	}

	run, err := r.readDAGRun(ctx, tenantID, spawn.TaskID)

	if err != nil {
		return nil, err
	}

	input, err := dagStepInput(run.input, run.steps)

	if err != nil {
		return nil, err
	}

	earlier, err := r.earlierSteps(ctx, tenantID, cfg, run, steps)

	if err != nil {
		return nil, err
	}

	tasks := make([]CreateTaskOpts, 0, len(steps))
	ids := make([]uuid.UUID, 0, len(steps))

	for _, s := range steps {
		step := dagStep(cfg, s.ActionID)

		if step == nil {
			return nil, fmt.Errorf("DAG version %s has no step of action %s", cfg.ID, s.ActionID)
		}

		from, replayed := earlier[step.StepReadableID]

		if replayed {
			s.ID = from.id
		}

		t := dagStepTask(run, spawn.TaskID, s, step, input)

		if replayed {
			t.replay = from.replayOf
		}

		tasks = append(tasks, t)
		ids = append(ids, t.ID)
	}

	spawn.DAG = true

	if _, err := r.createTasks(ctx, tenantID, namespace, nil, &spawn, tasks); err != nil {
		return nil, err
	}

	return ids, nil
}

// dagRun is what spawning steps reads of a DAG run: its TASK_CREATED, its input, and the results of
// its steps, by readable id.
type dagRun struct {
	created TaskCreatedHeader
	input   []byte
	steps   map[string]*DurableLogEntry
	// earlier are the tasks each step last ran as before the run was last replayed, by readable id
	earlier map[string]uuid.UUID
}

// earlierStep is a step's finalized task from before the run was last replayed, and where its
// replay goes on from.
type earlierStep struct {
	id uuid.UUID
	*replayOf
}

// earlierSteps are the finalized tasks among steps that the run ran before it was replayed, by
// readable id: each runs again under its own id, as a replay of it.
func (r *viewController) earlierSteps(ctx context.Context, tenantID uuid.UUID, cfg *TaskConfig, run *dagRun, steps []DAGStep) (map[string]earlierStep, error) {
	byTask := make(map[uuid.UUID]string)

	for _, s := range steps {
		if step := dagStep(cfg, s.ActionID); step != nil {
			if id, ok := run.earlier[step.StepReadableID]; ok {
				byTask[id] = step.StepReadableID
			}
		}
	}

	if len(byTask) == 0 {
		return nil, nil
	}

	earlier, err := r.LookupRuns(ctx, tenantID, slices.Collect(maps.Keys(byTask)))

	if err != nil {
		return nil, err
	}

	out := make(map[string]earlierStep, len(earlier))

	for _, e := range earlier {
		if e.Final == nil {
			continue
		}

		from, err := r.replayPoint(ctx, tenantID, e)

		if err != nil {
			return nil, err
		}

		out[byTask[e.ID]] = earlierStep{id: e.ID, replayOf: from}
	}

	return out, nil
}

// readDAGRun reads the run's topic in one scan, whatever the DAG's width: a step's satisfied entry
// carries its output and error, so no step is read on its own. A replay appends the run's
// TASK_CREATED again, and what came before it belongs to the earlier run.
func (r *viewController) readDAGRun(ctx context.Context, tenantID, runID uuid.UUID) (*dagRun, error) {
	runs, err := r.LookupRuns(ctx, tenantID, []uuid.UUID{runID})

	if err != nil {
		return nil, err
	}

	if len(runs) == 0 {
		return nil, fmt.Errorf("DAG run %s not found", runID)
	}

	place, err := r.partitions.Resolve(ctx, tenantID, runs[0].Namespace)

	if err != nil {
		return nil, err
	}

	events, err := r.topicEvents(ctx, place, runs[0])

	if err != nil {
		return nil, err
	}

	var run *dagRun

	byNode := make(map[int64]*DurableLogEntry)
	earlier := make(map[string]uuid.UUID)

	for _, ev := range events {
		kind := EventKind(ev.Kind)

		if kind != EventKindTaskCreated && kind != EventKindDurableEntryCreated && kind != EventKindDurableEntrySatisfied {
			continue
		}

		header, err := HeaderOf(ev.Payload)

		if err != nil {
			return nil, err
		}

		if kind == EventKindTaskCreated {
			// the steps of the run before this replay of it, the latest of each, in node order
			nodes := slices.Sorted(maps.Keys(byNode))

			for _, n := range nodes {
				if e := byNode[n]; e.Step != "" {
					earlier[e.Step] = e.ChildID
				}
			}

			run = &dagRun{earlier: earlier}
			clear(byNode)

			if err := json.Unmarshal(header, &run.created); err != nil {
				return nil, err
			}

			if run.input, err = BodyOf(ev.Payload); err != nil {
				return nil, err
			}

			continue
		}

		var h DurableEntryHeader

		if err := json.Unmarshal(header, &h); err != nil {
			return nil, err
		}

		// only a created entry names its kind; a satisfied one belongs to the step created at its node
		if kind == EventKindDurableEntryCreated {
			if h.DAG && h.Kind == DurableEntryKindRun {
				byNode[h.NodeID] = &DurableLogEntry{NodeID: h.NodeID, Kind: DurableEntryKindRun, DAG: true, Step: h.Step, Skipped: h.Skipped, ChildID: h.TaskID}
			}

			continue
		}

		e, ok := byNode[h.NodeID]

		if !ok || h.PartialWait() {
			continue
		}

		e.Satisfied, e.Status = true, h.Status

		// the error of a failed step is the payload the on-failure step reads
		if h.Error != nil {
			e.Payload = []byte(*h.Error)
		} else if e.Payload, err = BodyOf(ev.Payload); err != nil {
			return nil, err
		}
	}

	if run == nil {
		return nil, fmt.Errorf("DAG run %s has no TASK_CREATED", runID)
	}

	run.steps = make(map[string]*DurableLogEntry, len(byNode))

	for _, e := range byNode {
		if e.Step != "" {
			run.steps[e.Step] = e
		}
	}

	return run, nil
}

// dagStep is the version's step of the action, the on-failure step among them.
func dagStep(cfg *TaskConfig, actionID string) *TaskConfig {
	if i := slices.IndexFunc(cfg.Steps, func(s *TaskConfig) bool { return s.ActionID == actionID }); i >= 0 {
		return cfg.Steps[i]
	}

	if cfg.OnFailure != nil && cfg.OnFailure.ActionID == actionID {
		return cfg.OnFailure
	}

	return nil
}

// dagStepTask is the task a step of the run is created as: final already when the step is skipped
// or cancelled.
func dagStepTask(run *dagRun, runID uuid.UUID, s DAGStep, step *TaskConfig, input []byte) CreateTaskOpts {
	key := DAGStepKey(step.ActionID)
	index := s.ChildIndex

	t := CreateTaskOpts{
		ID:                 s.ID,
		Config:             step,
		Input:              input,
		RootTaskID:         run.created.RootTaskID,
		ParentTaskID:       &runID,
		ChildIndex:         &index,
		ChildKey:           &key,
		AdditionalMetadata: run.created.AdditionalMetadata,
		// the run's trigger steers each of its steps, as v1's does
		DesiredWorkerID:     run.created.DesiredWorker,
		DesiredWorkerLabels: run.created.DesiredWorkerLabels,
		NodeID:              s.NodeID,
		EntryKey:            key,
	}

	switch {
	case s.Cancelled:
		msg := repository.TaskCancelledErrorMessage
		t.Final = &CreatedFinal{Status: TaskFinalStatusCancelled, Error: &msg}
	case s.Skipped:
		// completed with no output, as v1 shows a skipped step
		t.Final = &CreatedFinal{Status: TaskFinalStatusCompleted, Payload: wrapStepOutput(step.StepReadableID, []byte("{}")), Skipped: true}
	default:
		// a step whose concurrency keys or rate limits cannot be evaluated over its input fails, as
		// in v1, and the run goes on to its end
		if _, _, err := evalPolicies(&t); err != nil {
			msg := err.Error()
			t.Final = &CreatedFinal{Status: TaskFinalStatusFailed, Payload: []byte(msg), Error: &msg}
		}
	}

	return t
}

// dagStepInput is a step's action payload, v1's: the run's input, the outputs of every step that
// completed, by readable id, and the errors of those that failed in step_run_errors, for an
// on-failure step to read.
func dagStepInput(input []byte, steps map[string]*DurableLogEntry) ([]byte, error) {
	parents := make(map[string]json.RawMessage)

	for name, e := range steps {
		if !e.Satisfied || e.Status != string(TaskFinalStatusCompleted) {
			continue
		}

		parents[name] = parentOutput(e)
	}

	if len(input) == 0 {
		input = []byte("{}")
	}

	return json.Marshal(struct {
		Input         json.RawMessage            `json:"input"`
		Parents       map[string]json.RawMessage `json:"parents"`
		Triggers      json.RawMessage            `json:"triggers"`
		StepRunErrors map[string]string          `json:"step_run_errors,omitempty"`
	}{input, parents, json.RawMessage("{}"), dagStepErrors(steps)})
}

// parentOutput is what the steps after a completed step see as its output. A step that returned
// nothing reads as an empty object, since the SDKs type a parent's output as one, and a skipped
// one as what the SDKs' was_skipped reads.
func parentOutput(e *DurableLogEntry) json.RawMessage {
	out := UnwrapStepOutput(e.Payload)

	switch {
	case e.Skipped:
		return json.RawMessage(`{"skipped":true}`)
	case len(out) == 0 || string(out) == "null":
		return json.RawMessage("{}")
	default:
		return out
	}
}

// dagStepErrors are the errors of the steps that failed, by readable id.
func dagStepErrors(steps map[string]*DurableLogEntry) map[string]string {
	errs := make(map[string]string)

	for name, e := range steps {
		if e.Satisfied && e.Status == string(TaskFinalStatusFailed) {
			errs[name] = string(e.Payload)
		}
	}

	return errs
}

// wrapStepOutput is a step's output as a completed task's body: {name: output}.
func wrapStepOutput(name string, output []byte) []byte {
	body, _ := json.Marshal(map[string]json.RawMessage{name: output})

	return body
}

// UnwrapStepOutput is a step's output as the worker returned it, from its {name: output} body.
func UnwrapStepOutput(body []byte) []byte {
	var wrapped map[string]json.RawMessage

	if err := json.Unmarshal(body, &wrapped); err != nil || len(wrapped) != 1 {
		return body
	}

	for _, out := range wrapped {
		return out
	}

	return body
}
