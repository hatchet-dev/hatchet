package partition

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/go-co-op/gocron/v2"
	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/internal/gocronutils"
	"github.com/hatchet-dev/hatchet/pkg/cleanup"

	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/telemetry"
)

const (
	heartbeatTimeout = time.Second * 5

	// heartbeatInterval and rebalanceInactiveInterval, with the 20 second staleness threshold in the
	// rebalance statements, bound how long a tenant stays on the partition of a process that died
	// without running its cleanups: up to the threshold plus one rebalance interval.
	heartbeatInterval         = time.Second * 5
	rebalanceInactiveInterval = time.Second * 10
)

type Partition struct {
	controllerPartitionId string
	workerPartitionId     string
	schedulerPartitionId  string

	controllerCron gocron.Scheduler
	workerCron     gocron.Scheduler
	schedulerCron  gocron.Scheduler

	repo v1.TenantRepository
	l    *zerolog.Logger

	controllerMu sync.Mutex
	workerMu     sync.Mutex
	schedulerMu  sync.Mutex
}

func NewPartition(l *zerolog.Logger, repo v1.TenantRepository) (*Partition, error) {
	s1, err := gocron.NewScheduler(gocron.WithLocation(time.UTC))

	if err != nil {
		return nil, err
	}

	s2, err := gocron.NewScheduler(gocron.WithLocation(time.UTC))

	if err != nil {
		return nil, err
	}

	s3, err := gocron.NewScheduler(gocron.WithLocation(time.UTC))

	if err != nil {
		return nil, err
	}

	return &Partition{
		repo:           repo,
		l:              l,
		controllerCron: s1,
		workerCron:     s2,
		schedulerCron:  s3,
	}, nil
}

func (p *Partition) GetControllerPartitionId() string {
	return p.controllerPartitionId
}

func (p *Partition) GetWorkerPartitionId() string {
	return p.workerPartitionId
}

func (p *Partition) GetSchedulerPartitionId() string {
	return p.schedulerPartitionId
}

func (p *Partition) AddCleanupMethods(cleanup *cleanup.Cleanup) {
	cleanup.Add(
		p.controllerCron.Shutdown,
		"partitioner controller cron",
	)
	cleanup.Add(
		p.workerCron.Shutdown,
		"partitioner worker cron",
	)
	cleanup.Add(
		p.schedulerCron.Shutdown,
		"partitioner scheduler cron",
	)

	cleanup.Add(
		func() error {
			time.Sleep(heartbeatTimeout)
			return nil
		},
		"partitioner heartbeat timeout",
	)
}

func (p *Partition) StartControllerPartition(ctx context.Context) (func() error, error) {
	partitionId, err := p.repo.CreateControllerPartition(ctx)

	if err != nil {
		return nil, err
	}

	cleanup := func() error {
		deleteCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		err = p.repo.DeleteControllerPartition(deleteCtx, p.GetControllerPartitionId())

		if err != nil {
			return fmt.Errorf("could not delete controller partition: %w", err)
		}

		return p.repo.RebalanceAllControllerPartitions(deleteCtx)
	}

	p.controllerPartitionId = partitionId

	// start the schedules
	_, err = gocronutils.NewJitteredDurationJob(
		p.controllerCron,
		heartbeatInterval,
		gocron.NewTask(
			p.runControllerPartitionHeartbeat(ctx), // nolint: errcheck
		),
	)

	if err != nil {
		return nil, fmt.Errorf("could not create controller partition heartbeat job: %w", err)
	}

	// rebalance partitions 10 seconds after startup
	_, err = p.controllerCron.NewJob(
		gocron.OneTimeJob(
			gocron.OneTimeJobStartDateTime(time.Now().Add(time.Second*10)),
		),
		gocron.NewTask(
			func() {
				rebalanceAllControllerPartitions(ctx, p.l, p.repo) // nolint: errcheck
			},
		),
	)

	if err != nil {
		return nil, fmt.Errorf("could not create rebalance all controller partitions job: %w", err)
	}

	_, err = gocronutils.NewJitteredDurationJob(
		p.controllerCron,
		rebalanceInactiveInterval,
		gocron.NewTask(
			func() {
				rebalanceInactiveControllerPartitions(ctx, p.l, p.repo) // nolint: errcheck
			},
		),
	)

	if err != nil {
		return nil, fmt.Errorf("could not create rebalance inactive controller partitions job: %w", err)
	}

	p.controllerCron.Start()

	rebalanceInactiveControllerPartitions(ctx, p.l, p.repo) // nolint: errcheck

	return cleanup, nil
}

