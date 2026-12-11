package workflows

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/config/database"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type scheduledListStub struct {
	repository.WorkflowScheduleRepository
	filters map[string]interface{}
}

func (s *scheduledListStub) ListScheduledWorkflows(_ context.Context, _ uuid.UUID, opts *repository.ListScheduledWorkflowsOpts) ([]*sqlcv1.ListScheduledWorkflowsRow, int64, error) {
	s.filters = opts.AdditionalMetadata
	return nil, 0, nil
}
func TestListSchedulesWithTimestampMetadata(t *testing.T) {
	schedules := &scheduledListStub{}
	svc := NewWorkflowService(&server.ServerConfig{Layer: &database.Layer{V1: repositoryStub{schedules: schedules}}})
	ctx := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/", nil), httptest.NewRecorder())
	ctx.Set("tenant", &sqlcv1.Tenant{ID: uuid.New()})
	filters := []string{"date:2026-01-01T12:30:00Z"}
	resp, err := svc.WorkflowScheduledList(ctx, gen.WorkflowScheduledListRequestObject{Params: gen.WorkflowScheduledListParams{AdditionalMetadata: &filters}})
	require.NoError(t, err)
	require.IsType(t, gen.WorkflowScheduledList200JSONResponse{}, resp)
	require.Equal(t, map[string]interface{}{"date": "2026-01-01T12:30:00Z"}, schedules.filters)
}
