package repository

import (
	"context"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

type UpsertSlackWebhookOpts struct {
	TeamId string `validate:"required,min=1,max=255"`

	TeamName string `validate:"required,min=1,max=255"`

	ChannelId string `validate:"required,min=1,max=255"`

	ChannelName string `validate:"required,min=1,max=255"`

	WebhookURL []byte `validate:"required,min=1"`
}

type SlackRepository interface {
	UpsertSlackWebhook(ctx context.Context, tenantId uuid.UUID, opts *UpsertSlackWebhookOpts) (*sqlcv1.SlackAppWebhook, error)

	ListSlackWebhooks(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.SlackAppWebhook, error)

	GetSlackWebhookById(ctx context.Context, id uuid.UUID) (*sqlcv1.SlackAppWebhook, error)

	DisableSlackWebhook(ctx context.Context, tenantId uuid.UUID, id uuid.UUID) error

	DeleteSlackWebhook(ctx context.Context, tenantId uuid.UUID, id uuid.UUID) error
}

type slackRepository struct {
	*sharedRepository
}

func newSlackRepository(shared *sharedRepository) SlackRepository {
	return &slackRepository{
		sharedRepository: shared,
	}
}

func (r *slackRepository) UpsertSlackWebhook(ctx context.Context, tenantId uuid.UUID, opts *UpsertSlackWebhookOpts) (*sqlcv1.SlackAppWebhook, error) {
	db := r.pool.ForTenant(tenantId)

	if err := r.v.Validate(opts); err != nil {
		return nil, err
	}

	return r.queries.UpsertSlackWebhook(
		ctx,
		db,
		sqlcv1.UpsertSlackWebhookParams{
			Tenantid:    tenantId,
			Teamid:      opts.TeamId,
			Teamname:    opts.TeamName,
			Channelid:   opts.ChannelId,
			Channelname: opts.ChannelName,
			Webhookurl:  opts.WebhookURL,
		},
	)
}

func (r *slackRepository) ListSlackWebhooks(ctx context.Context, tenantId uuid.UUID) ([]*sqlcv1.SlackAppWebhook, error) {
	db := r.pool.ForTenant(tenantId)

	return r.queries.ListSlackWebhooks(
		ctx,
		db,
		tenantId,
	)
}

func (r *slackRepository) GetSlackWebhookById(ctx context.Context, id uuid.UUID) (*sqlcv1.SlackAppWebhook, error) {
	return r.queries.GetSlackWebhookById(
		ctx,
		r.pool.ForShared(),
		id,
	)
}

func (r *slackRepository) DisableSlackWebhook(ctx context.Context, tenantId uuid.UUID, id uuid.UUID) error {
	db := r.pool.ForTenant(tenantId)

	return r.queries.DisableSlackWebhook(
		ctx,
		db,
		sqlcv1.DisableSlackWebhookParams{
			Tenantid: tenantId,
			ID:       id,
		},
	)
}

func (r *slackRepository) DeleteSlackWebhook(ctx context.Context, tenantId uuid.UUID, id uuid.UUID) error {
	db := r.pool.ForTenant(tenantId)

	return r.queries.DeleteSlackWebhook(
		ctx,
		db,
		sqlcv1.DeleteSlackWebhookParams{
			Tenantid: tenantId,
			ID:       id,
		},
	)
}
