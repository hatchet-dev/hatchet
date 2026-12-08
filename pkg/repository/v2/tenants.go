package v2

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/hatchet-dev/hatchet/pkg/enums"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv2"
)

// tenantRefreshInterval bounds how often the set of v2 tenant ids is read again from the database
// when a tenant is not in it.
const tenantRefreshInterval = 5 * time.Second

// TenantRepository answers which tenants the v2 engine serves. A tenant is on v2 when it has a
// v2_tenant row; the row is created by OptIn and by nothing else.
type TenantRepository interface {
	// OptIn copies the tenant from the v0 tables into the v2 tables, once: Tenant, its
	// TenantMembers, their Users and its APITokens (the ones the API lists: not revoked, not
	// internal). It is idempotent.
	OptIn(ctx context.Context, tenantID uuid.UUID) error

	// IsV2 reports whether the tenant has a v2_tenant row. It reads a cached set of ids that is
	// refreshed when a tenant is not in it, at most once per tenantRefreshInterval.
	IsV2(ctx context.Context, tenantID uuid.UUID) bool
}

type tenantRepository struct {
	*sharedRepository

	queriesV1 *sqlcv1.Queries

	mu          sync.RWMutex
	ids         map[uuid.UUID]struct{}
	lastRefresh time.Time

	refreshMu sync.Mutex
}

func newTenantRepository(shared *sharedRepository) TenantRepository {
	return &tenantRepository{
		sharedRepository: shared,
		queriesV1:        sqlcv1.New(),
		ids:              make(map[uuid.UUID]struct{}),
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
		ID:                  tenant.ID,
		CreatedAt:           timestamptz(tenant.CreatedAt),
		UpdatedAt:           timestamptz(tenant.UpdatedAt),
		DeletedAt:           timestamptz(tenant.DeletedAt),
		UiVersion:           sqlcv2.V2TenantMajorUiVersion(tenant.UiVersion),
		Name:                tenant.Name,
		Slug:                tenant.Slug,
		AnalyticsOptOut:     tenant.AnalyticsOptOut,
		AlertMemberEmails:   tenant.AlertMemberEmails,
		DataRetentionPeriod: tenant.DataRetentionPeriod,
		OnboardingData:      tenant.OnboardingData,
		Environment:         environment(tenant.Environment),
	})

	if err != nil {
		return fmt.Errorf("could not write v2 tenant: %w", err)
	}

	members, err := r.queriesV1.ListTenantMembers(ctx, tx, tenantID)

	if err != nil {
		return fmt.Errorf("could not read tenant members: %w", err)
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

	tokens, err := r.queriesV1.ListAPITokensByTenant(ctx, tx, tenantID)

	if err != nil {
		return fmt.Errorf("could not read api tokens: %w", err)
	}

	for _, token := range tokens {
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

	return tx.Commit(ctx)
}

func (r *tenantRepository) IsV2(ctx context.Context, tenantID uuid.UUID) bool {
	if r.has(tenantID) {
		return true
	}

	// a tenant this process has not seen on v2: look again, at most once per interval. A tenant
	// never leaves v2, so a hit is never stale and only misses look again.
	r.mu.RLock()
	stale := time.Since(r.lastRefresh) > tenantRefreshInterval
	r.mu.RUnlock()

	if !stale {
		return false
	}

	if err := r.refresh(ctx); err != nil {
		r.l.Error().Err(err).Msg("v2: could not refresh the set of v2 tenants")
		return false
	}

	return r.has(tenantID)
}

func (r *tenantRepository) has(tenantID uuid.UUID) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()

	_, ok := r.ids[tenantID]

	return ok
}

func (r *tenantRepository) refresh(ctx context.Context) error {
	r.refreshMu.Lock()
	defer r.refreshMu.Unlock()

	tenantIDs, err := r.queries.ListTenantIDs(ctx, r.pool)

	if err != nil {
		return fmt.Errorf("could not list v2 tenants: %w", err)
	}

	ids := make(map[uuid.UUID]struct{}, len(tenantIDs))

	for _, id := range tenantIDs {
		ids[id] = struct{}{}
	}

	r.mu.Lock()
	r.ids = ids
	r.lastRefresh = time.Now()
	r.mu.Unlock()

	return nil
}

// timestamptz converts a v0 timestamp (without time zone, stored as UTC) to a v2 timestamptz.
func timestamptz(t pgtype.Timestamp) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t.Time, Valid: t.Valid}
}

func environment(e *enums.TenantEnvironment) sqlcv2.NullV2TenantEnvironment {
	if e == nil {
		return sqlcv2.NullV2TenantEnvironment{}
	}

	return sqlcv2.NullV2TenantEnvironment{V2TenantEnvironment: sqlcv2.V2TenantEnvironment(*e), Valid: true}
}
