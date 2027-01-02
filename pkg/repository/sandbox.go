package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/constants"
	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

const SandboxApiKeyEncryptionDataID = "sandbox_provider_api_key"

const (
	SandboxWorkflowName = "hatchet-sandbox"
	SandboxActionId     = SandboxWorkflowName + ":" + SandboxWorkflowName
)

var ErrSandboxNotFound = errors.New("not found")

var ErrSandboxLimit = errors.New("sandbox limit reached")

func markSandboxTurn(additionalMetadata []byte, triggeredByWorker bool) ([]byte, error) {
	var meta map[string]json.RawMessage

	if err := json.Unmarshal(additionalMetadata, &meta); err != nil || meta == nil {
		meta = map[string]json.RawMessage{}
	}

	key := constants.TriggeredByWorkerKey.String()

	if _, sent := meta[key]; !sent && !triggeredByWorker {
		return additionalMetadata, nil
	}

	delete(meta, key)

	if triggeredByWorker {
		meta[key] = json.RawMessage(`"true"`)
	}

	return json.Marshal(meta)
}

func SandboxTurnTriggeredByWorker(additionalMetadata []byte) bool {
	var meta map[string]any

	return json.Unmarshal(additionalMetadata, &meta) == nil && meta[constants.TriggeredByWorkerKey.String()] == "true"
}

type SandboxRepository interface {
	LeaseRepo() ServerlessRepository
	HasEntitlement(ctx context.Context, tenantId uuid.UUID) (bool, error)

	CreateProvider(ctx context.Context, tenantId uuid.UUID, opts CreateSandboxProviderOpts) (*sqlcv1.V1SandboxProvider, error)
	GetProvider(ctx context.Context, tenantId, id uuid.UUID) (*sqlcv1.V1SandboxProvider, error)
	GetProviderById(ctx context.Context, id uuid.UUID) (*sqlcv1.V1SandboxProvider, error)
	ListProviders(ctx context.Context, tenantId uuid.UUID, limit, offset int64) ([]*sqlcv1.V1SandboxProvider, int64, error)
	UpdateProvider(ctx context.Context, tenantId, id uuid.UUID, opts UpdateSandboxProviderOpts) (*sqlcv1.V1SandboxProvider, error)
	DeleteProvider(ctx context.Context, tenantId, id uuid.UUID) (*sqlcv1.V1SandboxProvider, error)
	PurgeDeletedProviders(ctx context.Context, cutoff time.Time) (int64, error)
	ListProvidersForUnits(ctx context.Context, tenantIds []uuid.UUID, partitions []int32) ([]*sqlcv1.V1SandboxProvider, error)
	SetProviderStatus(ctx context.Context, id uuid.UUID, healthy bool, statusError string) error

	CreateSandbox(ctx context.Context, tenantId uuid.UUID, opts CreateSandboxOpts) (*sqlcv1.V1Sandbox, error)
	GetSandbox(ctx context.Context, tenantId uuid.UUID, id string) (*sqlcv1.V1Sandbox, error)
	ReserveSandboxInstance(ctx context.Context, tenantId uuid.UUID, id string, maxActive int64) error
	GetSandboxIncludingDeleted(ctx context.Context, tenantId uuid.UUID, id string) (*sqlcv1.V1Sandbox, error)
	ListSandboxes(ctx context.Context, tenantId uuid.UUID, id string, metadata map[string]string) ([]*sqlcv1.V1Sandbox, error)
	SetSandboxInstance(ctx context.Context, tenantId uuid.UUID, id, externalId string, status enums.V1SandboxStatus, statusError string) error
	TouchSandbox(ctx context.Context, tenantId uuid.UUID, id string) error
	SetSandboxEgress(ctx context.Context, tenantId uuid.UUID, id string, egress []byte) error
	SetSandboxRunToken(ctx context.Context, tenantId uuid.UUID, id string, tokenID uuid.UUID) error
	DeleteSandbox(ctx context.Context, tenantId uuid.UUID, id, runId, prevSnapshotId string, result json.RawMessage) error

	GetSnapshot(ctx context.Context, tenantId uuid.UUID, id string) (*sqlcv1.V1SandboxSnapshot, error)
	ListUnreferencedSnapshots(ctx context.Context, tenantId uuid.UUID, sandboxId string) ([]*sqlcv1.V1SandboxSnapshot, error)
	FinishTurnSnapshot(ctx context.Context, tenantId uuid.UUID, runId, sandboxId, prevSnapshotId, externalId string, result json.RawMessage) error

	GetTurn(ctx context.Context, tenantId uuid.UUID, runId string) (*sqlcv1.V1SandboxTurn, error)
	PutTurn(ctx context.Context, tenantId uuid.UUID, runId, sandboxId, prevSnapshotId string, result json.RawMessage) error
	PruneTurns(ctx context.Context, cutoff time.Time) (int64, error)

	InsertEvent(ctx context.Context, tenantId, providerId uuid.UUID, sandboxId string, kind enums.V1SandboxEventKind, message string, details map[string]any) error
	ListEvents(ctx context.Context, tenantId, providerId uuid.UUID, retentionStart time.Time, since *time.Time, limit int64) ([]*sqlcv1.V1SandboxEvent, error)
}