func (p *Partition) GetInternalTenantForController(ctx context.Context) (*sqlcv1.Tenant, error) {
	ctx, span := telemetry.NewSpan(ctx, "Partition.GetInternalTenantForController")
	telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "controller_partition.id", Value: p.controllerPartitionId})
	defer span.End()

	return p.repo.GetInternalTenantForController(ctx, p.GetControllerPartitionId())
}

func (p *Partition) ListTenantsForController(ctx context.Context) ([]uuid.UUID, error) {
	return p.repo.ListTenantsByControllerPartition(ctx, p.GetControllerPartitionId())
}

// ListV2TenantsForController is the controller partition's tenants on the v2 engine, which
// ListTenantsForController leaves out.
func (p *Partition) ListV2TenantsForController(ctx context.Context) ([]uuid.UUID, error) {
	return p.repo.ListV2TenantsByControllerPartition(ctx, p.GetControllerPartitionId())
}

func (p *Partition) ListTenantsForScheduler(ctx context.Context) ([]*sqlcv1.Tenant, error) {
	return p.repo.ListTenantsBySchedulerPartition(ctx, p.GetSchedulerPartitionId())
}

func (p *Partition) ListTenantsForWorkerPartition(ctx context.Context) ([]*sqlcv1.Tenant, error) {
	return p.repo.ListTenantsByWorkerPartition(ctx, p.GetWorkerPartitionId())
}

func (p *Partition) runControllerPartitionHeartbeat(ctx context.Context) func() {
	return func() {
		if !p.controllerMu.TryLock() {
			p.l.Warn().Ctx(ctx).Str("controller_partition_id", p.controllerPartitionId).Msg("could not acquire lock on controller partition")
			return
		}

		defer p.controllerMu.Unlock()

		ctx, cancel := context.WithTimeout(ctx, heartbeatTimeout)
		defer cancel()

		ctx, span := telemetry.NewSpan(ctx, "run-controller-partition-heartbeat")
		telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "controller_partition.id", Value: p.controllerPartitionId})
		defer span.End()

		p.l.Debug().Ctx(ctx).Str("controller_partition_id", p.controllerPartitionId).Msg("running controller partition heartbeat")

		partitionId, err := p.repo.UpdateControllerPartitionHeartbeat(ctx, p.GetControllerPartitionId())

		if err != nil {
			p.l.Err(err).Ctx(ctx).Str("controller_partition_id", p.controllerPartitionId).Msg("could not heartbeat partition")
			return
		}

		if partitionId != p.GetControllerPartitionId() {
			p.controllerPartitionId = partitionId
		}
	}
}

