//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/cel"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func TestProcessCELExpressionsFailedEvaluationIsNotMatched(t *testing.T) {
	evaluator, err := cel.NewBoolExprEvaluator()
	require.NoError(t, err)

	logger := zerolog.Nop()
	repo := &sharedRepository{boolExprEvaluator: evaluator, l: &logger}

	input := map[string]interface{}{"text": strings.Repeat("a", 11_000)}
	data, err := json.Marshal(input)
	require.NoError(t, err)

	event := CandidateEventMatch{ID: uuid.New(), Key: "document:created", Data: data}

	failing := &sqlcv1.ListMatchConditionsForEventRow{
		ID:         1,
		EventKey:   event.Key,
		Expression: pgtype.Text{String: `input.text.contains(input.text)`, Valid: true},
	}
	matching := &sqlcv1.ListMatchConditionsForEventRow{
		ID:         2,
		EventKey:   event.Key,
		Expression: pgtype.Text{String: `has(input.text)`, Valid: true},
	}

	_, err = evaluator.EvalBoolExpr(context.Background(), failing.Expression.String, map[string]interface{}{"input": input})
	require.ErrorContains(t, err, "cost limit exceeded")

	matches, err := repo.processCELExpressions(
		context.Background(),
		[]CandidateEventMatch{event},
		[]*sqlcv1.ListMatchConditionsForEventRow{failing, matching},
		sqlcv1.V1EventTypeUSER,
	)
	require.NoError(t, err)
	require.Equal(t, map[uuid.UUID][]*sqlcv1.ListMatchConditionsForEventRow{event.ID: {matching}}, matches)
}