type sandboxRepository struct {
	*sharedRepository
}

func newSandboxRepository(shared *sharedRepository) SandboxRepository {
	return &sandboxRepository{sharedRepository: shared}
}

func sandboxNotFound(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSandboxNotFound
	}
	return err
}

func (r *sandboxRepository) HasEntitlement(ctx context.Context, tenantId uuid.UUID) (bool, error) {
	return r.queries.HasSandboxEntitlement(ctx, r.pool.ForTenant(tenantId), tenantId)
}

type CreateSandboxProviderOpts struct {
	Name              string `validate:"required,max=255"`
	Kind              enums.V1SandboxProviderKind
	ApiKeyEnc         string `validate:"required"`
	Config            json.RawMessage
	DefaultTemplate   *string
	MaxIdleTtlSeconds *int32
	Metadata          json.RawMessage
	Enabled           *bool
}

func (r *sandboxRepository) CreateProvider(ctx context.Context, tenantId uuid.UUID, opts CreateSandboxProviderOpts) (*sqlcv1.V1SandboxProvider, error) {
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, r.pool.ForTenant(tenantId), r.l)
	if err != nil {
		return nil, err
	}
	defer rollback()

	tenant, err := r.queries.UpsertSandboxTenant(ctx, tx, sqlcv1.UpsertSandboxTenantParams{Tenantid: tenantId, Providerpartitioncount: 1})
	if err != nil {
		return nil, err
	}
	params := sqlcv1.CreateSandboxProviderParams{
		ID:                uuid.New(),
		Tenantid:          tenantId,
		Name:              opts.Name,
		Kind:              opts.Kind,
		Apikeyenc:         opts.ApiKeyEnc,
		Config:            orEmptyObject(opts.Config),
		DefaultTemplate:   sqlchelpers.TextFromMaybeStr(opts.DefaultTemplate),
		Maxidlettlseconds: 900,
		Labels:            orEmptyObject(opts.Metadata),
		Enabled:           true,
		Partitioncount:    tenant.ProviderPartitionCount,
	}
	if opts.MaxIdleTtlSeconds != nil {
		params.Maxidlettlseconds = *opts.MaxIdleTtlSeconds
	}
	if opts.Enabled != nil {
		params.Enabled = *opts.Enabled
	}
	provider, err := r.queries.CreateSandboxProvider(ctx, tx, params)
	if err != nil {
		return nil, err
	}
	unit := sqlcv1.InsertSandboxLeaseIfAbsentParams{Tenantid: tenantId, Partition: provider.ProviderPartition}
	if err := r.queries.InsertSandboxLeaseIfAbsent(ctx, tx, unit); err != nil {
		return nil, err
	}
	if err := r.queries.IncrementSandboxLeaseProviderCount(ctx, tx, sqlcv1.IncrementSandboxLeaseProviderCountParams{Delta: 1, Tenantid: tenantId, Partition: provider.ProviderPartition}); err != nil {
		return nil, err
	}
	return provider, commit(ctx)
}

func (r *sandboxRepository) GetProvider(ctx context.Context, tenantId, id uuid.UUID) (*sqlcv1.V1SandboxProvider, error) {
	p, err := r.queries.GetSandboxProvider(ctx, r.pool.ForTenant(tenantId), sqlcv1.GetSandboxProviderParams{Tenantid: tenantId, ID: id})
	return p, sandboxNotFound(err)
}

