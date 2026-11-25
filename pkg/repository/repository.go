package repository

import (
	"fmt"
	"time"

	"github.com/hatchet-dev/hatchet/pkg/config/limits"
	"github.com/hatchet-dev/hatchet/pkg/validator"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/rs/zerolog"

	"github.com/hatchet-dev/hatchet/pkg/repository/fairpool"
)

type TaskOperationLimits struct {
	TimeoutLimit         int
	ReassignLimit        int
	RetryQueueLimit      int
	DurableSleepLimit    int
	ReassignUnackedTasks bool
	ChildRunDirectSpawn  bool
}

type Repository interface {
	APIToken() APITokenRepository
	Dispatcher() DispatcherRepository
	DurableEvents() DurableEventsRepository
	Health() HealthRepository
	MessageQueue() MessageQueueRepository
	RateLimit() RateLimitRepository
	Triggers() TriggerRepository
	Tasks() TaskRepository
	Scheduler() SchedulerRepository
	Matches() MatchRepository
	OLAP() OLAPRepository
	OverwriteOLAPRepository(o OLAPRepository)
	Logs() LogLineRepository
	OverwriteLogsRepository(l LogLineRepository)
	Streams() StreamsRepository
	Payloads() PayloadStoreRepository
	OverwriteExternalPayloadStore(o ExternalStore)
	Workers() WorkerRepository
	Workflows() WorkflowRepository
	Ticker() TickerRepository
	Filters() FilterRepository
	ConcurrencyOverview() ConcurrencyOverviewRepository
	Operators() OperatorRepository
	Serverless() ServerlessRepository
	Sandbox() SandboxRepository
	Webhooks() WebhookRepository
	Idempotency() IdempotencyRepository
	IntervalSettings() IntervalSettingsRepository
	PGHealth() PGHealthRepository
	SecurityCheck() SecurityCheckRepository
	Slack() SlackRepository
	SNS() SNSRepository
	TenantInvite() TenantInviteRepository
	TenantLimit() TenantLimitRepository
	TenantEntitlement() TenantEntitlementRepository
	TenantAlertingSettings() TenantAlertingRepository
	Tenant() TenantRepository
	User() UserRepository
	UserSession() UserSessionRepository
	WorkflowSchedules() WorkflowScheduleRepository
	Sync() SyncRepository
	InternalEventOutbox() *InternalEventOutbox
	SetInternalEventOutbox(o *InternalEventOutbox)
}

type repositoryImpl struct {
	apiToken            APITokenRepository
	dispatcher          DispatcherRepository
	durableEvents       DurableEventsRepository
	health              HealthRepository
	messageQueue        MessageQueueRepository
	rateLimit           RateLimitRepository
	triggers            TriggerRepository
	tasks               TaskRepository
	scheduler           SchedulerRepository
	matches             MatchRepository
	olap                OLAPRepository
	logs                LogLineRepository
	streams             StreamsRepository
	workers             WorkerRepository
	workflows           WorkflowRepository
	ticker              TickerRepository
	filters             FilterRepository
	concurrencyOverview ConcurrencyOverviewRepository
	operators           OperatorRepository
	serverless          ServerlessRepository
	sandbox             SandboxRepository
	webhooks            WebhookRepository
	payloadStore        PayloadStoreRepository
	idempotency         IdempotencyRepository
	intervals           IntervalSettingsRepository
	pgHealth            PGHealthRepository
	securityCheck       SecurityCheckRepository
	slack               SlackRepository
	sns                 SNSRepository
	tenantInvite        TenantInviteRepository
	tenantLimit         TenantLimitRepository
	tenantEntitlement   TenantEntitlementRepository
	tenantAlerting      TenantAlertingRepository
	tenant              TenantRepository
	user                UserRepository
	userSession         UserSessionRepository
	workflowSchedules   WorkflowScheduleRepository
	sync                SyncRepository

	shared *sharedRepository
}

