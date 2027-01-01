package grpc

import (
	"slices"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	grpcgo "google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/hatchet-dev/hatchet/internal/services/admin"
	admincontracts "github.com/hatchet-dev/hatchet/internal/services/admin/contracts"
	adminv1 "github.com/hatchet-dev/hatchet/internal/services/admin/v1"
	"github.com/hatchet-dev/hatchet/internal/services/dispatcher"
	dispatchercontracts "github.com/hatchet-dev/hatchet/internal/services/dispatcher/contracts"
	"github.com/hatchet-dev/hatchet/internal/services/grpcoperator"
	"github.com/hatchet-dev/hatchet/internal/services/ingestor"
	eventcontracts "github.com/hatchet-dev/hatchet/internal/services/ingestor/contracts"
	"github.com/hatchet-dev/hatchet/internal/services/otelcol"
	v1contracts "github.com/hatchet-dev/hatchet/internal/services/shared/proto/v1"
	"github.com/hatchet-dev/hatchet/internal/services/streams"
)

// The services have no dependencies, so an RPC that runs v1 code for an opted-in tenant fails here.
func TestEveryRPCSendsOptedInTenantsToV2(t *testing.T) {
	l := zerolog.Nop()
	collector, err := otelcol.NewOTelCollector(otelcol.WithRepository(fakeRepository{}), otelcol.WithLogger(&l))
	require.NoError(t, err)

	addr := startServerWith(t, &dispatcher.DispatcherImpl{}, 0,
		WithDispatcherV1(&dispatcher.DispatcherServiceImpl{}),
		WithIngestor(&ingestor.IngestorImpl{}),
		WithAdmin(&admin.AdminServiceImpl{}),
		WithAdminV1(&adminv1.AdminServiceImpl{}),
		WithStreamsV1(&streams.ServiceImpl{}),
		WithOperatorService(&grpcoperator.OperatorServiceImpl{}),
		WithOTelCollector(collector),
	)

	conn, err := grpcgo.NewClient(addr, grpcgo.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	procedures := []string{traceServiceExportProcedure}

	for _, file := range []protoreflect.FileDescriptor{
		eventcontracts.File_events_proto,
		dispatchercontracts.File_dispatcher_proto,
		admincontracts.File_workflows_proto,
		v1contracts.File_v1_dispatcher_proto,
		v1contracts.File_v1_workflows_proto,
		v1contracts.File_v1_streams_proto,
		v1contracts.File_v1_operator_proto,
	} {
		service := file.Services().Get(0)
		for i := range service.Methods().Len() {
			procedures = append(procedures, "/"+string(service.FullName())+"/"+string(service.Methods().Get(i).Name()))
		}
	}

	// The v2 handlers that are implemented answer the empty request with a validation error.
	implemented := map[string]string{"/v1.AdminService/PutWorkflow": "a workflow needs at least one task"}

	// Without dependencies, these v2 handlers fail in the same way as the v1 ones.
	untestable := []string{
		"/Dispatcher/Register",
		"/Dispatcher/Listen",
		"/Dispatcher/ListenV2",
		"/Dispatcher/Heartbeat",
		"/Dispatcher/SendStepActionEvent",
		"/Dispatcher/Unsubscribe",
		"/Dispatcher/UpsertWorkerLabels",
		"/Dispatcher/GetVersion",
		"/Dispatcher/SubscribeToWorkflowEvents",
		"/Dispatcher/SubscribeToWorkflowRuns",
		"/v1.V1Dispatcher/DurableTask",
		"/v1.AdminService/GetRunDetails",
		"/v1.AdminService/TriggerWorkflowRun",
		"/EventsService/Push",
		"/EventsService/BulkPush",
		"/WorkflowService/TriggerWorkflow",
		"/WorkflowService/BulkTriggerWorkflow",
	}

	for _, procedure := range procedures {
		if slices.Contains(untestable, procedure) {
			continue
		}

		want, ok := implemented[procedure]
		if !ok {
			want = "the v2 engine does not serve this RPC yet"
		}

		stream, err := conn.NewStream(authCtx(t, optedInToken), &grpcgo.StreamDesc{ClientStreams: true, ServerStreams: true}, procedure)
		require.NoError(t, err, procedure)
		_ = stream.SendMsg(&emptypb.Empty{})
		_ = stream.CloseSend()

		err = stream.RecvMsg(&emptypb.Empty{})
		assert.Equal(t, want, status.Convert(err).Message(), procedure)
	}
}
