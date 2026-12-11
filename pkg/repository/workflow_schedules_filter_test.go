//go:build !e2e && !load && !rampup && !integration

package repository

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestListSchedulesByParentWorkflowRun(t *testing.T) {
	pool, cleanup := setupPostgresWithMigration(t)
	defer cleanup()
	ctx := context.Background()
	workflows, schedules, _ := newAllocatedResourcesTestRepos(pool)
	wf, err := workflows.PutWorkflowVersion(ctx, internalTenantId, minimalWorkflowOpts("schedule-by-parent", "v1", nil))
	require.NoError(t, err)
	parent := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO "WorkflowRun" (id, "tenantId", "workflowVersionId") VALUES ($1, $2, $3)`, parent, internalTenantId, wf.WorkflowVersion.ID)
	require.NoError(t, err)
	schedule, err := schedules.CreateScheduledWorkflow(ctx, internalTenantId, &CreateScheduledWorkflowRunForWorkflowOpts{WorkflowId: wf.WorkflowVersion.WorkflowId, ScheduledTrigger: time.Now().Add(time.Hour)})
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE "WorkflowTriggerScheduledRef" SET "parentWorkflowRunId" = $1 WHERE id = $2`, parent, schedule.ID)
	require.NoError(t, err)
	rows, count, err := schedules.ListScheduledWorkflows(ctx, internalTenantId, &ListScheduledWorkflowsOpts{ParentWorkflowRunId: &parent})
	require.NoError(t, err)
	require.EqualValues(t, 1, count)
	require.Len(t, rows, 1)
	require.Equal(t, schedule.ID, rows[0].ID)
	rows, count, err = schedules.ListScheduledWorkflows(ctx, internalTenantId, &ListScheduledWorkflowsOpts{ParentWorkflowRunId: &schedule.ID})
	require.NoError(t, err)
	require.Zero(t, count)
	require.Empty(t, rows)
}
