package repository

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type FilterRepository interface {
	CreateFilter(ctx context.Context, tenantId uuid.UUID, params CreateFilterOpts) (*sqlcv1.V1Filter, error)
	ListFilters(ctx context.Context, tenantId uuid.UUID, params ListFiltersOpts) ([]*sqlcv1.V1Filter, int64, error)
	DeleteFilter(ctx context.Context, tenantId, filterId uuid.UUID) (*sqlcv1.V1Filter, error)
	GetFilter(ctx context.Context, tenantId, filterId uuid.UUID) (*sqlcv1.V1Filter, error)
	UpdateFilter(ctx context.Context, tenantId, filterId uuid.UUID, opts UpdateFilterOpts) (*sqlcv1.V1Filter, error)
}

type filterRepository struct {
	*sharedRepository
}

func newFilterRepository(shared *sharedRepository) FilterRepository {
	return &filterRepository{
		sharedRepository: shared,
	}
}

type CreateFilterOpts struct {
	Workflowid    uuid.UUID `json:"workflowid" validate:"required"`
	Scope         string    `json:"scope" validate:"required"`
	Expression    string    `json:"expression" validate:"required"`
	Payload       []byte    `json:"payload"`
	IsDeclarative bool      `json:"is_declarative"`
}

func (r *filterRepository) CreateFilter(ctx context.Context, tenantId uuid.UUID, opts CreateFilterOpts) (*sqlcv1.V1Filter, error) {
	db := r.pool.ForTenant(tenantId)

	// only the expression is checked: validating the whole struct would reject the empty scope create has always accepted
	if _, err := r.celParser.ParseEventExpression(opts.Expression); err != nil {
		return nil, fmt.Errorf("invalid filter expression: %w", err)
	}

	return r.queries.CreateFilter(ctx, db, sqlcv1.CreateFilterParams{
		Tenantid:   tenantId,
		Workflowid: opts.Workflowid,
		Scope:      opts.Scope,
		Expression: opts.Expression,
		Payload:    opts.Payload,
	})
}

type ListFiltersOpts struct {
	WorkflowIds []uuid.UUID `json:"workflow_ids"`
	Scopes      []string    `json:"scopes"`
	Limit       int64       `json:"limit" validate:"omitnil,min=1"`
	Offset      int64       `json:"offset" validate:"omitnil,min=0"`
}

type UpdateFilterOpts struct {
	Scope      *string `json:"scope"`
	Expression *string `json:"expression" validate:"omitnil,celeventexpr"`
	Payload    []byte  `json:"payload"`
}

func (r *filterRepository) ListFilters(ctx context.Context, tenantId uuid.UUID, opts ListFiltersOpts) ([]*sqlcv1.V1Filter, int64, error) {
	db := r.pool.ForTenant(tenantId)

	if err := r.v.Validate(opts); err != nil {
		return nil, 0, err
	}

	filters, err := r.queries.ListFilters(ctx, db, sqlcv1.ListFiltersParams{
		Tenantid:     tenantId,
		WorkflowIds:  opts.WorkflowIds,
		Scopes:       opts.Scopes,
		Filterlimit:  opts.Limit,
		Filteroffset: opts.Offset,
	})

	if err != nil {
		return nil, 0, err
	}

	filterCount, err := r.queries.CountFilters(ctx, db, sqlcv1.CountFiltersParams{
		Tenantid:    tenantId,
		WorkflowIds: opts.WorkflowIds,
		Scopes:      opts.Scopes,
	})

	if err != nil {
		return nil, 0, err
	}

	return filters, filterCount, nil
}

func (r *filterRepository) DeleteFilter(ctx context.Context, tenantId, filterId uuid.UUID) (*sqlcv1.V1Filter, error) {
	db := r.pool.ForTenant(tenantId)

	return r.queries.DeleteFilter(ctx, db, sqlcv1.DeleteFilterParams{
		Tenantid: tenantId,
		ID:       filterId,
	})
}

func (r *filterRepository) GetFilter(ctx context.Context, tenantId, filterId uuid.UUID) (*sqlcv1.V1Filter, error) {
	db := r.pool.ForTenant(tenantId)

	return r.queries.GetFilter(ctx, db, sqlcv1.GetFilterParams{
		Tenantid: tenantId,
		ID:       filterId,
	})
}

func (r *filterRepository) UpdateFilter(ctx context.Context, tenantId, filterId uuid.UUID, opts UpdateFilterOpts) (*sqlcv1.V1Filter, error) {
	db := r.pool.ForTenant(tenantId)

	if err := r.v.Validate(opts); err != nil {
		return nil, err
	}

	params := sqlcv1.UpdateFilterParams{
		Tenantid: tenantId,
		ID:       filterId,
		Payload:  opts.Payload,
	}

	if opts.Scope != nil {
		params.Scope = pgtype.Text{
			String: *opts.Scope,
			Valid:  true,
		}
	}

	if opts.Expression != nil {
		params.Expression = pgtype.Text{
			String: *opts.Expression,
			Valid:  true,
		}
	}

	return r.queries.UpdateFilter(ctx, db, params)
}
