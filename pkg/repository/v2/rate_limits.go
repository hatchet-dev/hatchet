package v2

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// ErrRateLimitNotFound: the namespace has no rate limit by that key.
var ErrRateLimitNotFound = errors.New("rate limit not found")

// PutRateLimit appends RATE_LIMIT_PUT on the key's topic and sets the key's limit and window; the
// window under way and its count are kept.
func (r *viewController) PutRateLimit(ctx context.Context, tenantID uuid.UUID, namespace, key string, limit int32, window time.Duration) error {
	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return err
	}

	topicID, err := uuid.NewV7()

	if err != nil {
		return err
	}

	// the row maps the key to its topic, so it exists before the event is appended on that topic
	topicID, err = r.queries.EnsureRateLimit(ctx, r.pool, sqlcv2.EnsureRateLimitParams{
		TenantID: tenantID, Namespace: namespace, Key: key, TopicID: topicID, LimitValue: limit, WindowSize: interval(window),
	})

	if err != nil {
		return fmt.Errorf("could not create rate limit %s: %w", key, err)
	}

	// a put applies in any state of the key: no row to check
	op := &writeOp{queue: func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		if err := w.append(ctx, r.log, p, topicID, EventKindRateLimitPut, RateLimitHeader{Namespace: namespace, Key: key, Limit: limit, Window: window}, nil); err != nil {
			return err
		}

		r.queries.ProjectRateLimitPut(ctx, p.DB(), []sqlcv2.ProjectRateLimitPutParams{{
			LimitValue:    limit,
			WindowSize:    interval(window),
			EventSequence: place.EventSequence,
			ChunkID:       place.ChunkID,
			TenantID:      tenantID,
			Namespace:     namespace,
			Key:           key,
		}})

		return nil
	}}

	return r.one(ctx, tenantID, place, op)
}

// PauseRateLimit appends RATE_LIMIT_PAUSED: runs that consume the key stay queued until the
// returned time, which an earlier request never moves back.
func (r *viewController) PauseRateLimit(ctx context.Context, tenantID uuid.UUID, namespace, key string, until time.Time) (time.Time, error) {
	place, err := r.partitions.Resolve(ctx, tenantID, namespace)

	if err != nil {
		return time.Time{}, err
	}

	topicID, err := r.queries.GetRateLimitTopic(ctx, r.pool, sqlcv2.GetRateLimitTopicParams{TenantID: tenantID, Namespace: namespace, Key: key})

	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return time.Time{}, fmt.Errorf("%w: %s", ErrRateLimitNotFound, key)
		}

		return time.Time{}, err
	}

	pausedUntil := until

	var res *sqlcv2.ProjectRateLimitPausedBatchResults

	// a pause applies in any state of the key; the projection keeps the later of the two times
	op := &writeOp{queue: func(_ *lockedRows, p *Pipeline, w *wakeup) error {
		if err := w.append(ctx, r.log, p, topicID, EventKindRateLimitPaused, RateLimitHeader{Namespace: namespace, Key: key, PausedUntil: &until}, nil); err != nil {
			return err
		}

		res = r.queries.ProjectRateLimitPaused(ctx, p.DB(), []sqlcv2.ProjectRateLimitPausedParams{{
			PausedUntil:   pgtype.Timestamptz{Time: until, Valid: true},
			EventSequence: place.EventSequence,
			ChunkID:       place.ChunkID,
			TenantID:      tenantID,
			Namespace:     namespace,
			Key:           key,
		}})

		return nil
	}}

	op.read = func() error {
		var err error

		res.QueryRow(func(_ int, row pgtype.Timestamptz, rowErr error) {
			if rowErr != nil {
				err = rowErr
				return
			}

			pausedUntil = row.Time
		})

		return err
	}

	if err := r.one(ctx, tenantID, place, op); err != nil {
		return time.Time{}, err
	}

	return pausedUntil, nil
}