func NewRepository(
	pool *fairpool.Pool,
	ddlPool *pgxpool.Pool,
	l *zerolog.Logger,
	cacheDuration time.Duration,
	taskRetentionPeriod, olapRetentionPeriod time.Duration,
	maxInternalRetryCount int32,
	taskLimits TaskOperationLimits,
	payloadStoreOpts PayloadStoreRepositoryOpts,
	statusUpdateBatchSizeLimits StatusUpdateBatchSizeLimits,
	tenantLimitConfig limits.LimitConfigFile,
	enforceLimits bool,
	durableEventBufferOpts DurableEventBufferOpts,
) (Repository, func() error) {
	v := validator.NewDefaultValidator()

	shared, cleanupShared := newSharedRepository(pool, ddlPool, v, l, payloadStoreOpts, tenantLimitConfig, enforceLimits, cacheDuration, taskLimits.ReassignUnackedTasks, taskLimits.ChildRunDirectSpawn)

	mq, cleanupMq := newMessageQueueRepository(shared)

	concurrencyOverview, cleanupConcurrencyOverview := newConcurrencyOverviewRepository(shared)

	durableEvents, cleanupDurableEvents := newDurableEventsRepository(shared, durableEventBufferOpts)

	impl := &repositoryImpl{
		shared:              shared,
		apiToken:            newAPITokenRepository(shared, cacheDuration),
		dispatcher:          newDispatcherRepository(shared),
		durableEvents:       durableEvents,
		health:              newHealthRepository(shared),
		messageQueue:        mq,
		rateLimit:           newRateLimitRepository(shared),
		triggers:            newTriggerRepository(shared),
		tasks:               newTaskRepository(shared, taskRetentionPeriod, maxInternalRetryCount, taskLimits.TimeoutLimit, taskLimits.ReassignLimit, taskLimits.RetryQueueLimit, taskLimits.DurableSleepLimit),
		scheduler:           newSchedulerRepository(shared),
		matches:             newMatchRepository(shared),
		olap:                newOLAPRepository(shared, olapRetentionPeriod, statusUpdateBatchSizeLimits, true),
		logs:                newLogLineRepository(shared),
		streams:             newStreamsRepository(shared),
		workers:             newWorkerRepository(shared),
		workflows:           newWorkflowRepository(shared),
		ticker:              newTickerRepository(shared),
		filters:             newFilterRepository(shared),
		concurrencyOverview: concurrencyOverview,
		operators:           newOperatorRepository(shared),
		serverless:          newServerlessRepository(shared),
		sandbox:             newSandboxRepository(shared),
		webhooks:            newWebhookRepository(shared),
		payloadStore:        shared.payloadStore,
		idempotency:         newIdempotencyRepository(shared),
		intervals:           newIntervalSettingsRepository(shared),
		pgHealth:            newPGHealthRepository(shared),
		securityCheck:       newSecurityCheckRepository(shared),
		slack:               newSlackRepository(shared),
		sns:                 newSNSRepository(shared),
		tenantInvite:        newTenantInviteRepository(shared),
		tenantLimit:         shared.m,
		tenantEntitlement:   shared.entitlements,
		tenantAlerting:      newTenantAlertingRepository(shared, cacheDuration),
		tenant:              newTenantRepository(shared, cacheDuration),
		user:                newUserRepository(shared),
		userSession:         newUserSessionRepository(shared),
		workflowSchedules:   newWorkflowScheduleRepository(shared),
		sync:                NewSyncRepository(pool, l),
	}

	return impl, func() error {
		var multiErr error

		cleanupConcurrencyOverview()

		cleanupDurableEvents()

		if err := cleanupMq(); err != nil {
			multiErr = fmt.Errorf("failed to cleanup message queue repository: %w", err)
		}

		if err := cleanupShared(); err != nil {
			multiErr = fmt.Errorf("failed to cleanup shared repository: %w", err)
		}

		return multiErr
	}
}

func (r *repositoryImpl) APIToken() APITokenRepository {
	return r.apiToken
}

func (r *repositoryImpl) Dispatcher() DispatcherRepository {
	return r.dispatcher
}

func (r *repositoryImpl) DurableEvents() DurableEventsRepository {
	return r.durableEvents
}

func (r *repositoryImpl) Health() HealthRepository {
	return r.health
}