func (r *sandboxRepository) GetProviderById(ctx context.Context, id uuid.UUID) (*sqlcv1.V1SandboxProvider, error) {
	p, err := r.queries.GetSandboxProviderById(ctx, r.pool.ForShared(), id)
	return p, sandboxNotFound(err)
}

func (r *sandboxRepository) ListProviders(ctx context.Context, tenantId uuid.UUID, limit, offset int64) ([]*sqlcv1.V1SandboxProvider, int64, error) {
	rows, err := r.queries.ListSandboxProviders(ctx, r.pool.ForTenant(tenantId), sqlcv1.ListSandboxProvidersParams{Tenantid: tenantId, Providerlimit: limit, Provideroffset: offset})
	if err != nil {
		return nil, 0, err
	}
	total, err := r.queries.CountSandboxProviders(ctx, r.pool.ForTenant(tenantId), tenantId)
	if err != nil {
		return nil, 0, err
	}
	return rows, total, nil
}

type UpdateSandboxProviderOpts struct {
	Name              *string `validate:"omitnil,max=255"`
	ApiKeyEnc         *string
	Config            json.RawMessage
	DefaultTemplate   *string
	MaxIdleTtlSeconds *int32
	Metadata          json.RawMessage
	Enabled           *bool
}

func (r *sandboxRepository) UpdateProvider(ctx context.Context, tenantId, id uuid.UUID, opts UpdateSandboxProviderOpts) (*sqlcv1.V1SandboxProvider, error) {
	params := sqlcv1.UpdateSandboxProviderParams{
		Name:            sqlchelpers.TextFromMaybeStr(opts.Name),
		ApiKeyEnc:       sqlchelpers.TextFromMaybeStr(opts.ApiKeyEnc),
		Config:          opts.Config,
		DefaultTemplate: sqlchelpers.TextFromMaybeStr(opts.DefaultTemplate),
		Labels:          opts.Metadata,
		Tenantid:        tenantId,
		ID:              id,
	}
	if opts.MaxIdleTtlSeconds != nil {
		params.MaxIdleTtlSeconds = pgtype.Int4{Int32: *opts.MaxIdleTtlSeconds, Valid: true}
	}
	if opts.Enabled != nil {
		params.Enabled = opts.Enabled
	}
	p, err := r.queries.UpdateSandboxProvider(ctx, r.pool.ForTenant(tenantId), params)
	return p, sandboxNotFound(err)
}

func (r *sandboxRepository) DeleteProvider(ctx context.Context, tenantId, id uuid.UUID) (*sqlcv1.V1SandboxProvider, error) {
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, r.pool.ForTenant(tenantId), r.l)
	if err != nil {
		return nil, err
	}
	defer rollback()
	p, err := r.queries.DeleteSandboxProvider(ctx, tx, sqlcv1.DeleteSandboxProviderParams{Tenantid: tenantId, ID: id})
	if err != nil {
		return nil, sandboxNotFound(err)
	}
	if err := r.queries.DeleteSandboxSnapshotsOfProvider(ctx, tx, sqlcv1.DeleteSandboxSnapshotsOfProviderParams{Tenantid: tenantId, Providerid: id}); err != nil {
		return nil, err
	}
	if _, err := r.queries.SoftDeleteSandboxesOfProvider(ctx, tx, sqlcv1.SoftDeleteSandboxesOfProviderParams{Tenantid: tenantId, Providerid: id}); err != nil {
		return nil, err
	}
	if err := r.queries.IncrementSandboxLeaseProviderCount(ctx, tx, sqlcv1.IncrementSandboxLeaseProviderCountParams{Delta: -1, Tenantid: tenantId, Partition: p.ProviderPartition}); err != nil {
		return nil, err
	}
	return p, commit(ctx)
}

func (r *sandboxRepository) PurgeDeletedProviders(ctx context.Context, cutoff time.Time) (int64, error) {
	return r.queries.PurgeDeletedSandboxProviders(ctx, r.pool.ForShared(), sqlchelpers.TimestamptzFromTime(cutoff))
}

