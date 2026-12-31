//go:build !e2e && !load && !rampup && !integration

package cel_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/cel"
)

func TestBoolExprEvaluatorCachesProgramsByExpressionText(t *testing.T) {
	evaluator, err := cel.NewBoolExprEvaluator()
	require.NoError(t, err)

	// The two expressions have the same 64-bit FNV-1a hash.
	first := `input.id == "ab5c523574a9fad4"`
	second := `input.id == "21e9953e6bbb3d8b"`

	vars := map[string]interface{}{
		"input": map[string]interface{}{"id": "21e9953e6bbb3d8b"},
	}

	matched, err := evaluator.EvalBoolExpr(context.Background(), first, vars)
	require.NoError(t, err)
	require.False(t, matched)

	matched, err = evaluator.EvalBoolExpr(context.Background(), second, vars)
	require.NoError(t, err)
	require.True(t, matched)
}
