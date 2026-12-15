package v2

import (
	"context"
	"encoding/json"
	"sync"

	"github.com/hatchet-dev/hatchet/internal/cel"
)

var boolExprEvaluator = sync.OnceValues(cel.NewBoolExprEvaluator)

// EvalBoolExpr evaluates a condition's expression over vars.
func EvalBoolExpr(ctx context.Context, expr string, vars map[string]any) (bool, error) {
	eval, err := boolExprEvaluator()

	if err != nil {
		return false, err
	}

	return eval.EvalBoolExpr(ctx, expr, vars)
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

	ok, err := EvalBoolExpr(ctx, expr, map[string]any{"input": input, "output": map[string]any{}})

	return err == nil && ok
}
