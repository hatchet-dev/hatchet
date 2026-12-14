package v2

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository"
)

// DAGStep is a step a DAG run starts: to run, or created final, Skipped or Cancelled.
type DAGStep struct {
	Name      string
	Skipped   bool
	Cancelled bool
	// Gated: the step has conditions, which are decided before it is created
	Gated bool
}

// DAGAdvance is the scheduler's decision on a DAG run, made from its log: start Steps as the entries
// after LatestNodeID, or, with Done, finalize the run. Start is set on the first steps of a run (or of
// its replay), which mark it started.
type DAGAdvance struct {
	TaskID         uuid.UUID
	CreatedChunkID int64
	CreatedEventID int64
	LatestNodeID   int64
	Start          bool
	Steps          []DAGStep
	Done           *DAGDone
}

// DAGDone is how a DAG run ends: Completed, Failed with FailedStep's error, or Cancelled.
type DAGDone struct {
	Status     TaskFinalStatus
	FailedStep string
	// Reason is the final event's, "dag" when empty
	Reason string
}

// DAGStepKey is the child key a step is spawned under.
func DAGStepKey(actionID string) string {
	return "dag-step:" + actionID
}

// advanceDAGs writes each decision on its own, after the pass, as cancels are: a decision the log has
// moved past is refused by its guard (the log's end, or the run no longer being active) and the rest
// go on.
func (r *schedulerRepository) advanceDAGs(ctx context.Context, pc PassContext, advances []DAGAdvance) {
	vc := r.views

	for _, a := range advances {
		var err error

		if a.Done != nil {
			err = r.finishDAG(ctx, vc, pc, a)
		} else {
			err = r.startDAGSteps(ctx, vc, pc, a)
		}

		switch {
		case err == nil:
		case IsTaskNotActive(err) || IsStaleInvocation(err):
			// the decision was made on a state the log has moved past: the run is decided on again
			// once its events are read
			r.l.Debug().Err(err).Str("task_id", a.TaskID.String()).Msg("v2 scheduler: DAG decision refused")
		default:
			r.l.Error().Err(err).Str("task_id", a.TaskID.String()).Msg("v2 scheduler: could not advance DAG run")
		}
	}
}

// dagRun is what writing a decision reads of a DAG run: its TASK_CREATED, its input, and the results
// of its steps, by readable id.
type dagRun struct {
	created TaskCreatedHeader
	input   []byte
	steps   map[string]*DurableLogEntry
}

// readDAGRun reads the run's topic from its TASK_CREATED on, in one scan whatever the DAG's width: a
// step's satisfied entry carries its output and error, so no step is read on its own.
func (r *schedulerRepository) readDAGRun(ctx context.Context, vc *viewController, pc PassContext, a DAGAdvance) (*dagRun, error) {
	events, err := vc.topicEvents(ctx, pc.Placement, &RunLookup{ID: a.TaskID, Chunks: []int64{a.CreatedChunkID}})

	if err != nil {
		return nil, err
	}

	run := &dagRun{steps: make(map[string]*DurableLogEntry)}
	byNode := make(map[int64]*DurableLogEntry)
	found := false

	for _, ev := range events {
		if ev.ID < a.CreatedEventID {
			continue
		}

		kind := EventKind(ev.Kind)

		header, err := HeaderOf(ev.Payload)

		if err != nil {
			return nil, err
		}

		switch {
		case ev.ID == a.CreatedEventID && kind == EventKindTaskCreated:
			if err := json.Unmarshal(header, &run.created); err != nil {
				return nil, err
			}

			if run.input, err = BodyOf(ev.Payload); err != nil {
				return nil, err
			}

			found = true
		case kind == EventKindDurableEntryCreated || kind == EventKindDurableEntrySatisfied:
			var h DurableEntryHeader

			if err := json.Unmarshal(header, &h); err != nil {
				return nil, err
			}

			// a step's condition gate is no step
			if !h.DAG || h.Kind == DurableEntryKindWait {
				continue
			}

			e, ok := byNode[h.NodeID]

			if !ok {
				e = &DurableLogEntry{NodeID: h.NodeID, Kind: DurableEntryKindRun}
				byNode[h.NodeID] = e
			}

			if kind == EventKindDurableEntryCreated {
				e.Step, e.Skipped, e.ChildID = h.Step, h.Skipped, h.TaskID
				continue
			}

			e.Satisfied, e.Status = true, h.Status

			// the error of a failed step is the payload the on-failure step and the run's FAILED read
			if h.Error != nil {
				e.Payload = []byte(*h.Error)
			} else if e.Payload, err = BodyOf(ev.Payload); err != nil {
				return nil, err
			}
		}
	}

	if !found {
		return nil, fmt.Errorf("DAG run %s: no TASK_CREATED %d", a.TaskID, a.CreatedEventID)
	}

	for _, e := range byNode {
		if e.Step != "" {
			run.steps[e.Step] = e
		}
	}

	return run, nil
}