func (p *Partition) StartSchedulerPartition(ctx context.Context) (func() error, error) {
	partitionId, err := p.repo.CreateSchedulerPartition(ctx)

	if err != nil {
		return nil, err
	}

	cleanup := func() error {
		deleteCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		err = p.repo.DeleteSchedulerPartition(deleteCtx, p.GetSchedulerPartitionId())

		if err != nil {
			return fmt.Errorf("could not delete scheduler partition: %w", err)
		}

		return p.repo.RebalanceAllSchedulerPartitions(deleteCtx)
	}

	p.schedulerPartitionId = partitionId

	// start the schedules
	_, err = gocronutils.NewJitteredDurationJob(
		p.schedulerCron,
		heartbeatInterval,
		gocron.NewTask(
			p.runSchedulerPartitionHeartbeat(ctx), // nolint: errcheck
		),
	)

	if err != nil {
		return nil, fmt.Errorf("could not create scheduler partition heartbeat job: %w", err)
	}

	// rebalance partitions 10 seconds after startup
	_, err = p.schedulerCron.NewJob(
		gocron.OneTimeJob(
			gocron.OneTimeJobStartDateTime(time.Now().Add(time.Second*10)),
		),
		gocron.NewTask(
			func() {
				rebalanceAllSchedulerPartitions(ctx, p.l, p.repo) // nolint: errcheck
			},
		),
	)

	if err != nil {
		return nil, fmt.Errorf("could not create rebalance all scheduler partitions job: %w", err)
	}

	_, err = gocronutils.NewJitteredDurationJob(
		p.schedulerCron,
		rebalanceInactiveInterval,
		gocron.NewTask(
			func() {
				rebalanceInactiveSchedulerPartitions(ctx, p.l, p.repo) // nolint: errcheck
			},
		),
	)

	if err != nil {
		return nil, fmt.Errorf("could not create rebalance inactive scheduler partitions job: %w", err)
	}

	p.schedulerCron.Start()

	rebalanceInactiveSchedulerPartitions(ctx, p.l, p.repo) // nolint: errcheck

	return cleanup, nil
}

func (p *Partition) runSchedulerPartitionHeartbeat(ctx context.Context) func() {
	return func() {
		if !p.schedulerMu.TryLock() {
			p.l.Warn().Ctx(ctx).Str("scheduler_partition_id", p.schedulerPartitionId).Msg("could not acquire lock on scheduler partition")
			return
		}

		defer p.schedulerMu.Unlock()

		ctx, cancel := context.WithTimeout(ctx, heartbeatTimeout)
		defer cancel()

		ctx, span := telemetry.NewSpan(ctx, "run-scheduler-partition-heartbeat")
		telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "scheduler_partition.id", Value: p.schedulerPartitionId})
		defer span.End()

		p.l.Debug().Ctx(ctx).Str("scheduler_partition_id", p.schedulerPartitionId).Msg("running scheduler partition heartbeat")

		if err := p.repo.UpdateSchedulerPartitionHeartbeat(ctx, p.GetSchedulerPartitionId()); err != nil {
			p.l.Err(err).Ctx(ctx).Str("scheduler_partition_id", p.schedulerPartitionId).Msg("could not heartbeat partition")
		}
	}
}

func (p *Partition) StartTenantWorkerPartition(ctx context.Context) (func() error, error) {
	partitionId, err := p.repo.CreateTenantWorkerPartition(ctx)

	if err != nil {
		return nil, err
	}

	p.workerPartitionId = partitionId

	cleanup := func() error {
		deleteCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		err = p.repo.DeleteTenantWorkerPartition(deleteCtx, p.GetWorkerPartitionId())

		if err != nil {
			return fmt.Errorf("could not delete worker partition: %w", err)
		}

		return p.repo.RebalanceAllTenantWorkerPartitions(deleteCtx)
	}

	// start the schedules
	_, err = gocronutils.NewJitteredDurationJob(
		p.workerCron,
		heartbeatInterval,
		gocron.NewTask(
			p.runTenantWorkerPartitionHeartbeat(ctx), // nolint: errcheck
		),
	)

	if err != nil {
		return nil, fmt.Errorf("could not create controller partition heartbeat job: %w", err)
	}

	// rebalance partitions 30 seconds after startup
	_, err = p.workerCron.NewJob(
		gocron.OneTimeJob(
			gocron.OneTimeJobStartDateTime(time.Now().Add(time.Second*30)),
		),
		gocron.NewTask(
			func() {
				rebalanceAllTenantWorkerPartitions(ctx, p.l, p.repo) // nolint: errcheck
			},
		),
	)

	if err != nil {
		return nil, fmt.Errorf("could not create rebalance all tenant worker partitions job: %w", err)
	}

	_, err = gocronutils.NewJitteredDurationJob(
		p.workerCron,
		rebalanceInactiveInterval,
		gocron.NewTask(
			func() {
				rebalanceInactiveTenantWorkerPartitions(ctx, p.l, p.repo) // nolint: errcheck
			},
		),
	)

	if err != nil {
		return nil, fmt.Errorf("could not create rebalance inactive tenant worker partitions job: %w", err)
	}

	p.workerCron.Start()

	rebalanceInactiveTenantWorkerPartitions(ctx, p.l, p.repo) // nolint: errcheck

	return cleanup, nil
}

