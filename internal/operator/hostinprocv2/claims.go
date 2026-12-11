package hostinprocv2

import (
	"context"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/internal/operator/claimer"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type claims struct {
	claimer.Claims
}

// Claims marks every DAG row the query returns as held by this dispatcher. A DAG row runs on every
// live dispatcher, and the query counts a dispatcher as its host by a v1 worker of it, which a
// session on this host does not register: without the mark, the claimer would tear the operator
// down on every poll.
func Claims(c claimer.Claims) claimer.Claims {
	return claims{c}
}

func (c claims) ClaimOperators(ctx context.Context, dispatcherId uuid.UUID, opts repository.ClaimOperatorsOpts) ([]*sqlcv1.ClaimOperatorsRow, error) {
	rows, err := c.Claims.ClaimOperators(ctx, dispatcherId, opts)

	for _, row := range rows {
		if row.V1Operator.Kind == sqlcv1.V1OperatorKindDAG {
			row.Held = true
		}
	}

	return rows, err
}
