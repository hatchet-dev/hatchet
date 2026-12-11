package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/hatchet-dev/hatchet/internal/operator/claimer"
	"github.com/hatchet-dev/hatchet/internal/operator/hostinproc"
	"github.com/hatchet-dev/hatchet/internal/operator/hostinprocv2"
	adminv1 "github.com/hatchet-dev/hatchet/internal/services/admin/v1"
	"github.com/hatchet-dev/hatchet/internal/services/dispatcher"
	dispatcherv2 "github.com/hatchet-dev/hatchet/internal/services/dispatcher/v2"
	"github.com/hatchet-dev/hatchet/internal/services/operatorsvc"
	"github.com/hatchet-dev/hatchet/pkg/config/server"
	"github.com/hatchet-dev/hatchet/pkg/operator"
	"github.com/hatchet-dev/hatchet/pkg/operator/dagoperator"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

// operatorStopTimeout bounds the claimer's teardown of every hosted operator at shutdown.
const operatorStopTimeout = 60 * time.Second

// inprocOperators is the engine's in-process operator runtime: the one host every operator
// hosted in this dispatcher process opens its sessions on (the claimed operators and the
// serverless operator alike), and the stop that pauses, drains and closes the claimed
// operators, then the host and its service. The serverless operator closes its own sessions
// before stop runs.
type inprocOperators struct {
	host *hostinproc.Host
	stop func() error
}

// startOperatorClaimer hosts the operators this dispatcher claims inside the engine process:
// the in-process host over the engine's operator session logic, and the claimer that opens an
// operator on it for every claimed row, by the row's kind. The stop it returns blocks until
// every claimed operator is torn down; the caller runs it before the dispatcher drains its
// workers so the operators' events still have somewhere to go.
func startOperatorClaimer(sc *server.ServerConfig, d *dispatcher.DispatcherImpl, dv2 *dispatcherv2.Dispatcher, adminv1Svc adminv1.AdminService, streamsSvc operatorsvc.StreamsBackend) (*inprocOperators, error) {
	l := sc.Logger.With().Str("service", "operator-claimer").Logger()

	svc, err := operatorsvc.New(
		operatorsvc.WithOperatorStore(sc.V1.Operators()),
		operatorsvc.WithWorkerStore(sc.V1.Workers()),
		operatorsvc.WithDispatcherBackend(operatorsvc.NewDispatcherBackend(d)),
		operatorsvc.WithStreamsBackend(streamsSvc),
		operatorsvc.WithDispatcherId(d.DispatcherId()),
		operatorsvc.WithLogger(&l),
		operatorsvc.WithValidator(sc.Validator),
		operatorsvc.WithAnalytics(sc.Analytics),
		operatorsvc.WithMaxActionsPerOperator(sc.Runtime.GRPCOperatorMaxActionsPerOperator),
	)

	if err != nil {
		return nil, fmt.Errorf("could not create operator service: %w", err)
	}

	host, err := hostinproc.New(
		hostinproc.WithService(svc),
		hostinproc.WithTenantStore(sc.V1.Tenant()),
		hostinproc.WithHeartbeatStore(sc.V1.Workers()),
		hostinproc.WithAdminService(adminv1Svc),
		hostinproc.WithWorkflowStore(sc.V1.Workflows()),
		hostinproc.WithLogger(&l),
	)

	if err != nil {
		_ = svc.Cleanup()
		return nil, fmt.Errorf("could not create in-process operator host: %w", err)
	}

	var claimedHost operator.Host = host
	var claims claimer.Claims = sc.V1.Operators()
	dagFactory := claimer.DAGFactory(&l, dagoperator.V1Store(sc.V1), d, sc.Runtime.DagOperatorDefaultSlots)

	// the v2 engine's DAG runs are the DAG operator's, on the v2 dispatcher
	if sc.Runtime.V2Engine {
		claimedHost = hostinprocv2.New(dv2, &l)
		claims = hostinprocv2.Claims(claims)
		dagFactory = claimer.DAGFactory(&l, hostinprocv2.Store(sc.V2, sc.V1.Matches().EvalBoolExpr), dv2, sc.Runtime.DagOperatorDefaultSlots)
	}

	c, err := claimer.New(
		claimer.WithHost(claimedHost),
		claimer.WithClaims(claims),
		claimer.WithDispatcherId(d.DispatcherId()),
		claimer.WithFactory(sqlcv1.V1OperatorKindDAG, dagFactory),
		claimer.WithLogger(&l),
	)

	if err != nil {
		host.Close()
		_ = svc.Cleanup()

		return nil, fmt.Errorf("could not create operator claimer: %w", err)
	}

	// The claimer runs on its own context rather than the engine's so that shutdown is
	// ordered by the cleanup chain, not by the engine context's cancellation.
	c.Start(context.Background())

	return &inprocOperators{
		host: host,
		stop: func() error {
			ctx, cancel := context.WithTimeout(context.Background(), operatorStopTimeout)
			defer cancel()

			c.Stop(ctx)
			host.Close()

			return svc.Cleanup()
		},
	}, nil
}
