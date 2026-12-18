package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/cache"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type CreateTenantOpts struct {
	// (required) the tenant name
	Name string `validate:"required"`

	// (required) the tenant slug
	Slug string `validate:"required,hatchetName"`

	// (optional) the tenant ID
	ID *uuid.UUID `validate:"omitempty"`

	// (optional) the tenant data retention period
	DataRetentionPeriod *string `validate:"omitempty,duration"`

	// (optional) the tenant engine version
	EngineVersion *enums.TenantMajorEngineVersion `validate:"omitempty"`

	// (optional) the tenant environment type
	Environment *string `validate:"omitempty,oneof=local development production"`

	// (optional) additional onboarding data
	OnboardingData map[string]interface{}

	// (optional) the entitlements to create the tenant with; all disabled if unset
	Entitlements *TenantEntitlements
}

type UpdateTenantOpts struct {
	Name *string

	AnalyticsOptOut *bool `validate:"omitempty"`

	AlertMemberEmails *bool `validate:"omitempty"`

	Version *enums.TenantMajorEngineVersion `validate:"omitempty"`

	DataRetentionPeriod *string `validate:"omitempty,duration"`
}

type CreateTenantMemberOpts struct {
	Role            string    `validate:"required,oneof=OWNER ADMIN MEMBER VIEWER"`
	UserId          uuid.UUID `validate:"required"`
	CanViewPayloads *bool     `validate:"omitempty"`
}

type UpdateTenantMemberOpts struct {
	Role            *string `validate:"omitempty,oneof=OWNER ADMIN MEMBER VIEWER"`
	CanViewPayloads *bool   `validate:"omitempty"`
}

type GetQueueMetricsOpts struct {
	// (optional) a list of workflow ids to filter by
	WorkflowIds []uuid.UUID `validate:"omitempty"`

	// (optional) exact metadata to filter by
	AdditionalMetadata map[string]interface{} `validate:"omitempty"`
}

type QueueMetric struct {
	// the total number of PENDING_ASSIGNMENT step runs in the queue
	PendingAssignment int `json:"pending_assignment"`

	// the total number of PENDING step runs in the queue
	Pending int `json:"pending"`

	// the total number of RUNNING step runs in the queue
	Running int `json:"running"`
}

type GetQueueMetricsResponse struct {
	Total QueueMetric `json:"total"`

	ByWorkflowId map[string]QueueMetric `json:"by_workflow"`
}

