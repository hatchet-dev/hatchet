package repository

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/cache"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlchelpers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type CreateAPITokenOpts struct {
	// The id of the token
	ID uuid.UUID `validate:"required"`

	// When the token expires
	ExpiresAt time.Time

	// (optional) A tenant ID for this API token
	TenantId *uuid.UUID `validate:"omitempty"`

	// (optional) A name for this API token
	Name *string `validate:"omitempty,max=255"`

	Internal bool
	ReadOnly bool

	// (optional) capabilities limiting REST and gRPC access; nil stores NULL, which resolves to all (or read-only)
	Capabilities []string

	RunContext []byte

	// Ephemeral tokens are short-lived by design, so they never trigger expiring-token alerts.
	Ephemeral bool
}

type APITokenGenerator func(ctx context.Context, tenantId uuid.UUID, name string, internal bool, expires *time.Time) (string, error)

type APITokenRepository interface {
	CreateAPIToken(ctx context.Context, opts *CreateAPITokenOpts) (*sqlcv1.APIToken, error)
	GetAPITokenById(ctx context.Context, id uuid.UUID) (*sqlcv1.APIToken, error)
	ListAPITokensByTenant(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.APIToken, error)
	RevokeAPIToken(ctx context.Context, tenantId uuid.UUID, id uuid.UUID) error
	DeleteAPIToken(ctx context.Context, tenantId, id uuid.UUID) error
	IncrementSpawnCount(ctx context.Context, tenantId uuid.UUID, id uuid.UUID) (int32, error)
	PruneRunTokens(ctx context.Context, cutoff time.Time) (int64, error)
	CacheRunAlive(id uuid.UUID, check func() (bool, error)) (bool, error)
}

type apiTokenRepository struct {
	*sharedRepository

	c cache.Cacheable
}

func newAPITokenRepository(shared *sharedRepository, cacheDuration time.Duration) APITokenRepository {
	c := cache.New(cacheDuration)

	return &apiTokenRepository{
		sharedRepository: shared,
		c:                c,
	}
}

func (a *apiTokenRepository) RevokeAPIToken(ctx context.Context, tenantId uuid.UUID, id uuid.UUID) error {
	return a.queries.RevokeAPIToken(ctx, a.pool.ForTenant(tenantId), id)
}

func (a *apiTokenRepository) IncrementSpawnCount(ctx context.Context, tenantId uuid.UUID, id uuid.UUID) (int32, error) {
	return a.queries.IncrementAPITokenSpawnCount(ctx, a.pool.ForTenant(tenantId), id)
}

func (a *apiTokenRepository) CacheRunAlive(id uuid.UUID, check func() (bool, error)) (bool, error) {
	key := "run-alive:" + id.String()

	if _, ok := a.c.Get(key); ok {
		return true, nil
	}

	alive, err := check()

	if err != nil || !alive {
		return alive, err
	}

	a.c.Set(key, struct{}{})

	return true, nil
}

func (a *apiTokenRepository) PruneRunTokens(ctx context.Context, cutoff time.Time) (int64, error) {
	return a.queries.PruneRunTokens(ctx, a.pool.ForShared(), sqlchelpers.TimestampFromTime(cutoff))
}

func (a *apiTokenRepository) ListAPITokensByTenant(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.APIToken, error) {
	db := a.pool.ForTenant(tenantId)

	return a.queries.ListAPITokensByTenant(ctx, db, tenantId)
}

func (a *apiTokenRepository) CreateAPIToken(ctx context.Context, opts *CreateAPITokenOpts) (*sqlcv1.APIToken, error) {
	if err := a.v.Validate(opts); err != nil {
		return nil, err
	}

	createParams := sqlcv1.CreateAPITokenParams{
		ID:           opts.ID,
		Expiresat:    sqlchelpers.TimestampFromTime(opts.ExpiresAt),
		Internal:     &opts.Internal,
		Readonly:     opts.ReadOnly,
		Capabilities: opts.Capabilities,
		RunContext:   opts.RunContext,
		Ephemeral:    opts.Ephemeral,
	}

	if opts.TenantId != nil {
		parsedId := *opts.TenantId
		createParams.TenantId = &parsedId
	}

	if opts.Name != nil {
		createParams.Name = sqlchelpers.TextFromStr(*opts.Name)
	}

	db := a.pool.ForShared()
	if opts.TenantId != nil {
		db = a.pool.ForTenant(*opts.TenantId)
	}

	return a.queries.CreateAPIToken(ctx, db, createParams)
}

func (a *apiTokenRepository) GetAPITokenById(ctx context.Context, id uuid.UUID) (*sqlcv1.APIToken, error) {
	return cache.MakeCacheable[sqlcv1.APIToken](a.c, id.String(), func() (*sqlcv1.APIToken, error) {
		return a.queries.GetAPITokenById(ctx, a.pool.ForShared(), id)
	})
}

func (a *apiTokenRepository) DeleteAPIToken(ctx context.Context, tenantId, id uuid.UUID) error {
	db := a.pool.ForTenant(tenantId)

	tx, commit, rollback, err := sqlchelpers.PrepareTx(ctx, db, a.l)

	if err != nil {
		return err
	}

	defer rollback()

	err = a.queries.DeleteAPIToken(ctx, tx, sqlcv1.DeleteAPITokenParams{
		Tenantid: tenantId,
		ID:       id,
	})

	if err != nil {
		return err
	}

	return commit(ctx)
}
