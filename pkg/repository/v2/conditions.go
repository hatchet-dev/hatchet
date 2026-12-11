package v2

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/internal/enumerables"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

var boolExprEvaluator = sync.OnceValues(cel.NewBoolExprEvaluator)

// The actions of a step's conditions: QUEUE once its wait_for is satisfied, SKIP or CANCEL once its
// skip_if or cancel_if is. Of conditions satisfied at once, cancelling beats skipping beats running.
const (
	GateQueue  = string(sqlcv2.V2WaitActionQUEUE)
	GateSkip   = string(sqlcv2.V2WaitActionSKIP)
	GateCancel = string(sqlcv2.V2WaitActionCANCEL)
)

// GateActions are the actions in the order they win.
var GateActions = []string{GateCancel, GateSkip, GateQueue}

// stepGate decides a step once its parents are done: its action, if its conditions decide it now,
// else the sleeps and user events it waits on. A parent condition is decided by matched; one that
// holds satisfies its or-group, one that does not can never satisfy it. An or-group left with
// neither is dropped, as is a satisfied one: what is left is the rest each action waits for.
//
// The step runs at once unless its wait_for has a sleep or user event left: skip_if and cancel_if
// only decide a step that waits.
func stepGate(conds []WaitConditionOpts, matched func(WaitConditionOpts) bool, now time.Time) (string, []WaitCondition) {
	held := enumerables.Filter(conds, func(c WaitConditionOpts) bool {
		return c.Kind == sqlcv2.V2TaskVersionWaitKindPARENTOVERRIDE && matched(c)
	})
	satisfied := enumerables.ToSet(held, groupOf)
	byAction := enumerables.GroupBy(conds, gateActionOf)

	for _, action := range []string{GateCancel, GateSkip} {
		group := byAction[action]

		if len(group) > 0 && !slices.ContainsFunc(group, func(c WaitConditionOpts) bool { return !enumerables.HasKey(satisfied, groupOf(c)) }) {
			return action, nil
		}
	}

	waits := enumerables.FlatMap(conds, func(c WaitConditionOpts) []WaitCondition {
		if enumerables.HasKey(satisfied, groupOf(c)) {
			return nil
		}

		return waitOf(c, now)
	})

	if !slices.ContainsFunc(waits, func(w WaitCondition) bool { return w.Action == GateQueue }) {
		return GateQueue, nil
	}

	return "", waits
}

// gateGroup is an or-group of one action's conditions.
type gateGroup struct {
	action string
	group  uuid.UUID
}

func groupOf(c WaitConditionOpts) gateGroup {
	return gateGroup{action: gateActionOf(c), group: c.OrGroupID}
}

// gateActionOf is the condition's action, a step's wait_for being QUEUE whether it says so or not.
func gateActionOf(c WaitConditionOpts) string {
	if c.Action == sqlcv2.V2WaitActionCREATE {
		return GateQueue
	}

	return string(c.Action)
}

// waitOf is what a sleep or user event condition waits on, none for a parent condition: it was
// decided when the gate was.
func waitOf(c WaitConditionOpts, now time.Time) []WaitCondition {
	w := WaitCondition{ReadableDataKey: c.ReadableDataKey, Action: gateActionOf(c), OrGroupID: c.OrGroupID}

	switch {
	case c.Kind == sqlcv2.V2TaskVersionWaitKindSLEEP && c.SleepDuration != nil:
		until := now.Add(*c.SleepDuration)
		w.Kind, w.SleepUntil = sqlcv2.V2WaitKindSLEEP, &until
		w.SleepFor = fmt.Sprintf("%ds", int64(c.SleepDuration.Round(time.Second)/time.Second))
	case c.Kind == sqlcv2.V2TaskVersionWaitKindUSEREVENT && c.EventKey != nil:
		w.Kind, w.EventKey = sqlcv2.V2WaitKindUSEREVENT, *c.EventKey

		if c.Expression != nil {
			w.Expression = *c.Expression
		}
	default:
		return nil
	}

	return []WaitCondition{w}
}

// parentMatched evaluates a parent condition over the parent's output, from the run's steps. A
// condition that cannot be evaluated, its parent not completed or the expression failing on its
// output, does not hold.
func parentMatched(ctx context.Context, steps map[string]*DurableLogEntry) func(WaitConditionOpts) bool {
	return func(c WaitConditionOpts) bool {
		if c.ParentReadableID == nil {
			return false
		}

		e, ok := steps[*c.ParentReadableID]

		if !ok || !e.Satisfied || e.Status != string(TaskFinalStatusCompleted) {
			return false
		}

		output := map[string]any{"skipped": true}

		if !e.Skipped {
			output = map[string]any{}

			if out := unwrapStepOutput(e.Payload); len(out) > 0 {
				if err := json.Unmarshal(out, &output); err != nil || output == nil {
					output = map[string]any{}
				}
			}
		}

		expr := "true"

		if c.Expression != nil && *c.Expression != "" {
			expr = *c.Expression
		}

		eval, err := boolExprEvaluator()

		if err != nil {
			return false
		}

		ok, err = eval.EvalBoolExpr(ctx, expr, map[string]any{"output": output})

		return err == nil && ok
	}
}

// EventMatches evaluates a user event condition's expression over the event's payload, as input.
// An expression over a payload that is not an object, or that fails to evaluate, does not match.
func EventMatches(ctx context.Context, expr string, payload json.RawMessage) bool {
	input := map[string]any{}

	if len(payload) > 0 {
		if err := json.Unmarshal(payload, &input); err != nil || input == nil {
			return false
		}
	}

	eval, err := boolExprEvaluator()

	if err != nil {
		return false
	}

	ok, err := eval.EvalBoolExpr(ctx, expr, map[string]any{"input": input, "output": map[string]any{}})

	return err == nil && ok
}