type TenantRepository interface {
	RegisterCreateCallback(callback UnscopedCallback[*sqlcv1.Tenant])
	RegisterUpdateCallback(callback UnscopedCallback[*sqlcv1.Tenant])
	RegisterDeleteCallback(callback UnscopedCallback[*sqlcv1.Tenant])

	RegisterCreateMemberCallback(callback UnscopedCallback[*sqlcv1.PopulateTenantMembersRow])
	RegisterUpdateMemberCallback(callback UnscopedCallback[*sqlcv1.PopulateTenantMembersRow])
	RegisterDeleteMemberCallback(callback UnscopedCallback[*sqlcv1.PopulateTenantMembersRow])

	// CreateTenant creates a new tenant.
	CreateTenant(ctx context.Context, opts *CreateTenantOpts) (*sqlcv1.Tenant, error)

	// UpdateTenant updates an existing tenant in the db.
	UpdateTenant(ctx context.Context, tenantId uuid.UUID, opts *UpdateTenantOpts) (*sqlcv1.Tenant, error)

	// GetTenantByID returns the tenant with the given id
	GetTenantByID(ctx context.Context, tenantId uuid.UUID) (*sqlcv1.Tenant, error)

	// GetTenantBySlug returns the tenant with the given slug
	GetTenantBySlug(ctx context.Context, slug string) (*sqlcv1.Tenant, error)

	// CreateTenantMember creates a new member in the tenant
	CreateTenantMember(ctx context.Context, tenantId uuid.UUID, opts *CreateTenantMemberOpts) (*sqlcv1.PopulateTenantMembersRow, error)

	// GetTenantMemberByID returns the tenant member with the given id
	GetTenantMemberByID(ctx context.Context, memberId uuid.UUID) (*sqlcv1.PopulateTenantMembersRow, error)

	// GetTenantMemberByUserID returns the tenant member with the given user id
	GetTenantMemberByUserID(ctx context.Context, tenantId uuid.UUID, userId uuid.UUID) (*sqlcv1.PopulateTenantMembersRow, error)

	// GetTenantMemberByEmail returns the tenant member with the given email
	GetTenantMemberByEmail(ctx context.Context, tenantId uuid.UUID, email string) (*sqlcv1.PopulateTenantMembersRow, error)

	// ListTenantMembers returns the list of tenant members for the given tenant
	ListTenantMembers(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.PopulateTenantMembersRow, error)

	// UpdateTenantMember updates the tenant member with the given id
	UpdateTenantMember(ctx context.Context, tenantId uuid.UUID, memberId uuid.UUID, opts *UpdateTenantMemberOpts) (*sqlcv1.PopulateTenantMembersRow, error)

	// DeleteTenantMember deletes the tenant member with the given id
	DeleteTenantMember(ctx context.Context, tenantId uuid.UUID, memberId uuid.UUID) error

	// GetQueueMetrics returns the queue metrics for the given tenant
	GetQueueMetrics(ctx context.Context, tenantId uuid.UUID, opts *GetQueueMetricsOpts) (*GetQueueMetricsResponse, error)

	// ListTenants lists all tenants in the instance
	ListTenants(ctx context.Context) ([]*sqlcv1.Tenant, error)

	// Gets the tenant corresponding to the "internal" tenant if it's assigned to this controller.
	// Returns nil if the tenant is not assigned to this controller.
	GetInternalTenantForController(ctx context.Context, controllerPartitionId string) (*sqlcv1.Tenant, error)

	// ListTenantsByPartition lists all tenants in the given partition
	ListTenantsByControllerPartition(ctx context.Context, controllerPartitionId string) ([]uuid.UUID, error)

	// ListV2TenantsByControllerPartition is the tenants of the controller partition that are opted
	// into v2 (the ones ListTenantsByControllerPartition leaves out), for the per-tenant jobs that
	// serve both engines (the failure alerts).
	ListV2TenantsByControllerPartition(ctx context.Context, controllerPartitionId string) ([]uuid.UUID, error)

	ListTenantsByWorkerPartition(ctx context.Context, workerPartitionId string) ([]*sqlcv1.Tenant, error)

	ListTenantsBySchedulerPartition(ctx context.Context, schedulerPartitionId string) ([]*sqlcv1.Tenant, error)

	// CreateEnginePartition creates a new partition for tenants within the engine
	CreateControllerPartition(ctx context.Context) (string, error)

	// UpdateControllerPartitionHeartbeat updates the heartbeat for the given partition. If the partition no longer exists,
	// it creates a new partition and returns the new partition id. Otherwise, it returns the existing partition id.
	UpdateControllerPartitionHeartbeat(ctx context.Context, partitionId string) (string, error)

	DeleteControllerPartition(ctx context.Context, id string) error

	RebalanceAllControllerPartitions(ctx context.Context) error

	RebalanceInactiveControllerPartitions(ctx context.Context) error

	CreateSchedulerPartition(ctx context.Context) (string, error)

	// UpdateSchedulerPartitionHeartbeat updates the heartbeat for the given partition, recreating it under the
	// same id if it no longer exists. The scheduler's wake-up subscription is keyed by this id.
	UpdateSchedulerPartitionHeartbeat(ctx context.Context, partitionId string) error

	DeleteSchedulerPartition(ctx context.Context, id string) error

	RebalanceAllSchedulerPartitions(ctx context.Context) error

	RebalanceInactiveSchedulerPartitions(ctx context.Context) error

	CreateTenantWorkerPartition(ctx context.Context) (string, error)

	UpdateWorkerPartitionHeartbeat(ctx context.Context, partitionId string) (string, error)

	DeleteTenantWorkerPartition(ctx context.Context, id string) error

	RebalanceAllTenantWorkerPartitions(ctx context.Context) error

	RebalanceInactiveTenantWorkerPartitions(ctx context.Context) error

	DeleteTenant(ctx context.Context, id uuid.UUID) error

	GetTenantUsageData(ctx context.Context, tenantId uuid.UUID) (*sqlcv1.GetTenantUsageDataRow, error)

	CountTenantFeatureUsage(ctx context.Context, tenantIds []uuid.UUID) ([]*sqlcv1.CountTenantFeatureUsageRow, error)
}

type tenantRepository struct {
	*sharedRepository

	cache                cache.Cacheable
	defaultTenantVersion enums.TenantMajorEngineVersion
	createCallbacks      []UnscopedCallback[*sqlcv1.Tenant]
	updateCallbacks      []UnscopedCallback[*sqlcv1.Tenant]
	deleteCallbacks      []UnscopedCallback[*sqlcv1.Tenant]

	createMemberCallbacks []UnscopedCallback[*sqlcv1.PopulateTenantMembersRow]
	updateMemberCallbacks []UnscopedCallback[*sqlcv1.PopulateTenantMembersRow]
	deleteMemberCallbacks []UnscopedCallback[*sqlcv1.PopulateTenantMembersRow]
}

