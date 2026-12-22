package v1

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/hatchet-dev/hatchet/internal/operator/bulkrunactions"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func TestWithoutBulkRunActionTasks(t *testing.T) {
	userTask := &sqlcv1.FlattenExternalIdsRow{StepReadableID: "user-task"}
	tasks := []*sqlcv1.FlattenExternalIdsRow{userTask}

	for _, workflowName := range v1.BulkRunActionWorkflowNames {
		tasks = append(tasks, &sqlcv1.FlattenExternalIdsRow{
			StepReadableID: bulkrunactions.WorkflowVersion(workflowName).Tasks[0].ReadableId,
		})
	}

	assert.Equal(t, []*sqlcv1.FlattenExternalIdsRow{userTask}, withoutBulkRunActionTasks(tasks))
}