func (r *sandboxRepository) ListProvidersForUnits(ctx context.Context, tenantIds []uuid.UUID, partitions []int32) ([]*sqlcv1.V1SandboxProvider, error) {
	return r.queries.ListSandboxProvidersForUnits(ctx, r.pool.ForShared(), sqlcv1.ListSandboxProvidersForUnitsParams{Tenantids: tenantIds, Partitions: partitions})
}

func (r *sandboxRepository) SetProviderStatus(ctx context.Context, id uuid.UUID, healthy bool, statusError string) error {
	var se pgtype.Text
	if statusError != "" {
		se = sqlchelpers.TextFromStr(statusError)
	}
	return r.queries.UpdateSandboxProviderStatus(ctx, r.pool.ForShared(), sqlcv1.UpdateSandboxProviderStatusParams{Healthy: healthy, StatusError: se, ID: id})
}

type CreateSandboxOpts struct {
	ID           string
	ProviderID   uuid.UUID
	Template     string
	Metadata     map[string]string
	IdleTTL      time.Duration
	FromSnapshot string
	Egress       []byte
	MaxActive    int64
}

func (r *sandboxRepository) CreateSandbox(ctx context.Context, tenantId uuid.UUID, opts CreateSandboxOpts) (*sqlcv1.V1Sandbox, error) {
	meta, err := json.Marshal(opts.Metadata)
	if err != nil {
		return nil, err
	}
	if opts.Metadata == nil {
		meta = []byte("{}")
	}
	var template, from pgtype.Text
	if opts.Template != "" {
		template = sqlchelpers.TextFromStr(opts.Template)
	}
	if opts.FromSnapshot != "" {
		from = sqlchelpers.TextFromStr(opts.FromSnapshot)
	}
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, r.pool.ForTenant(tenantId), r.l)
	if err != nil {
		return nil, err
	}
	defer rollback()
	if err := r.reserveActiveSlot(ctx, tx, tenantId, opts.ID, opts.MaxActive); err != nil {
		return nil, err
	}
	sb, err := r.queries.CreateSandbox(ctx, tx, sqlcv1.CreateSandboxParams{
		ID:               opts.ID,
		Tenantid:         tenantId,
		Providerid:       opts.ProviderID,
		Template:         template,
		Metadata:         meta,
		Idlettlms:        opts.IdleTTL.Milliseconds(),
		LatestSnapshotId: from,
		Egress:           opts.Egress,
	})
	if err != nil {
		return nil, err
	}
	if err := commit(ctx); err != nil {
		return nil, err
	}
	return sb, nil
}

func (r *sandboxRepository) reserveActiveSlot(ctx context.Context, tx sqlcv1.DBTX, tenantId uuid.UUID, id string, maxActive int64) error {
	if err := r.queries.LockTenantSandboxes(ctx, tx, tenantId.String()); err != nil {
		return err
	}
	active, err := r.queries.CountOtherActiveSandboxes(ctx, tx, sqlcv1.CountOtherActiveSandboxesParams{Tenantid: tenantId, ID: id})
	if err != nil {
		return err
	}
	if active >= maxActive {
		return fmt.Errorf("%w: this tenant already has %d sandboxes running or starting, the limit is %d", ErrSandboxLimit, active, maxActive)
	}
	return nil
}

func (r *sandboxRepository) ReserveSandboxInstance(ctx context.Context, tenantId uuid.UUID, id string, maxActive int64) error {
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, r.pool.ForTenant(tenantId), r.l)
	if err != nil {
		return err
	}
	defer rollback()
	if err := r.reserveActiveSlot(ctx, tx, tenantId, id, maxActive); err != nil {
		return err
	}
	if err := r.queries.SetSandboxCreating(ctx, tx, sqlcv1.SetSandboxCreatingParams{Tenantid: tenantId, ID: id}); err != nil {
		return err
	}
	return commit(ctx)
}

func (r *sandboxRepository) GetSandbox(ctx context.Context, tenantId uuid.UUID, id string) (*sqlcv1.V1Sandbox, error) {
	s, err := r.queries.GetSandbox(ctx, r.pool.ForTenant(tenantId), sqlcv1.GetSandboxParams{Tenantid: tenantId, ID: id})
	return s, sandboxNotFound(err)
}

