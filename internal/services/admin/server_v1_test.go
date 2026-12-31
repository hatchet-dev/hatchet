package admin

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/pkg/auth/authz"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type fakeTriggers struct {
	v1.Repository
	v1.TriggerRepository
}

func (f fakeTriggers) Triggers() v1.TriggerRepository { return f }

func (fakeTriggers) NewTriggerTaskData(_ context.Context, _ uuid.UUID, req *v1contracts.TriggerWorkflowRequest, _ *sqlcv1.FlattenExternalIdsRow) (*v1.TriggerTaskData, error) {
	return &v1.TriggerTaskData{WorkflowName: req.Name}, nil
}

func TestNewTriggerOptRecordsWhetherAWorkerAsked(t *testing.T) {
	a := &AdminServiceImpl{repov1: fakeTriggers{}}

	for _, tc := range []struct {
		capabilities []string
		want         bool
	}{
		{[]string{authz.WorkerCapability}, true},
		{[]string{"runs:trigger"}, false},
	} {
		ctx := authz.WithPrincipal(context.Background(), authz.TokenPrincipal{Kind: authz.TenantAPIToken, Capabilities: tc.capabilities})

		opt, err := a.newTriggerOpt(ctx, uuid.New(), &v1contracts.TriggerWorkflowRequest{Name: "wf"})
		require.NoError(t, err)
		require.Equal(t, tc.want, opt.TriggeredByWorker, "%v", tc.capabilities)
	}
}