func newTenantRepository(shared *sharedRepository, cacheDuration time.Duration) TenantRepository {
	return &tenantRepository{
		sharedRepository:     shared,
		cache:                cache.New(cacheDuration),
		defaultTenantVersion: enums.TenantMajorEngineVersionV1,
	}
}

func (r *tenantRepository) RegisterCreateCallback(callback UnscopedCallback[*sqlcv1.Tenant]) {
	if r.createCallbacks == nil {
		r.createCallbacks = make([]UnscopedCallback[*sqlcv1.Tenant], 0)
	}

	r.createCallbacks = append(r.createCallbacks, callback)
}

func (r *tenantRepository) RegisterUpdateCallback(callback UnscopedCallback[*sqlcv1.Tenant]) {
	if r.updateCallbacks == nil {
		r.updateCallbacks = make([]UnscopedCallback[*sqlcv1.Tenant], 0)
	}

	r.updateCallbacks = append(r.updateCallbacks, callback)
}

func (r *tenantRepository) RegisterDeleteCallback(callback UnscopedCallback[*sqlcv1.Tenant]) {
	if r.deleteCallbacks == nil {
		r.deleteCallbacks = make([]UnscopedCallback[*sqlcv1.Tenant], 0)
	}

	r.deleteCallbacks = append(r.deleteCallbacks, callback)
}

func (r *tenantRepository) RegisterCreateMemberCallback(callback UnscopedCallback[*sqlcv1.PopulateTenantMembersRow]) {
	if r.createMemberCallbacks == nil {
		r.createMemberCallbacks = make([]UnscopedCallback[*sqlcv1.PopulateTenantMembersRow], 0)
	}

	r.createMemberCallbacks = append(r.createMemberCallbacks, callback)
}

func (r *tenantRepository) RegisterUpdateMemberCallback(callback UnscopedCallback[*sqlcv1.PopulateTenantMembersRow]) {
	if r.updateMemberCallbacks == nil {
		r.updateMemberCallbacks = make([]UnscopedCallback[*sqlcv1.PopulateTenantMembersRow], 0)
	}

	r.updateMemberCallbacks = append(r.updateMemberCallbacks, callback)
}

func (r *tenantRepository) RegisterDeleteMemberCallback(callback UnscopedCallback[*sqlcv1.PopulateTenantMembersRow]) {
	if r.deleteMemberCallbacks == nil {
		r.deleteMemberCallbacks = make([]UnscopedCallback[*sqlcv1.PopulateTenantMembersRow], 0)
	}

	r.deleteMemberCallbacks = append(r.deleteMemberCallbacks, callback)
}

func (r *tenantRepository) CreateTenant(ctx context.Context, opts *CreateTenantOpts) (*sqlcv1.Tenant, error) {
	if err := r.v.Validate(opts); err != nil {
		return nil, err
	}

	tenantId := uuid.New()

	if opts.ID != nil {
		tenantId = *opts.ID
	}

	var dataRetentionPeriod pgtype.Text

	if opts.DataRetentionPeriod != nil {
		dataRetentionPeriod = sqlchelpers.TextFromStr(*opts.DataRetentionPeriod)
	}

	engineVersion := r.defaultTenantVersion
	if opts.EngineVersion != nil {
		engineVersion = *opts.EngineVersion
	}

	tx, err := r.pool.ForShared().Begin(ctx)

	if err != nil {
		return nil, err
	}

	defer sqlchelpers.DeferRollback(context.Background(), r.l, tx.Rollback)

	environment := enums.TenantEnvironmentDevelopment
	if opts.Environment != nil {
		environment = enums.TenantEnvironment(*opts.Environment)
	}

	var onboardingData []byte
	if opts.OnboardingData != nil {
		onboardingData, err = json.Marshal(opts.OnboardingData)
		if err != nil {
			return nil, err
		}
	}

	createTenant, err := r.queries.CreateTenant(context.Background(), tx, sqlcv1.CreateTenantParams{
		ID:                  tenantId,
		Slug:                opts.Slug,
		Name:                opts.Name,
		DataRetentionPeriod: dataRetentionPeriod,
		Version:             &engineVersion,
		OnboardingData:      onboardingData,
		Environment:         &environment,
	})

	if err != nil {
		return nil, err
	}

	_, err = r.queries.CreateTenantAlertingSettings(ctx, tx, tenantId)

	if err != nil {
		return nil, err
	}

	entitlements := TenantEntitlements{}

	if opts.Entitlements != nil {
		entitlements = *opts.Entitlements
	}

	_, err = r.queries.UpsertTenantEntitlement(ctx, tx, sqlcv1.UpsertTenantEntitlementParams{
		Tenantid:                        tenantId,
		Auditlogs:                       entitlements.AuditLogs,
		Prometheusmetrics:               entitlements.PrometheusMetrics,
		Strictadditionalmetadatafilters: entitlements.StrictAdditionalMetadataFilters,
		Durablestreams:                  entitlements.DurableStreams,
		Serverlessoperator:              entitlements.ServerlessOperator,
		Sandboxoperator:                 entitlements.SandboxOperator,
		Operatorstepdirectcompletion:    entitlements.OperatorStepDirectCompletion,
	})

	if err != nil {
		return nil, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}

	for _, cb := range r.createCallbacks {
		cb.Do(r.l, createTenant)
	}

	return createTenant, nil
}