func (r *schedulerRepository) startDAGSteps(ctx context.Context, vc *viewController, pc PassContext, a DAGAdvance) error {
	run, err := r.readDAGRun(ctx, vc, pc, a)

	if err != nil {
		return err
	}

	cfg, err := r.configs.Get(ctx, run.created.TaskVersionID)

	if err != nil {
		return err
	}

	input, err := dagStepInput(run.input, run.steps)

	if err != nil {
		return err
	}

	tasks := make([]CreateTaskOpts, 0, len(a.Steps))

	var gates []DurableEntryHeader

	now := time.Now()

	for _, s := range a.Steps {
		step, index := dagStep(cfg, s.Name)

		if step == nil {
			return fmt.Errorf("DAG version %s has no step %s", cfg.ID, s.Name)
		}

		if s.Gated {
			action, waits := stepGate(step.Conditions, parentMatched(ctx, run.steps), now)

			switch action {
			case "":
				gates = append(gates, DurableEntryHeader{Kind: DurableEntryKindWait, TaskID: a.TaskID, DAG: true, Step: s.Name, Conditions: waits, Key: WaitEntryKey(waits)})
				continue
			case GateSkip:
				s.Skipped = true
			case GateCancel:
				s.Cancelled = true
			}
		}

		t, err := dagStepTask(run, a.TaskID, s, step, index, input, a.LatestNodeID+int64(len(tasks))+1)

		if err != nil {
			return err
		}

		tasks = append(tasks, t)
	}

	latest := a.LatestNodeID

	if len(tasks) > 0 {
		spawn := DurableSpawn{TaskID: a.TaskID, DAG: true}

		if a.Start {
			spawn.StartedAt, spawn.Attempt = &now, &run.created.Attempt
		}

		// guarded on the log's end, the node before the first step's, and on invocation 0, which a
		// DAG run, never assigned, stays on
		if _, err := vc.createTasks(ctx, pc.Namespace.TenantID, pc.Namespace.Namespace, nil, &spawn, tasks); err != nil {
			return err
		}

		latest += int64(len(tasks))
	}

	// each gate after the steps, guarded on the log's end as they are: one that fails is decided
	// again once the steps written are read back
	for _, gate := range gates {
		gate.NodeID = latest + 1

		if err := vc.registerWaitEntry(ctx, pc.Namespace.TenantID, pc.Namespace.Namespace, DurableSpawn{TaskID: a.TaskID, DAG: true}, latest, gate, now); err != nil {
			return err
		}

		latest++
	}

	return nil
}

func (r *schedulerRepository) finishDAG(ctx context.Context, vc *viewController, pc PassContext, a DAGAdvance) error {
	run, err := r.readDAGRun(ctx, vc, pc, a)

	if err != nil {
		return err
	}

	opts := FinalizeTaskOpts{TaskID: a.TaskID, Status: a.Done.Status, IsDurable: true, Waiter: run.created.Waiter, Reason: cmp.Or(a.Done.Reason, "dag")}

	switch a.Done.Status {
	case TaskFinalStatusCompleted:
		if opts.Payload, err = dagOutput(run.steps); err != nil {
			return err
		}
	case TaskFinalStatusFailed:
		msg := "DAG step " + a.Done.FailedStep + " failed"

		if e, ok := run.steps[a.Done.FailedStep]; ok && e.Satisfied {
			msg = string(e.Payload)
		}

		// the body is the error, as a failed task's is: what a durable parent waiting on the run reads
		opts.ErrorMessage, opts.Payload, opts.StepErrors = &msg, []byte(msg), dagStepErrors(run.steps)
	case TaskFinalStatusCancelled:
		msg := repository.TaskCancelledErrorMessage
		opts.ErrorMessage = &msg
	}

	_, _, err = vc.finalize(ctx, pc.Namespace.TenantID, pc.Placement, opts)

	return err
}