func (r *sandboxRepository) ListSandboxes(ctx context.Context, tenantId uuid.UUID, id string, metadata map[string]string) ([]*sqlcv1.V1Sandbox, error) {
	params := sqlcv1.ListSandboxesParams{Tenantid: tenantId}
	if id != "" {
		params.ID = sqlchelpers.TextFromStr(id)
	}
	if len(metadata) > 0 {
		b, err := json.Marshal(metadata)
		if err != nil {
			return nil, err
		}
		params.Metadata = b
	}
	return r.queries.ListSandboxes(ctx, r.pool.ForTenant(tenantId), params)
}

func (r *sandboxRepository) SetSandboxInstance(ctx context.Context, tenantId uuid.UUID, id, externalId string, status enums.V1SandboxStatus, statusError string) error {
	params := sqlcv1.SetSandboxInstanceParams{Status: status, Tenantid: tenantId, ID: id}
	if externalId != "" {
		params.ExternalId = sqlchelpers.TextFromStr(externalId)
	}
	if statusError != "" {
		params.StatusError = sqlchelpers.TextFromStr(statusError)
	}
	return r.queries.SetSandboxInstance(ctx, r.pool.ForTenant(tenantId), params)
}

func (r *sandboxRepository) SetSandboxEgress(ctx context.Context, tenantId uuid.UUID, id string, egress []byte) error {
	return r.queries.SetSandboxEgress(ctx, r.pool.ForTenant(tenantId), sqlcv1.SetSandboxEgressParams{Tenantid: tenantId, ID: id, Egress: egress})
}

func (r *sandboxRepository) SetSandboxRunToken(ctx context.Context, tenantId uuid.UUID, id string, tokenID uuid.UUID) error {
	return r.queries.SetSandboxRunToken(ctx, r.pool.ForTenant(tenantId), sqlcv1.SetSandboxRunTokenParams{Tenantid: tenantId, ID: id, Runtokenid: tokenID})
}

func (r *sandboxRepository) TouchSandbox(ctx context.Context, tenantId uuid.UUID, id string) error {
	return r.queries.TouchSandbox(ctx, r.pool.ForTenant(tenantId), sqlcv1.TouchSandboxParams{Tenantid: tenantId, ID: id})
}

func (r *sandboxRepository) GetSandboxIncludingDeleted(ctx context.Context, tenantId uuid.UUID, id string) (*sqlcv1.V1Sandbox, error) {
	s, err := r.queries.GetSandboxIncludingDeleted(ctx, r.pool.ForTenant(tenantId), sqlcv1.GetSandboxIncludingDeletedParams{Tenantid: tenantId, ID: id})
	return s, sandboxNotFound(err)
}

func (r *sandboxRepository) ListUnreferencedSnapshots(ctx context.Context, tenantId uuid.UUID, sandboxId string) ([]*sqlcv1.V1SandboxSnapshot, error) {
	return r.queries.ListUnreferencedSandboxSnapshots(ctx, r.pool.ForTenant(tenantId), sqlcv1.ListUnreferencedSandboxSnapshotsParams{Tenantid: tenantId, Sandboxid: sandboxId})
}

func (r *sandboxRepository) FinishTurnSnapshot(ctx context.Context, tenantId uuid.UUID, runId, sandboxId, prevSnapshotId, externalId string, result json.RawMessage) error {
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, r.pool.ForTenant(tenantId), r.l)
	if err != nil {
		return err
	}
	defer rollback()
	var prev pgtype.Text
	if prevSnapshotId != "" {
		prev = sqlchelpers.TextFromStr(prevSnapshotId)
	}
	if _, err := r.queries.InsertSandboxSnapshot(ctx, tx, sqlcv1.InsertSandboxSnapshotParams{ID: runId, Tenantid: tenantId, Sandboxid: sandboxId, ParentId: prev, Externalid: externalId}); err != nil {
		return err
	}
	if err := r.queries.SetSandboxLatestSnapshot(ctx, tx, sqlcv1.SetSandboxLatestSnapshotParams{Snapshotid: runId, Tenantid: tenantId, ID: sandboxId}); err != nil {
		return err
	}
	if err := r.queries.PutSandboxTurn(ctx, tx, sqlcv1.PutSandboxTurnParams{Runid: runId, Tenantid: tenantId, Sandboxid: sandboxId, PrevSnapshotId: prev, Result: result}); err != nil {
		return err
	}
	return commit(ctx)
}