func (r *tenantRepository) UpdateTenant(ctx context.Context, id uuid.UUID, opts *UpdateTenantOpts) (*sqlcv1.Tenant, error) {
	if err := r.v.Validate(opts); err != nil {
		return nil, err
	}

	params := sqlcv1.UpdateTenantParams{
		ID: id,
	}

	if opts.Name != nil {
		params.Name = sqlchelpers.TextFromStr(*opts.Name)
	}

	params.AnalyticsOptOut = opts.AnalyticsOptOut

	params.AlertMemberEmails = opts.AlertMemberEmails

	if opts.Version != nil {
		params.Version = opts.Version
	}

	if opts.DataRetentionPeriod != nil {
		params.DataRetentionPeriod = sqlchelpers.TextFromStr(*opts.DataRetentionPeriod)
	}

	updated, err := r.queries.UpdateTenant(
		ctx,
		r.pool.ForTenant(id),
		params,
	)

	if err != nil {
		return nil, err
	}

	for _, cb := range r.updateCallbacks {
		cb.Do(r.l, updated)
	}

	return updated, nil
}

func (r *tenantRepository) GetTenantByID(ctx context.Context, id uuid.UUID) (*sqlcv1.Tenant, error) {
	return cache.MakeCacheable(r.cache, "api"+id.String(), func() (*sqlcv1.Tenant, error) {
		return r.queries.GetTenantByID(ctx, r.pool.ForTenant(id), id)
	})
}

func (r *tenantRepository) GetTenantBySlug(ctx context.Context, slug string) (*sqlcv1.Tenant, error) {
	return r.queries.GetTenantBySlug(
		ctx,
		r.pool.ForShared(),
		slug,
	)
}

func (r *tenantRepository) CreateTenantMember(ctx context.Context, tenantId uuid.UUID, opts *CreateTenantMemberOpts) (*sqlcv1.PopulateTenantMembersRow, error) {
	db := r.pool.ForTenant(tenantId)

	if err := r.v.Validate(opts); err != nil {
		return nil, err
	}

	createdMember, err := r.queries.CreateTenantMember(
		ctx,
		db,
		sqlcv1.CreateTenantMemberParams{
			Tenantid:        tenantId,
			Userid:          opts.UserId,
			Role:            enums.TenantMemberRole(opts.Role),
			CanViewPayloads: opts.CanViewPayloads,
		},
	)

	if err != nil {
		return nil, err
	}

	populated, err := r.populateSingleTenantMember(ctx, db, createdMember.ID)

	if err != nil {
		return nil, err
	}

	for _, cb := range r.createMemberCallbacks {
		cb.Do(r.l, populated)
	}

	return populated, nil
}

func (r *tenantRepository) GetTenantMemberByID(ctx context.Context, memberId uuid.UUID) (*sqlcv1.PopulateTenantMembersRow, error) {
	member, err := r.queries.GetTenantMemberByID(
		ctx,
		r.pool.ForShared(),
		memberId,
	)

	if err != nil {
		return nil, err
	}

	return r.populateSingleTenantMember(ctx, r.pool.ForShared(), member.ID)
}

func (r *tenantRepository) GetTenantMemberByUserID(ctx context.Context, tenantId uuid.UUID, userId uuid.UUID) (*sqlcv1.PopulateTenantMembersRow, error) {
	db := r.pool.ForTenant(tenantId)

	member, err := r.queries.GetTenantMemberByUserID(
		ctx,
		db,
		sqlcv1.GetTenantMemberByUserIDParams{
			Tenantid: tenantId,
			Userid:   userId,
		},
	)

	if err != nil {
		return nil, err
	}

	return r.populateSingleTenantMember(ctx, db, member.ID)
}

