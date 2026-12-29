package v2

import (
	"context"
	"fmt"
	"maps"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

const (
	tenantRefreshInterval = 2 * time.Second
	tenantRefreshTimeout  = 5 * time.Second
)

// DefaultNamespace is the namespace of every task until SDKs send one.
const DefaultNamespace = "default"

// TenantRepository loads the v2 tenant set at startup and refreshes it every two
// seconds in the background. Opt-in is one-way, so the set only grows.
type TenantRepository interface {
	// OptIn copies the tenant from the v0 tables into the v2 tables: Tenant, its
	// TenantMembers, their Users and its APITokens. Each call mirrors the current v0 members
	// and tokens, including deletions. Changes between calls are not synchronized.
	//
	// The same transaction places the tenant's default namespace on a partition, so a v2 tenant
	// always has somewhere to write. It fails when the database has no v2 partitions.
	OptIn(ctx context.Context, tenantID uuid.UUID) error

	// IsV2 reports cached membership. Opt-ins on other processes appear within
	// one interval when refreshes succeed. Manually deleting a v2_tenant row
	// leaves the tenant routed to v2 until this process restarts.
	IsV2(tenantID uuid.UUID) bool

	// Any reports whether any tenant is on v2, from the same cached set. The v2 process loops
	// (heartbeat, ownership, chunk upkeep, partition cache) do nothing while it is false: a deployment
	// without v2 tenants, or without the v2 schema, reads nothing but this set and writes no v2 row.
	Any() bool
}

type tenantRepository struct {
	*sharedRepository

	queriesV1 *sqlcv1.Queries

	// tableExists: v2_tenant has been seen in the database; only Refresh uses it
	tableExists bool

	ids         atomic.Pointer[map[uuid.UUID]struct{}]
	lastSuccess atomic.Pointer[time.Time]
}

func newTenantRepository(shared *sharedRepository) *tenantRepository {
	return &tenantRepository{
		sharedRepository: shared,
		queriesV1:        sqlcv1.New(),
	}
}

func (r *tenantRepository) OptIn(ctx context.Context, tenantID uuid.UUID) error {
	tx, err := r.pool.Begin(ctx)

	if err != nil {
		return err
	}

	defer tx.Rollback(context.Background()) // nolint: errcheck

	tenant, err := r.queriesV1.GetTenantByID(ctx, tx, tenantID)

	if err != nil {
		return fmt.Errorf("could not read tenant %s: %w", tenantID, err)
	}

	err = r.queries.UpsertTenant(ctx, tx, sqlcv2.UpsertTenantParams{
		ID:                tenant.ID,
		CreatedAt:         timestamptz(tenant.CreatedAt),
		UpdatedAt:         timestamptz(tenant.UpdatedAt),
		DeletedAt:         timestamptz(tenant.DeletedAt),
		Name:              tenant.Name,
		Slug:              tenant.Slug,
		AnalyticsOptOut:   tenant.AnalyticsOptOut,
		AlertMemberEmails: tenant.AlertMemberEmails,
	})

	if err != nil {
		return fmt.Errorf("could not write v2 tenant: %w", err)
	}

	members, err := r.queriesV1.ListTenantMembers(ctx, tx, tenantID)

	if err != nil {
		return fmt.Errorf("could not read tenant members: %w", err)
	}

	// A user who rejoins has a new member ID but the same unique (tenant_id, user_id).
	memberIDs := make([]uuid.UUID, len(members))
	for i, member := range members {
		memberIDs[i] = member.ID
	}

	err = r.queries.DeleteTenantMembersExcept(ctx, tx, sqlcv2.DeleteTenantMembersExceptParams{TenantID: tenantID, Ids: memberIDs})
	if err != nil {
		return fmt.Errorf("could not delete obsolete v2 tenant members: %w", err)
	}

	for _, member := range members {
		user, err := r.queriesV1.GetUserByID(ctx, tx, member.UserId)

		if err != nil {
			return fmt.Errorf("could not read user %s: %w", member.UserId, err)
		}

		err = r.queries.UpsertUser(ctx, tx, sqlcv2.UpsertUserParams{
			ID:            user.ID,
			CreatedAt:     timestamptz(user.CreatedAt),
			UpdatedAt:     timestamptz(user.UpdatedAt),
			DeletedAt:     timestamptz(user.DeletedAt),
			Email:         user.Email,
			EmailVerified: user.EmailVerified,
			Name:          user.Name,
		})

		if err != nil {
			return fmt.Errorf("could not write v2 user: %w", err)
		}

		err = r.queries.UpsertTenantMember(ctx, tx, sqlcv2.UpsertTenantMemberParams{
			ID:              member.ID,
			CreatedAt:       timestamptz(member.CreatedAt),
			UpdatedAt:       timestamptz(member.UpdatedAt),
			TenantID:        member.TenantId,
			UserID:          member.UserId,
			Role:            sqlcv2.V2TenantMemberRole(member.Role),
			CanViewPayloads: member.CanViewPayloads,
		})

		if err != nil {
			return fmt.Errorf("could not write v2 tenant member: %w", err)
		}
	}

	tokens, err := r.queriesV1.ListAllAPITokensByTenant(ctx, tx, tenantID)

	if err != nil {
		return fmt.Errorf("could not read api tokens: %w", err)
	}

	tokenIDs := make([]uuid.UUID, len(tokens))
	for i, token := range tokens {
		tokenIDs[i] = token.ID
		err = r.queries.UpsertAPIToken(ctx, tx, sqlcv2.UpsertAPITokenParams{
			ID:          token.ID,
			CreatedAt:   timestamptz(token.CreatedAt),
			UpdatedAt:   timestamptz(token.UpdatedAt),
			ExpiresAt:   timestamptz(token.ExpiresAt),
			Revoked:     token.Revoked,
			Name:        token.Name,
			TenantID:    tenantID,
			NextAlertAt: timestamptz(token.NextAlertAt),
			Internal:    token.Internal,
			ReadOnly:    token.ReadOnly,
		})

		if err != nil {
			return fmt.Errorf("could not write v2 api token: %w", err)
		}
	}

	err = r.queries.DeleteAPITokensExcept(ctx, tx, sqlcv2.DeleteAPITokensExceptParams{TenantID: tenantID, Ids: tokenIDs})
	if err != nil {
		return fmt.Errorf("could not delete obsolete v2 api tokens: %w", err)
	}

	// Placement comes last: it holds a lock on the partition's row until the commit. A namespace
	// that is already placed stays where it is.
	_, err = r.queries.AssignNamespace(ctx, tx, sqlcv2.AssignNamespaceParams{TenantID: tenantID, Namespace: DefaultNamespace})
	if err != nil {
		return fmt.Errorf("could not place v2 tenant on a partition (are the v2 partitions created?): %w", err)
	}

	return tx.Commit(ctx)
}

func (r *tenantRepository) IsV2(tenantID uuid.UUID) bool {
	_, found := (*r.ids.Load())[tenantID]
	return found
}

func (r *tenantRepository) Any() bool {
	return len(*r.ids.Load()) > 0
}

func (r *tenantRepository) run(ctx context.Context) {
	ticker := time.NewTicker(tenantRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			refreshCtx, cancel := context.WithTimeout(ctx, tenantRefreshTimeout)
			err := r.Refresh(refreshCtx)
			cancel()
			if err != nil && ctx.Err() == nil {
				r.l.Warn().Err(err).Msg("v2: could not refresh tenant cache")
			}
		}
	}
}