// dagStep is the version's step of the readable id, and its index among the steps, v1's child index:
// the on-failure step comes last.
func dagStep(cfg *TaskConfig, name string) (*TaskConfig, int32) {
	if i := slices.IndexFunc(cfg.Steps, func(s *TaskConfig) bool { return s.StepReadableID == name }); i >= 0 {
		return cfg.Steps[i], int32(i) // nolint:gosec // a DAG has far fewer steps than int32 holds
	}

	if cfg.OnFailure != nil && cfg.OnFailure.StepReadableID == name {
		return cfg.OnFailure, int32(len(cfg.Steps)) // nolint:gosec // as above
	}

	return nil, 0
}

// dagStepTask is the task a step of the run is created as, at the node: final already when the
// step is skipped or cancelled.
func dagStepTask(run *dagRun, runID uuid.UUID, s DAGStep, step *TaskConfig, index int32, input []byte, node int64) (CreateTaskOpts, error) {
	id, err := uuid.NewV7()

	if err != nil {
		return CreateTaskOpts{}, err
	}

	key := DAGStepKey(step.ActionID)

	t := CreateTaskOpts{
		ID:                 id,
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
		NodeID:              node,
		EntryKey:            key,
		Attempt:             run.created.Attempt,
	}

	switch {
	case s.Cancelled:
		msg := repository.TaskCancelledErrorMessage
		t.Final = &CreatedFinal{Status: TaskFinalStatusCancelled, Error: &msg}
	case s.Skipped:
		// completed with no output, as v1 shows a skipped step
		t.Final = &CreatedFinal{Status: TaskFinalStatusCompleted, Payload: wrapStepOutput(s.Name, []byte("{}")), Skipped: true}
	default:
		// a step whose concurrency keys or rate limits cannot be evaluated over its input fails,
		// as in v1, and the run goes on to its end; refused, it would be decided on again forever
		if _, _, err := evalPolicies(&t); err != nil {
			msg := err.Error()
			t.Final = &CreatedFinal{Status: TaskFinalStatusFailed, Payload: []byte(msg), Error: &msg}
		}
	}

	return t, nil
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
	out := unwrapStepOutput(e.Payload)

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

// dagOutput is a completed DAG run's output, v1's: each step's under its readable id, {"skipped":
// true} for a step that was skipped and {"cancelled": true} for one that was cancelled.
func dagOutput(steps map[string]*DurableLogEntry) ([]byte, error) {
	out := make(map[string]json.RawMessage, len(steps))

	for name, e := range steps {
		switch {
		case e.Skipped:
			out[name] = json.RawMessage(`{"skipped":true}`)
		case e.Status == string(TaskFinalStatusCancelled):
			out[name] = json.RawMessage(`{"cancelled":true}`)
		case e.Satisfied && e.Status == string(TaskFinalStatusCompleted):
			out[name] = unwrapStepOutput(e.Payload)
		}
	}

	return json.Marshal(out)
}

// wrapStepOutput is a step's output as a completed task's body: {name: output}.
func wrapStepOutput(name string, output []byte) []byte {
	body, _ := json.Marshal(map[string]json.RawMessage{name: output})

	return body
}

// unwrapStepOutput is a step's output as the worker returned it, from its {name: output} body.
func unwrapStepOutput(body []byte) []byte {
	var wrapped map[string]json.RawMessage

	if err := json.Unmarshal(body, &wrapped); err != nil || len(wrapped) != 1 {
		return body
	}

	for _, out := range wrapped {
		return out
	}

	return body
}