func (r *tenantRepository) ListTenantMembers(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.PopulateTenantMembersRow, error) {
	db := r.pool.ForTenant(tenantId)

	members, err := r.queries.ListTenantMembers(
		ctx,
		db,
		tenantId,
	)

	if err != nil {
		return nil, err
	}

	ids := make([]uuid.UUID, len(members))

	for i, member := range members {
		ids[i] = member.ID
	}

	return r.populateTenantMembers(ctx, db, ids)
}

func (r *tenantRepository) GetTenantMemberByEmail(ctx context.Context, tenantId uuid.UUID, email string) (*sqlcv1.PopulateTenantMembersRow, error) {
	db := r.pool.ForTenant(tenantId)

	member, err := r.queries.GetTenantMemberByEmail(
		ctx,
		db,
		sqlcv1.GetTenantMemberByEmailParams{
			Tenantid: tenantId,
			Email:    email,
		},
	)

	if err != nil {
		return nil, err
	}

	return r.populateSingleTenantMember(ctx, db, member.ID)
}

func (r *tenantRepository) UpdateTenantMember(ctx context.Context, tenantId uuid.UUID, memberId uuid.UUID, opts *UpdateTenantMemberOpts) (*sqlcv1.PopulateTenantMembersRow, error) {
	db := r.pool.ForTenant(tenantId)

	if err := r.v.Validate(opts); err != nil {
		return nil, err
	}

	params := sqlcv1.UpdateTenantMemberParams{
		ID: memberId,
	}

	if opts.Role != nil {
		params.Role = new(enums.TenantMemberRole(*opts.Role))
	}

	params.CanViewPayloads = opts.CanViewPayloads

	updatedMember, err := r.queries.UpdateTenantMember(
		ctx,
		db,
		params,
	)

	if err != nil {
		return nil, err
	}

	populated, err := r.populateSingleTenantMember(ctx, db, updatedMember.ID)

	if err != nil {
		return nil, err
	}

	for _, cb := range r.updateMemberCallbacks {
		cb.Do(r.l, populated)
	}

	return populated, nil
}

func (r *sharedRepository) populateSingleTenantMember(ctx context.Context, db sqlcv1.DBTX, id uuid.UUID) (*sqlcv1.PopulateTenantMembersRow, error) {
	res, err := r.populateTenantMembers(ctx, db, []uuid.UUID{id})

	if err != nil {
		return nil, err
	}

	if len(res) == 0 {
		return nil, pgx.ErrNoRows
	}

	return res[0], nil
}

func (r *sharedRepository) populateTenantMembers(ctx context.Context, db sqlcv1.DBTX, ids []uuid.UUID) ([]*sqlcv1.PopulateTenantMembersRow, error) {
	return r.queries.PopulateTenantMembers(
		ctx,
		db,
		ids,
	)
}

func (r *tenantRepository) DeleteTenantMember(ctx context.Context, tenantId uuid.UUID, memberId uuid.UUID) error {
	db := r.pool.ForTenant(tenantId)

	var populated *sqlcv1.PopulateTenantMembersRow

	if len(r.deleteMemberCallbacks) > 0 {
		var err error
		populated, err = r.populateSingleTenantMember(ctx, db, memberId)

		if err != nil {
			return err
		}
	}

	if err := r.queries.DeleteTenantMember(ctx, db, memberId); err != nil {
		return err
	}

	for _, cb := range r.deleteMemberCallbacks {
		cb.Do(r.l, populated)
	}

	return nil
}