func (r *sandboxRepository) DeleteSandbox(ctx context.Context, tenantId uuid.UUID, id, runId, prevSnapshotId string, result json.RawMessage) error {
	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, r.pool.ForTenant(tenantId), r.l)
	if err != nil {
		return err
	}
	defer rollback()
	if err := r.queries.DeleteUnreferencedSandboxSnapshots(ctx, tx, sqlcv1.DeleteUnreferencedSandboxSnapshotsParams{Tenantid: tenantId, Sandboxid: id}); err != nil {
		return err
	}
	if err := r.queries.SoftDeleteSandbox(ctx, tx, sqlcv1.SoftDeleteSandboxParams{Tenantid: tenantId, ID: id}); err != nil {
		return err
	}
	var prev pgtype.Text
	if prevSnapshotId != "" {
		prev = sqlchelpers.TextFromStr(prevSnapshotId)
	}
	if err := r.queries.PutSandboxTurn(ctx, tx, sqlcv1.PutSandboxTurnParams{Runid: runId, Tenantid: tenantId, Sandboxid: id, PrevSnapshotId: prev, Result: result}); err != nil {
		return err
	}
	return commit(ctx)
}

func (r *sandboxRepository) GetSnapshot(ctx context.Context, tenantId uuid.UUID, id string) (*sqlcv1.V1SandboxSnapshot, error) {
	s, err := r.queries.GetSandboxSnapshot(ctx, r.pool.ForTenant(tenantId), sqlcv1.GetSandboxSnapshotParams{Tenantid: tenantId, ID: id})
	return s, sandboxNotFound(err)
}

func (r *sandboxRepository) GetTurn(ctx context.Context, tenantId uuid.UUID, runId string) (*sqlcv1.V1SandboxTurn, error) {
	t, err := r.queries.GetSandboxTurn(ctx, r.pool.ForTenant(tenantId), sqlcv1.GetSandboxTurnParams{Tenantid: tenantId, Runid: runId})
	return t, sandboxNotFound(err)
}

func (r *sandboxRepository) PutTurn(ctx context.Context, tenantId uuid.UUID, runId, sandboxId, prevSnapshotId string, result json.RawMessage) error {
	var prev pgtype.Text
	if prevSnapshotId != "" {
		prev = sqlchelpers.TextFromStr(prevSnapshotId)
	}
	return r.queries.PutSandboxTurn(ctx, r.pool.ForTenant(tenantId), sqlcv1.PutSandboxTurnParams{Runid: runId, Tenantid: tenantId, Sandboxid: sandboxId, PrevSnapshotId: prev, Result: result})
}

func (r *sandboxRepository) PruneTurns(ctx context.Context, cutoff time.Time) (int64, error) {
	return r.queries.PruneSandboxTurns(ctx, r.pool.ForShared(), sqlchelpers.TimestamptzFromTime(cutoff))
}

func (r *sandboxRepository) InsertEvent(ctx context.Context, tenantId, providerId uuid.UUID, sandboxId string, kind enums.V1SandboxEventKind, message string, details map[string]any) error {
	d, err := json.Marshal(details)
	if err != nil {
		return err
	}
	if details == nil {
		d = []byte("{}")
	}
	var sb pgtype.Text
	if sandboxId != "" {
		sb = sqlchelpers.TextFromStr(sandboxId)
	}
	return r.queries.InsertSandboxEvent(ctx, r.pool.ForTenant(tenantId), sqlcv1.InsertSandboxEventParams{Tenantid: tenantId, Providerid: providerId, SandboxId: sb, Kind: kind, Message: message, Details: d})
}

func (r *sandboxRepository) ListEvents(ctx context.Context, tenantId, providerId uuid.UUID, retentionStart time.Time, since *time.Time, limit int64) ([]*sqlcv1.V1SandboxEvent, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	params := sqlcv1.ListSandboxEventsParams{Tenantid: tenantId, Providerid: providerId, Retentionstart: sqlchelpers.TimestamptzFromTime(retentionStart), Eventlimit: limit}
	if since != nil {
		params.Since = sqlchelpers.TimestamptzFromTime(*since)
	}
	return r.queries.ListSandboxEvents(ctx, r.pool.ForTenant(tenantId), params)
}

func orEmptyObject(b json.RawMessage) []byte {
	if len(b) == 0 {
		return []byte("{}")
	}
	return b
}
