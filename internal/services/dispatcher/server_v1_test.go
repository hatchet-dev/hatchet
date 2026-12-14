//go:build !e2e && !load && !rampup && !integration

package dispatcher

import (
	"testing"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// TestDagStepTriggerPriority verifies that child step triggers inherit priority only from
// child_task_priority, never from the orchestrator's resolved priority.
func TestDagStepTriggerPriority(t *testing.T) {
	t.Run("resolved orchestrator priority does not leak to children", func(t *testing.T) {
		task := &sqlcv1.FlattenExternalIdsRow{
			Priority:          pgtype.Int4{Int32: 1, Valid: true},
			ChildTaskPriority: pgtype.Int4{},
		}

		require.Nil(t, dagStepTriggerPriority(task))
	})

	t.Run("explicit trigger priority propagates to children", func(t *testing.T) {
		task := &sqlcv1.FlattenExternalIdsRow{
			Priority:          pgtype.Int4{Int32: 1, Valid: true},
			ChildTaskPriority: pgtype.Int4{Int32: 3, Valid: true},
		}

		got := dagStepTriggerPriority(task)
		require.NotNil(t, got)
		require.Equal(t, int32(3), *got)
	})

	t.Run("nil task yields nil", func(t *testing.T) {
		require.Nil(t, dagStepTriggerPriority(nil))
	})
}