func (r *tenantRepository) GetQueueMetrics(ctx context.Context, tenantId uuid.UUID, opts *GetQueueMetricsOpts) (*GetQueueMetricsResponse, error) {
	db := r.pool.ForTenant(tenantId)

	if err := r.v.Validate(opts); err != nil {
		return nil, err
	}

	totalParams := sqlcv1.GetTenantTotalQueueMetricsParams{
		TenantId: tenantId,
	}

	workflowParams := sqlcv1.GetTenantWorkflowQueueMetricsParams{
		TenantId: tenantId,
	}

	if opts.AdditionalMetadata != nil {
		additionalMetadataBytes, err := json.Marshal(opts.AdditionalMetadata)
		if err != nil {
			return nil, err
		}

		totalParams.AdditionalMetadata = additionalMetadataBytes
		workflowParams.AdditionalMetadata = additionalMetadataBytes
	}

	if opts.WorkflowIds != nil {
		workflowParams.WorkflowIds = opts.WorkflowIds
		totalParams.WorkflowIds = opts.WorkflowIds
	}

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, r.l)

	if err != nil {
		return nil, err
	}

	defer rollback()

	// get the totals
	total, err := r.queries.GetTenantTotalQueueMetrics(ctx, tx, totalParams)

	if err != nil {
		return nil, err
	}

	// get the workflow metrics
	workflowMetrics, err := r.queries.GetTenantWorkflowQueueMetrics(ctx, tx, workflowParams)

	if err != nil {
		return nil, err
	}

	if err := commit(ctx); err != nil {
		return nil, err
	}

	workflowMetricsMap := make(map[string]QueueMetric)

	for _, metric := range workflowMetrics {
		workflowMetricsMap[metric.WorkflowId.String()] = QueueMetric{
			PendingAssignment: int(metric.PendingAssignmentCount),
			Pending:           int(metric.PendingCount),
			Running:           int(metric.RunningCount),
		}
	}

	return &GetQueueMetricsResponse{
		Total: QueueMetric{
			PendingAssignment: int(total.PendingAssignmentCount),
			Pending:           int(total.PendingCount),
			Running:           int(total.RunningCount),
		},
		ByWorkflowId: workflowMetricsMap,
	}, nil
}

func (r *tenantRepository) ListTenants(ctx context.Context) ([]*sqlcv1.Tenant, error) {
	return r.queries.ListTenants(ctx, r.pool.ForShared())
}

func (r *tenantRepository) UpdateControllerPartitionHeartbeat(ctx context.Context, partitionId string) (string, error) {
	tx, err := r.pool.ForShared().Begin(ctx)

	if err != nil {
		return "", err
	}

	defer sqlchelpers.DeferRollback(ctx, r.l, tx.Rollback)

	// set tx timeouts to 5 seconds to avoid deadlocks
	_, err = tx.Exec(ctx, "SET LOCAL statement_timeout=5000")

	if err != nil {
		return "", err
	}

	_, err = tx.Exec(ctx, "SET LOCAL idle_in_transaction_session_timeout=5000")

	if err != nil {
		return "", err
	}

	partition, err := r.queries.ControllerPartitionHeartbeat(ctx, tx, partitionId)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// create a new partition
			partition, err = r.queries.CreateControllerPartition(ctx, tx, getPartitionName())

			if err != nil {
				return "", err
			}
		} else {
			return "", err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return "", err
	}

	return partition.ID, nil
}

func (r *tenantRepository) UpdateWorkerPartitionHeartbeat(ctx context.Context, partitionId string) (string, error) {
	tx, err := r.pool.ForShared().Begin(ctx)

	if err != nil {
		return "", err
	}

	defer sqlchelpers.DeferRollback(ctx, r.l, tx.Rollback)

	// set tx timeouts to 5 seconds to avoid deadlocks
	_, err = tx.Exec(ctx, "SET LOCAL statement_timeout=5000")

	if err != nil {
		return "", err
	}

	_, err = tx.Exec(ctx, "SET LOCAL idle_in_transaction_session_timeout=5000")

	if err != nil {
		return "", err
	}

	partition, err := r.queries.WorkerPartitionHeartbeat(ctx, tx, partitionId)

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// create a new partition
			partition, err = r.queries.CreateTenantWorkerPartition(ctx, tx, getPartitionName())

			if err != nil {
				return "", err
			}
		} else {
			return "", err
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return "", err
	}

	return partition.ID, nil
}

func (r *tenantRepository) GetInternalTenantForController(ctx context.Context, controllerPartitionId string) (*sqlcv1.Tenant, error) {
	tenant, err := r.queries.GetInternalTenantForController(ctx, r.pool.ForShared(), controllerPartitionId)

	if err != nil && errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	return tenant, nil
}

func (r *tenantRepository) ListTenantsByControllerPartition(ctx context.Context, controllerPartitionId string) ([]uuid.UUID, error) {
	if controllerPartitionId == "" {
		return nil, fmt.Errorf("partitionId is required")
	}

	ids, err := r.queries.ListTenantsByControllerPartitionId(ctx, r.pool.ForShared(), controllerPartitionId)

	if err != nil {
		return nil, err
	}

	return withoutV2Tenants(ctx, r, ids, func(id uuid.UUID) uuid.UUID { return id })
}