func (r *repositoryImpl) Triggers() TriggerRepository {
	return r.triggers
}

func (r *repositoryImpl) MessageQueue() MessageQueueRepository {
	return r.messageQueue
}

func (r *repositoryImpl) RateLimit() RateLimitRepository {
	return r.rateLimit
}

func (r *repositoryImpl) Tasks() TaskRepository {
	return r.tasks
}

func (r *repositoryImpl) Scheduler() SchedulerRepository {
	return r.scheduler
}

func (r *repositoryImpl) Matches() MatchRepository {
	return r.matches
}

func (r *repositoryImpl) OLAP() OLAPRepository {
	return r.olap
}

func (r *repositoryImpl) OverwriteOLAPRepository(o OLAPRepository) {
	r.olap = o
}

func (r *repositoryImpl) Logs() LogLineRepository {
	return r.logs
}

func (r *repositoryImpl) Streams() StreamsRepository {
	return r.streams
}

func (r *repositoryImpl) OverwriteLogsRepository(l LogLineRepository) {
	r.logs = l
}

func (r *repositoryImpl) Payloads() PayloadStoreRepository {
	return r.payloadStore
}

func (r *repositoryImpl) OverwriteExternalPayloadStore(o ExternalStore) {
	r.payloadStore.OverwriteExternalStore(o)
}

func (r *repositoryImpl) Workers() WorkerRepository {
	return r.workers
}

func (r *repositoryImpl) Workflows() WorkflowRepository {
	return r.workflows
}

func (r *repositoryImpl) Ticker() TickerRepository {
	return r.ticker
}

func (r *repositoryImpl) Filters() FilterRepository {
	return r.filters
}

func (r *repositoryImpl) ConcurrencyOverview() ConcurrencyOverviewRepository {
	return r.concurrencyOverview
}

func (r *repositoryImpl) Operators() OperatorRepository {
	return r.operators
}

func (r *repositoryImpl) Serverless() ServerlessRepository {
	return r.serverless
}

func (r *repositoryImpl) Sandbox() SandboxRepository {
	return r.sandbox
}

func (r *repositoryImpl) Webhooks() WebhookRepository {
	return r.webhooks
}

func (r *repositoryImpl) Idempotency() IdempotencyRepository {
	return r.idempotency
}

func (r *repositoryImpl) IntervalSettings() IntervalSettingsRepository {
	return r.intervals
}

func (r *repositoryImpl) PGHealth() PGHealthRepository {
	return r.pgHealth
}

func (r *repositoryImpl) SecurityCheck() SecurityCheckRepository {
	return r.securityCheck
}

func (r *repositoryImpl) Slack() SlackRepository {
	return r.slack
}

func (r *repositoryImpl) SNS() SNSRepository {
	return r.sns
}

func (r *repositoryImpl) TenantInvite() TenantInviteRepository {
	return r.tenantInvite
}

func (r *repositoryImpl) TenantLimit() TenantLimitRepository {
	return r.tenantLimit
}

func (r *repositoryImpl) TenantEntitlement() TenantEntitlementRepository {
	return r.tenantEntitlement
}

func (r *repositoryImpl) TenantAlertingSettings() TenantAlertingRepository {
	return r.tenantAlerting
}

func (r *repositoryImpl) Tenant() TenantRepository {
	return r.tenant
}

func (r *repositoryImpl) User() UserRepository {
	return r.user
}

func (r *repositoryImpl) UserSession() UserSessionRepository {
	return r.userSession
}

func (r *repositoryImpl) WorkflowSchedules() WorkflowScheduleRepository {
	return r.workflowSchedules
}

func (r *repositoryImpl) Sync() SyncRepository {
	return r.sync
}

// InternalEventOutbox is nil only for repositories built outside the config loader, such as in tests.
func (r *repositoryImpl) InternalEventOutbox() *InternalEventOutbox {
	return r.shared.internalEventOutbox
}

// SetInternalEventOutbox must be called before the repository is used, since the field isn't guarded.
func (r *repositoryImpl) SetInternalEventOutbox(o *InternalEventOutbox) {
	r.shared.internalEventOutbox = o
}