// Refresh adds the opted-in tenants to the set. It has one caller at a time: the startup load, then
// the background loop. An error leaves the set and its timestamp untouched.
func (r *tenantRepository) Refresh(ctx context.Context) error {
	// A database without the v2 schema has no v2 tenants. The table is looked up first because
	// listing from a missing one is an error in the logs, here and in Postgres, on every refresh.
	if !r.tableExists {
		exists, err := r.queries.TenantTableExists(ctx, r.pool)
		if err != nil {
			return fmt.Errorf("could not look up the v2 tenant table: %w", err)
		}
		r.tableExists = exists
	}

	var tenantIDs []uuid.UUID
	if r.tableExists {
		var err error
		if tenantIDs, err = r.queries.ListTenantIDs(ctx, r.pool); err != nil {
			return fmt.Errorf("could not list v2 tenants: %w", err)
		}
	}
	ids := make(map[uuid.UUID]struct{}, len(tenantIDs))
	if current := r.ids.Load(); current != nil {
		maps.Copy(ids, *current)
	}
	for _, id := range tenantIDs {
		ids[id] = struct{}{}
	}
	r.ids.Store(&ids)
	now := time.Now()
	r.lastSuccess.Store(&now)
	return nil
}

func (r *tenantRepository) registerMetrics() (metric.Registration, error) {
	meter := otel.Meter("hatchet.run/metrics")
	age, err := meter.Float64ObservableGauge(
		"hatchet.v2.tenant_cache.staleness",
		metric.WithDescription("Seconds since the v2 tenant set was last read from the database"),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, err
	}
	count, err := meter.Int64ObservableGauge(
		"hatchet.v2.tenant_cache.tenants",
		metric.WithDescription("Tenants in the v2 tenant set held by this process"),
		metric.WithUnit("{tenant}"),
	)
	if err != nil {
		return nil, err
	}
	return meter.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		o.ObserveFloat64(age, time.Since(*r.lastSuccess.Load()).Seconds())
		o.ObserveInt64(count, int64(len(*r.ids.Load())))
		return nil
	}, age, count)
}

// timestamptz converts a v0 timestamp (without time zone, stored as UTC) to a v2 timestamptz.
func timestamptz(t pgtype.Timestamp) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t.Time, Valid: t.Valid}
}