func (r *tenantRepository) ListTenantsByWorkerPartition(ctx context.Context, workerPartitionId string) ([]*sqlcv1.Tenant, error) {
	if workerPartitionId == "" {
		return nil, fmt.Errorf("partitionId is required")
	}

	tenants, err := r.queries.ListTenantsByTenantWorkerPartitionId(ctx, r.pool.ForShared(), workerPartitionId)

	if err != nil {
		return nil, err
	}

	return withoutV2Tenants(ctx, r, tenants, func(t *sqlcv1.Tenant) uuid.UUID { return t.ID })
}

// withRebalanceLock runs fn in a transaction that holds the advisory lock for one partition kind, so
// rebalances started at the same time by several instances run one after another. The later one then
// sees the tenants the earlier one assigned and leaves them alone, instead of re-evaluating its own
// stale selection against the updated rows and moving them a second time.
func (r *tenantRepository) withRebalanceLock(ctx context.Context, partitionKind string, fn func(tx sqlcv1.DBTX) error) error {
	tx, err := r.pool.ForShared().Begin(ctx)

	if err != nil {
		return err
	}

	defer sqlchelpers.DeferRollback(ctx, r.l, tx.Rollback)

	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout=5000"); err != nil {
		return err
	}

	if err := r.queries.LockPartitionRebalance(ctx, tx, partitionKind); err != nil {
		return err
	}

	if err := fn(tx); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

func (r *tenantRepository) CreateControllerPartition(ctx context.Context) (string, error) {

	partition, err := r.queries.CreateControllerPartition(ctx, r.pool.ForShared(), getPartitionName())

	if err != nil {
		return "", err
	}

	return partition.ID, nil
}

func (r *tenantRepository) DeleteControllerPartition(ctx context.Context, id string) error {
	_, err := r.queries.DeleteControllerPartition(ctx, r.pool.ForShared(), id)
	return err
}

func (r *tenantRepository) RebalanceAllControllerPartitions(ctx context.Context) error {
	return r.withRebalanceLock(ctx, "controller", func(tx sqlcv1.DBTX) error {
		return r.queries.RebalanceAllControllerPartitions(ctx, tx)
	})
}

func (r *tenantRepository) RebalanceInactiveControllerPartitions(ctx context.Context) error {
	return r.withRebalanceLock(ctx, "controller", func(tx sqlcv1.DBTX) error {
		return r.queries.RebalanceInactiveControllerPartitions(ctx, tx)
	})
}

func (r *tenantRepository) CreateTenantWorkerPartition(ctx context.Context) (string, error) {
	partition, err := r.queries.CreateTenantWorkerPartition(ctx, r.pool.ForShared(), getPartitionName())

	if err != nil {
		return "", err
	}

	return partition.ID, nil
}

func (r *tenantRepository) DeleteTenantWorkerPartition(ctx context.Context, id string) error {
	_, err := r.queries.DeleteTenantWorkerPartition(ctx, r.pool.ForShared(), id)
	return err
}

func (r *tenantRepository) RebalanceAllTenantWorkerPartitions(ctx context.Context) error {
	return r.withRebalanceLock(ctx, "worker", func(tx sqlcv1.DBTX) error {
		return r.queries.RebalanceAllTenantWorkerPartitions(ctx, tx)
	})
}

func (r *tenantRepository) RebalanceInactiveTenantWorkerPartitions(ctx context.Context) error {
	return r.withRebalanceLock(ctx, "worker", func(tx sqlcv1.DBTX) error {
		return r.queries.RebalanceInactiveTenantWorkerPartitions(ctx, tx)
	})
}

func (r *tenantRepository) UpdateSchedulerPartitionHeartbeat(ctx context.Context, partitionId string) error {
	return r.queries.SchedulerPartitionHeartbeat(ctx, r.pool.ForShared(), sqlcv1.SchedulerPartitionHeartbeatParams{
		SchedulerPartitionId: partitionId,
		Name:                 getPartitionName(),
	})
}

func (r *tenantRepository) ListTenantsBySchedulerPartition(ctx context.Context, schedulerPartitionId string) ([]*sqlcv1.Tenant, error) {
	if schedulerPartitionId == "" {
		return nil, fmt.Errorf("partitionId is required")
	}

	tenants, err := r.queries.ListTenantsBySchedulerPartitionId(ctx, r.pool.ForShared(), schedulerPartitionId)

	if err != nil {
		return nil, err
	}

	return withoutV2Tenants(ctx, r, tenants, func(t *sqlcv1.Tenant) uuid.UUID { return t.ID })
}