func (p *Partition) runTenantWorkerPartitionHeartbeat(ctx context.Context) func() {
	return func() {
		if !p.workerMu.TryLock() {
			p.l.Warn().Ctx(ctx).Str("worker_partition_id", p.workerPartitionId).Msg("could not acquire lock on worker partition")
			return
		}

		defer p.workerMu.Unlock()

		ctx, cancel := context.WithTimeout(ctx, heartbeatTimeout)
		defer cancel()

		ctx, span := telemetry.NewSpan(ctx, "run-worker-partition-heartbeat")
		telemetry.WithAttributes(span, telemetry.AttributeKV{Key: "worker_partition.id", Value: p.workerPartitionId})
		defer span.End()

		p.l.Debug().Ctx(ctx).Str("worker_partition_id", p.workerPartitionId).Msg("running worker partition heartbeat")

		partitionId, err := p.repo.UpdateWorkerPartitionHeartbeat(ctx, p.GetWorkerPartitionId())

		if err != nil {
			p.l.Err(err).Ctx(ctx).Str("worker_partition_id", p.workerPartitionId).Msg("could not heartbeat partition")
			return
		}

		if partitionId != p.GetWorkerPartitionId() {
			p.workerPartitionId = partitionId
		}
	}
}

func rebalanceAllControllerPartitions(ctx context.Context, l *zerolog.Logger, r v1.TenantRepository) error {
	err := r.RebalanceAllControllerPartitions(ctx)

	if err != nil {
		l.Err(err).Msg("could not rebalance controller partitions")
	}

	return err
}

func rebalanceAllTenantWorkerPartitions(ctx context.Context, l *zerolog.Logger, r v1.TenantRepository) error {
	err := r.RebalanceAllTenantWorkerPartitions(ctx)

	if err != nil {
		l.Err(err).Msg("could not rebalance tenant worker partitions")
	}

	return err
}

func rebalanceInactiveControllerPartitions(ctx context.Context, l *zerolog.Logger, r v1.TenantRepository) error {
	err := r.RebalanceInactiveControllerPartitions(ctx)

	if err != nil {
		l.Err(err).Msg("could not rebalance inactive controller partitions")
	}

	return err
}

func rebalanceInactiveTenantWorkerPartitions(ctx context.Context, l *zerolog.Logger, r v1.TenantRepository) error {
	err := r.RebalanceInactiveTenantWorkerPartitions(ctx)

	if err != nil {
		l.Err(err).Msg("could not rebalance inactive tenant worker partitions")
	}

	return err
}

func rebalanceAllSchedulerPartitions(ctx context.Context, l *zerolog.Logger, r v1.TenantRepository) error {
	err := r.RebalanceAllSchedulerPartitions(ctx)

	if err != nil {
		l.Err(err).Msg("could not rebalance scheduler partitions")
	}

	return err
}

func rebalanceInactiveSchedulerPartitions(ctx context.Context, l *zerolog.Logger, r v1.TenantRepository) error {
	err := r.RebalanceInactiveSchedulerPartitions(ctx)

	if err != nil {
		l.Err(err).Msg("could not rebalance inactive scheduler partitions")
	}

	return err
}