func (r *tenantRepository) ListV2TenantsByControllerPartition(ctx context.Context, controllerPartitionId string) ([]uuid.UUID, error) {
	if controllerPartitionId == "" {
		return nil, fmt.Errorf("partitionId is required")
	}

	ids, err := r.queries.ListTenantsByControllerPartitionId(ctx, r.pool.ForShared(), controllerPartitionId)

	if err != nil {
		return nil, err
	}

	// withoutV2Tenants deletes in place; the filter runs on a copy and ids stays whole
	v1, err := withoutV2Tenants(ctx, r, slices.Clone(ids), func(id uuid.UUID) uuid.UUID { return id })

	if err != nil {
		return nil, err
	}

	return slices.DeleteFunc(ids, func(id uuid.UUID) bool { return slices.Contains(v1, id) }), nil
}

// withoutV2Tenants drops the tenants opted into v2 (they have a v2_tenant row): the v2 engine runs
// them, and v1's per-tenant loops for them would only take connections from it. The v2 schema is not
// in the migrations yet, so a database without it has no such tenants.
func withoutV2Tenants[T any](ctx context.Context, r *tenantRepository, tenants []T, idOf func(T) uuid.UUID) ([]T, error) {
	if len(tenants) == 0 {
		return tenants, nil
	}

	pool := r.pool.ForShared()

	var hasV2 bool

	if err := pool.QueryRow(ctx, `SELECT to_regclass('v2_tenant') IS NOT NULL`).Scan(&hasV2); err != nil {
		return nil, fmt.Errorf("could not check for the v2 schema: %w", err)
	}

	if !hasV2 {
		return tenants, nil
	}

	ids := make([]uuid.UUID, len(tenants))

	for i, t := range tenants {
		ids[i] = idOf(t)
	}

	rows, err := pool.Query(ctx, `SELECT id FROM v2_tenant WHERE id = ANY($1::uuid[])`, ids)

	if err != nil {
		return nil, fmt.Errorf("could not list the tenants opted into v2: %w", err)
	}

	v2, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])

	if err != nil {
		return nil, fmt.Errorf("could not list the tenants opted into v2: %w", err)
	}

	if len(v2) == 0 {
		return tenants, nil
	}

	opted := make(map[uuid.UUID]bool, len(v2))

	for _, id := range v2 {
		opted[id] = true
	}

	return slices.DeleteFunc(tenants, func(t T) bool { return opted[idOf(t)] }), nil
}

func (r *tenantRepository) CreateSchedulerPartition(ctx context.Context) (string, error) {

	partition, err := r.queries.CreateSchedulerPartition(ctx, r.pool.ForShared(), getPartitionName())

	if err != nil {
		return "", err
	}

	return partition.ID, nil
}

func (r *tenantRepository) DeleteSchedulerPartition(ctx context.Context, id string) error {
	_, err := r.queries.DeleteSchedulerPartition(ctx, r.pool.ForShared(), id)
	return err
}

func (r *tenantRepository) RebalanceAllSchedulerPartitions(ctx context.Context) error {
	return r.withRebalanceLock(ctx, "scheduler", func(tx sqlcv1.DBTX) error {
		return r.queries.RebalanceAllSchedulerPartitions(ctx, tx)
	})
}

func (r *tenantRepository) RebalanceInactiveSchedulerPartitions(ctx context.Context) error {
	return r.withRebalanceLock(ctx, "scheduler", func(tx sqlcv1.DBTX) error {
		return r.queries.RebalanceInactiveSchedulerPartitions(ctx, tx)
	})
}

func (r *tenantRepository) DeleteTenant(ctx context.Context, id uuid.UUID) error {
	tenant, err := r.queries.DeleteTenant(ctx, r.pool.ForTenant(id), id)

	if err != nil {
		return err
	}

	for _, cb := range r.deleteCallbacks {
		cb.Do(r.l, tenant)
	}

	return nil
}

func (r *tenantRepository) GetTenantUsageData(ctx context.Context, tenantId uuid.UUID) (*sqlcv1.GetTenantUsageDataRow, error) {
	db := r.pool.ForTenant(tenantId)

	return r.queries.GetTenantUsageData(ctx, db, tenantId)
}

func getPartitionName() pgtype.Text {
	hostname, ok := os.LookupEnv("HOSTNAME")

	if !ok || hostname == "" {
		return pgtype.Text{}
	}

	return sqlchelpers.TextFromStr(hostname)
}

func (r *tenantRepository) CountTenantFeatureUsage(ctx context.Context, tenantIds []uuid.UUID) ([]*sqlcv1.CountTenantFeatureUsageRow, error) {
	return r.queries.CountTenantFeatureUsage(ctx, r.pool.ForShared(), tenantIds)
}
